package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// A sender packetizing at 1400 bytes emits 1428-byte datagrams. A path whose
// MTU is lower, such as a WireGuard tunnel at its default 1420, loses exactly
// those datagrams. At a low bitrate only keyframes fill a packet, so the stream
// keeps arriving, every keyframe is incomplete, and the browser builds no frame
// (insight#272). These tests describe the stream the way the sender produces it.
const (
	testFullPacketPayload = 1400 - 12 // RTP payload of a full 1400-byte packet
	testPathMTULimit      = 1400      // largest RTP packet the lossy path delivers
)

type testH264Stream struct {
	t        *testing.T
	sequence uint16
	packets  []testRTP
}

func (s *testH264Stream) add(timestamp uint32, marker bool, payload []byte) {
	s.packets = append(s.packets, testRTPPacketForCodec(s.t, h264RTPPayloadType, s.sequence, timestamp, marker, payload))
	s.sequence++
}

// A keyframe as rtph264pay sends it with config-interval set: SPS and PPS as
// single NAL packets, then the IDR split into FU-A fragments whose first two
// fill the packet.
func (s *testH264Stream) keyframe(timestamp uint32) {
	s.add(timestamp, false, []byte{0x67, 0x42, 0xe0, 0x1f})
	s.add(timestamp, false, []byte{0x68, 0xce, 0x38, 0x80})
	s.add(timestamp, false, fuAFragment(0x85, testFullPacketPayload))
	s.add(timestamp, false, fuAFragment(0x05, testFullPacketPayload))
	s.add(timestamp, true, fuAFragment(0x45, 300))
}

func (s *testH264Stream) delta(timestamp uint32) {
	s.add(timestamp, true, append([]byte{0x41}, bytes.Repeat([]byte{0x9a}, 500)...))
}

func fuAFragment(header byte, payloadBytes int) []byte {
	fragment := make([]byte, payloadBytes)
	fragment[0], fragment[1] = 0x7c, header
	return fragment
}

func newTestH264GOPs(t *testing.T, gops, deltasPerGOP int) []testRTP {
	stream := &testH264Stream{t: t, sequence: 100}
	timestamp := uint32(9000)
	for gop := 0; gop < gops; gop++ {
		stream.keyframe(timestamp)
		timestamp += 3000
		for delta := 0; delta < deltasPerGOP; delta++ {
			stream.delta(timestamp)
			timestamp += 3000
		}
	}
	return stream.packets
}

func newViewedTestChannel(t *testing.T, codec videoCodec) (*Channel, *channelMedia) {
	t.Helper()
	channel := &Channel{
		Stats:         NewIngestStats(0, 9000, 9100),
		MetadataSync:  newMetadataTimestampCorrelator(metadataCorrelationCapacity, metadataCorrelationRetention),
		MetadataReady: newMetadataForwardQueue(metadataForwardQueueCapacity),
	}
	media := mustNewChannelMedia(t, codec)
	channel.Media.Store(media)
	media.track.bindingCount.Store(1)
	return channel, media
}

func ingestAndForward(channel *Channel, media *channelMedia, packets []testRTP, maxPacketBytes int) {
	forwarder := newRTPForwarder()
	for _, pkt := range packets {
		if len(pkt.raw) > maxPacketBytes {
			continue
		}
		channel.Stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
		forwarder.forward(channel, media, pkt.packet, pkt.raw, nil)
	}
}

func TestIngestStatsReportFramesAndKeyframesOfAnIntactH264Stream(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	ingestAndForward(channel, media, newTestH264GOPs(t, 2, 3), 1<<16)

	snapshot := channel.Stats.Snapshot(true, true, time.Now())
	forwarding := snapshot.Forwarding
	if forwarding.FramesForwarded != 8 || forwarding.FramesDroppedIncomplete != 0 {
		t.Fatalf("expected all 8 frames forwarded: %#v", forwarding)
	}
	if forwarding.KeyframesForwarded == nil || *forwarding.KeyframesForwarded != 2 ||
		forwarding.KeyframesDroppedIncomplete == nil || *forwarding.KeyframesDroppedIncomplete != 0 {
		t.Fatalf("expected both keyframes forwarded: %#v", forwarding)
	}
	if snapshot.RTP.LargestPacketBytes != 1400 {
		t.Fatalf("expected the largest packet to be 1400 bytes, got %d", snapshot.RTP.LargestPacketBytes)
	}
}

