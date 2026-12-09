package main

import (
	"bytes"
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
		forwarding.FramesWithheldAwaitingKeyframe != 1 {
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