func TestIngestStatsReportKeyframesLostToOversizedPackets(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	ingestAndForward(channel, media, newTestH264GOPs(t, 2, 3), testPathMTULimit-1)

	snapshot := channel.Stats.Snapshot(true, true, time.Now())
	forwarding := snapshot.Forwarding
	// The browser still receives every delta frame, which is why it reports no
	// packet loss while it never decodes a frame.
	if forwarding.FramesForwarded != 6 || forwarding.FramesDroppedIncomplete != 2 {
		t.Fatalf("expected 6 delta frames forwarded and 2 keyframes dropped: %#v", forwarding)
	}
	if forwarding.KeyframesForwarded == nil || *forwarding.KeyframesForwarded != 0 ||
		forwarding.KeyframesDroppedIncomplete == nil || *forwarding.KeyframesDroppedIncomplete != 2 {
		t.Fatalf("expected every keyframe reported as dropped incomplete: %#v", forwarding)
	}
	if snapshot.RTP.LargestPacketBytes >= testPathMTULimit {
		t.Fatalf("expected no full-size packet to arrive, largest was %d", snapshot.RTP.LargestPacketBytes)
	}
	if !snapshot.Media.SeenSPS || snapshot.Media.IDRCount != 0 {
		t.Fatalf("expected parameter sets without an IDR start: %#v", snapshot.Media)
	}
	if !containsSubstring(snapshot.Diagnostics.RecentErrors, "keyframe dropped") {
		t.Fatalf("expected the dropped keyframe in recent errors: %v", snapshot.Diagnostics.RecentErrors)
	}
}

// When the lost packet is the keyframe's last one, the unit never sees its
// marker: the next frame's arrival is what abandons it.
func TestIngestStatsReportKeyframeAbandonedWithoutItsMarker(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 10}
	stream.add(9000, false, []byte{0x67, 0x42, 0xe0, 0x1f})
	stream.add(9000, false, fuAFragment(0x85, 200))
	stream.sequence++ // the marker fragment is lost
	stream.delta(12000)
	ingestAndForward(channel, media, stream.packets, 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.KeyframesDroppedIncomplete == nil || *forwarding.KeyframesDroppedIncomplete != 1 ||
		forwarding.FramesDroppedIncomplete != 2 || forwarding.FramesForwarded != 0 {
		t.Fatalf("expected the abandoned keyframe and the delta after the gap dropped: %#v", forwarding)
	}
}

func TestIngestStatsReportH265FramesWithheldUntilAKeyframe(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH265)
	packets := []testRTP{
		testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}),  // IRAP
		testRTPPacket(t, 12, 12000, true, []byte{0x02, 0x01}), // after a gap: dropped
		testRTPPacket(t, 13, 15000, true, []byte{0x02, 0x01}), // intact, but no IRAP yet
		testRTPPacket(t, 14, 18000, true, []byte{0x26, 0x01}), // IRAP restores the stream
	}
	ingestAndForward(channel, media, packets, 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 2 || forwarding.FramesDroppedIncomplete != 1 ||
		withheld(forwarding) != 1 {
		t.Fatalf("unexpected H.265 frame outcomes: %#v", forwarding)
	}
	if forwarding.KeyframesForwarded == nil || *forwarding.KeyframesForwarded != 2 {
		t.Fatalf("expected both IRAP frames counted as keyframes: %#v", forwarding)
	}
}

func TestIngestStatsOmitKeyframeCountersForJPEG(t *testing.T) {
	channel := &Channel{Stats: NewIngestStats(0, 9000, 9100)}
	channel.FramePeers.add(1, nil)
	media := mustNewChannelMedia(t, videoCodecJPEG)
	frame := jpegFixtureFrame(t, fixtureI420, 10, 9000)
	ingestAndForward(channel, media, []testRTP{frame[0], frame[2]}, 1<<16)

	forwarding := channel.Stats.Snapshot(false, false, time.Now()).Forwarding
	if forwarding.KeyframesForwarded != nil || forwarding.KeyframesDroppedIncomplete != nil {
		t.Fatalf("JPEG has no keyframes, expected the counters omitted: %#v", forwarding)
	}
}

func containsSubstring(values []string, substring string) bool {
	for _, value := range values {
		if bytes.Contains([]byte(value), []byte(substring)) {
			return true
		}
	}
	return false
}

func withSSRC(t *testing.T, packets []testRTP, ssrc uint32) []testRTP {
	t.Helper()
	moved := make([]testRTP, 0, len(packets))
	for _, pkt := range packets {
		clone := *pkt.packet
		clone.SSRC = ssrc
		raw, err := clone.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		moved = append(moved, testRTP{packet: &clone, raw: raw})
	}
	return moved
}

func requireKeyframes(t *testing.T, forwarding ForwardingSnapshot, forwarded, dropped uint64) {
	t.Helper()
	if forwarding.KeyframesForwarded == nil || *forwarding.KeyframesForwarded != forwarded ||
		forwarding.KeyframesDroppedIncomplete == nil || *forwarding.KeyframesDroppedIncomplete != dropped {
		t.Fatalf("expected %d keyframes forwarded and %d dropped: %#v", forwarded, dropped, forwarding)
	}
}

// A duplicate of a forwarded keyframe's packet arrives after its marker. It is
// no loss, and the frame after it is intact.
func TestLateDuplicateIsNotReportedAsALostKeyframe(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 100}
	stream.keyframe(9000)
	keyframeSPS := stream.packets[0]
	stream.packets = append(stream.packets, keyframeSPS)
	stream.delta(12000)
	ingestAndForward(channel, media, stream.packets, 1<<16)

	snapshot := channel.Stats.Snapshot(true, true, time.Now())
	if snapshot.Forwarding.FramesForwarded != 2 || snapshot.Forwarding.FramesDroppedIncomplete != 0 {
		t.Fatalf("expected both frames forwarded and none dropped: %#v", snapshot.Forwarding)
	}
	requireKeyframes(t, snapshot.Forwarding, 1, 0)
	if len(snapshot.Diagnostics.RecentErrors) != 0 {
		t.Fatalf("expected no errors for a duplicate: %v", snapshot.Diagnostics.RecentErrors)
	}
}

// The keyframe's marker fragment overtakes the fragment before it. The keyframe
// is dropped once, and the late fragment does not count it a second time.
func TestReorderedKeyframeFragmentIsCountedOnce(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 100}
	stream.keyframe(9000)
	stream.delta(12000)
	packets := stream.packets
	packets[3], packets[4] = packets[4], packets[3]
	ingestAndForward(channel, media, packets, 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 1 || forwarding.FramesDroppedIncomplete != 1 {
		t.Fatalf("expected the reordered keyframe dropped once and the delta forwarded: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 0, 1)
}

// With config-interval=1, parameter sets come at most once per second, so a
// keyframe may carry none. Its surviving fragments still name the IDR.
func TestLostIDRWithoutParameterSetsIsReportedAsAKeyframe(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 10}
	stream.delta(6000)
	stream.sequence++ // the IDR's first fragment is lost
	stream.add(9000, false, fuAFragment(0x05, 200))
	stream.add(9000, true, fuAFragment(0x45, 200))
	ingestAndForward(channel, media, stream.packets, 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	requireKeyframes(t, forwarding, 0, 1)
}

// A sender may repeat parameter sets in front of frames that are not IDRs. The
// browser cannot start decoding from those, so they are not keyframes.
func TestParameterSetsWithoutAnIDRAreNotAForwardedKeyframe(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 10}
	stream.add(9000, false, []byte{0x67, 0x42, 0xe0, 0x1f})
	stream.add(9000, false, []byte{0x68, 0xce, 0x38, 0x80})
	stream.add(9000, true, []byte{0x41, 0x9a, 0x9a})
	ingestAndForward(channel, media, stream.packets, 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 1 {
		t.Fatalf("expected the frame forwarded: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 0, 0)
}

// A viewer joining mid-group waits for the next IRAP without any loss: those
// frames are not reported as held back after a loss.
func TestH265ViewerJoiningMidGroupWithholdsNoFramesAfterLoss(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH265)
	media.track.bindingCount.Store(0)
	forwarder := newRTPForwarder()
	send := func(pkt testRTP) {
		channel.Stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
		forwarder.forward(channel, media, pkt.packet, pkt.raw, nil)
	}
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01})) // IRAP, no viewer yet
	send(testRTPPacket(t, 11, 12000, true, []byte{0x02, 0x01}))
	media.track.bindingCount.Store(1)
	send(testRTPPacket(t, 12, 15000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 13, 18000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 14, 21000, true, []byte{0x26, 0x01}))

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if withheld(forwarding) != 0 || forwarding.FramesDroppedIncomplete != 0 ||
		forwarding.FramesForwarded != 1 {
		t.Fatalf("expected only the IRAP forwarded and nothing reported lost: %#v", forwarding)
	}
}

// A channel outlives its senders. When a new sender's keyframes are all lost,
// a previous sender's forwarded keyframes and full-size packets must not hide it.
func TestNewSenderRestartsFrameCountersAndLargestPacket(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	ingestAndForward(channel, media, newTestH264GOPs(t, 2, 3), 1<<16)
	ingestAndForward(channel, media, withSSRC(t, newTestH264GOPs(t, 2, 3), 1234), testPathMTULimit-1)

	snapshot := channel.Stats.Snapshot(false, true, time.Now())
	requireKeyframes(t, snapshot.Forwarding, 0, 2)
	if snapshot.Forwarding.FramesForwarded != 6 {
		t.Fatalf("expected only the new sender's frames: %#v", snapshot.Forwarding)
	}
	if snapshot.RTP.LargestPacketBytes >= testPathMTULimit {
		t.Fatalf("expected the previous sender's largest packet forgotten, got %d", snapshot.RTP.LargestPacketBytes)
	}
}

func TestLargestPacketIgnoresNonVideoDatagrams(t *testing.T) {
	stats := NewIngestStats(0, 9000, 9100)
	stray := testRTPPacketForCodec(t, 7, 1, 1, true, make([]byte, 1388))
	stats.RecordRTPPacket(stray.packet, len(stray.raw), nil)
	video := testRTPPacketForCodec(t, h264RTPPayloadType, 1, 9000, true, []byte{0x41, 0x9a})
	stats.RecordRTPPacket(video.packet, len(video.raw), nil)

	if largest := stats.Snapshot(false, false, time.Now()).RTP.LargestPacketBytes; largest != len(video.raw) {
		t.Fatalf("expected the largest video packet, %d bytes, got %d", len(video.raw), largest)
	}
}

func TestRepeatedKeyframeLossTakesOneRecentError(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	channel.Stats.RecordMetadataSendError(errors.New("metadata channel closed"))
	ingestAndForward(channel, media, newTestH264GOPs(t, 12, 1), testPathMTULimit-1)

	errs := channel.Stats.Snapshot(true, true, time.Now()).Diagnostics.RecentErrors
	if len(errs) != 2 || !strings.Contains(errs[0], "metadata channel closed") ||
		!strings.Contains(errs[1], "keyframe dropped") || !strings.Contains(errs[1], "12 times in a row") {
		t.Fatalf("expected the metadata error kept and one collapsed keyframe error: %v", errs)
	}
}

// A new sender interrupts the previous one mid-keyframe. That unfinished
// keyframe was the previous sender's, not a loss on the new one.
func TestNewSenderDoesNotInheritThePreviousSendersUnfinishedFrame(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH264)
	old := &testH264Stream{t: t, sequence: 10}
	old.add(9000, false, []byte{0x67, 0x42, 0xe0, 0x1f})
	old.add(9000, false, fuAFragment(0x85, 200))
	replacement := &testH264Stream{t: t, sequence: 500}
	replacement.keyframe(30000)
	packets := append(old.packets, withSSRC(t, replacement.packets, 1234)...)
	ingestAndForward(channel, media, packets, 1<<16)

	snapshot := channel.Stats.Snapshot(true, true, time.Now())
	if snapshot.Forwarding.FramesForwarded != 1 || snapshot.Forwarding.FramesDroppedIncomplete != 0 {
		t.Fatalf("expected the new sender's keyframe forwarded and nothing dropped: %#v", snapshot.Forwarding)
	}
	requireKeyframes(t, snapshot.Forwarding, 1, 0)
	if len(snapshot.Diagnostics.RecentErrors) != 0 {
		t.Fatalf("expected no errors for the new sender: %v", snapshot.Diagnostics.RecentErrors)
	}
}

// A gap while no viewer is attached affects no viewer: one joining before the
// next IRAP waits for it as any viewer joining mid-group does.
func TestH265LossBeforeAViewerJoinsIsNotReportedAsWithheld(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH265)
	media.track.bindingCount.Store(0)
	forwarder := newRTPForwarder()
	send := func(pkt testRTP) {
		channel.Stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
		forwarder.forward(channel, media, pkt.packet, pkt.raw, nil)
	}
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}))  // IRAP, no viewer yet
	send(testRTPPacket(t, 12, 12000, true, []byte{0x02, 0x01})) // after a gap, no viewer yet
	media.track.bindingCount.Store(1)
	send(testRTPPacket(t, 13, 15000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 14, 18000, true, []byte{0x26, 0x01}))

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if withheld(forwarding) != 0 || forwarding.FramesDroppedIncomplete != 0 ||
		forwarding.FramesForwarded != 1 {
		t.Fatalf("expected the viewer to see only the IRAP and no loss: %#v", forwarding)
	}
}

// A sender lost packets and was replaced before its next IRAP. The new sender
// waits for its first IRAP like any stream start, and that wait is not
// reported as frames withheld after a loss.
func TestH265NewSenderDoesNotInheritThePreviousSendersLoss(t *testing.T) {
	channel, media := newViewedTestChannel(t, videoCodecH265)
	old := []testRTP{
		testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}),  // IRAP
		testRTPPacket(t, 12, 12000, true, []byte{0x02, 0x01}), // after a gap
	}
	replacement := withSSRC(t, []testRTP{
		testRTPPacket(t, 500, 30000, true, []byte{0x02, 0x01}),
		testRTPPacket(t, 501, 33000, true, []byte{0x02, 0x01}),
		testRTPPacket(t, 502, 36000, true, []byte{0x26, 0x01}), // IRAP
	}, 1234)
	ingestAndForward(channel, media, append(old, replacement...), 1<<16)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if withheld(forwarding) != 0 || forwarding.FramesDroppedIncomplete != 0 ||
		forwarding.FramesForwarded != 1 {
		t.Fatalf("expected the new sender's IRAP forwarded and no loss reported: %#v", forwarding)
	}
}

// withheld reads frames_withheld_awaiting_keyframe, reported for H.265 only.
func withheld(forwarding ForwardingSnapshot) uint64 {
	if forwarding.FramesWithheldAwaitingKeyframe == nil {
		return 0
	}
	return *forwarding.FramesWithheldAwaitingKeyframe
}
