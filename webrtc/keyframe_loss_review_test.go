package main

import (
	"strings"
	"testing"
	"time"
)

// Feeds packets through one forwarder, as the RTP listener does.
func newTestIngest(t *testing.T, codec videoCodec) (*Channel, *channelMedia, func(...testRTP)) {
	t.Helper()
	channel, media := newViewedTestChannel(t, codec)
	forwarder := newRTPForwarder()
	return channel, media, func(packets ...testRTP) {
		for _, pkt := range packets {
			channel.Stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
			forwarder.forward(channel, media, pkt.packet, pkt.raw, nil)
		}
	}
}

func h265FU(t *testing.T, sequence uint16, timestamp uint32, marker bool, fuHeader byte) testRTP {
	return testRTPPacket(t, sequence, timestamp, marker, []byte{49 << 1, 0x01, fuHeader, 0xaa})
}

// A fragment of a keyframe that was already dropped arrives after the next
// frame closed. It is late, not a new unit that breaks the frame after it.
func TestLateFragmentOfADroppedKeyframeBreaksNoLaterFrame(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 100}
	stream.keyframe(9000)
	stream.delta(12000)
	stream.delta(15000)
	p := stream.packets
	send(p[0], p[1], p[2], p[4], p[5], p[3], p[6])

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 2 || forwarding.FramesDroppedIncomplete != 1 {
		t.Fatalf("expected the keyframe dropped once and both deltas forwarded: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 0, 1)
}

// A packet of the frame being received arrives twice. The frame is intact.
func TestDuplicateInsideTheCurrentFrameIsIgnored(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 100}
	stream.keyframe(9000)
	p := stream.packets
	send(p[0], p[1], p[2], p[2], p[3], p[4])

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 1 || forwarding.FramesDroppedIncomplete != 0 {
		t.Fatalf("expected the keyframe forwarded: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 1, 0)
}

// One packet from another source interrupts the sender. The sender's stream
// and counters carry on as if the stray never came.
func TestStraySSRCPacketDoesNotRestartTheSender(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH264)
	packets := newTestH264GOPs(t, 2, 3)
	stray := withSSRC(t, []testRTP{testRTPPacketForCodec(t, h264RTPPayloadType, 7, 1, true, []byte{0x41, 0x9a})}, 999)
	send(packets[:6]...)
	send(stray...)
	send(packets[6:]...)

	snapshot := channel.Stats.Snapshot(true, true, time.Now())
	if snapshot.Forwarding.FramesForwarded != 8 || snapshot.Forwarding.FramesDroppedIncomplete != 0 {
		t.Fatalf("expected the sender's eight frames, no more and no loss: %#v", snapshot.Forwarding)
	}
	requireKeyframes(t, snapshot.Forwarding, 2, 0)
	if snapshot.RTP.SSRC != packets[0].packet.SSRC || snapshot.Diagnostics.EstimatedSequenceGaps != 0 {
		t.Fatalf("expected the sender kept with no gap: ssrc %d, gaps %d",
			snapshot.RTP.SSRC, snapshot.Diagnostics.EstimatedSequenceGaps)
	}
}

// Senders that repeat SPS/PPS before every frame send them with delta frames
// too; such a delta losing its slice is not a lost keyframe.
func TestLostDeltaAfterRepeatedParameterSetsIsNotAKeyframe(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH264)
	stream := &testH264Stream{t: t, sequence: 100}
	stream.keyframe(9000)
	stream.add(12000, false, []byte{0x67, 0x42, 0xe0, 0x1f})
	stream.add(12000, false, []byte{0x68, 0xce, 0x38, 0x80})
	stream.add(12000, false, fuAFragment(0x81, 200)) // lost below
	stream.add(12000, true, fuAFragment(0x41, 200))
	stream.delta(15000)
	p := stream.packets
	send(append(append([]testRTP{}, p[:7]...), p[8:]...)...)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesDroppedIncomplete != 1 {
		t.Fatalf("expected the delta dropped: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 1, 0)
}

// A viewer joins mid-group; a delta lost while it waits for the IRAP changes
// nothing it would have seen.
func TestH265DeltaLostWhileAViewerWaitsIsNotReportedAsWithheld(t *testing.T) {
	channel, media, send := newTestIngest(t, videoCodecH265)
	media.track.bindingCount.Store(0)
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}))
	media.track.bindingCount.Store(1)
	send(testRTPPacket(t, 11, 12000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 13, 15000, true, []byte{0x02, 0x01})) // after a gap
	send(testRTPPacket(t, 14, 18000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 15, 21000, true, []byte{0x26, 0x01}))

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if withheld(forwarding) != 0 || forwarding.FramesDroppedIncomplete != 1 || forwarding.FramesForwarded != 1 {
		t.Fatalf("expected one loss, nothing withheld after it, and the IRAP forwarded: %#v", forwarding)
	}
}

// While a viewer waits for an IRAP, the IRAP itself loses its last fragment.
// The frames after it are withheld because of that loss.
func TestH265AbandonedIRAPWhileAViewerWaitsIsReportedAsWithheld(t *testing.T) {
	channel, media, send := newTestIngest(t, videoCodecH265)
	media.track.bindingCount.Store(0)
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}))
	media.track.bindingCount.Store(1)
	send(testRTPPacket(t, 11, 12000, true, []byte{0x02, 0x01}))
	send(h265FU(t, 12, 15000, false, 0x80|19)) // IRAP; its end is lost
	send(testRTPPacket(t, 13, 18000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 14, 21000, true, []byte{0x02, 0x01}))

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if withheld(forwarding) != 1 || forwarding.FramesDroppedIncomplete != 2 {
		t.Fatalf("expected the IRAP and the delta after it lost and the next delta withheld: %#v", forwarding)
	}
	requireKeyframes(t, forwarding, 0, 1)
}

// A new H.265 sender's frames before its first IRAP cannot be decoded, even if
// the previous sender's stream was flowing.
func TestH265NewSenderWaitsForItsOwnIRAP(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH265)
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01}))
	send(withSSRC(t, []testRTP{
		testRTPPacket(t, 500, 30000, true, []byte{0x02, 0x01}),
		testRTPPacket(t, 501, 33000, true, []byte{0x02, 0x01}),
		testRTPPacket(t, 502, 36000, true, []byte{0x26, 0x01}),
	}, 1234)...)

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 1 || withheld(forwarding) != 0 {
		t.Fatalf("expected only the new sender's IRAP forwarded, nothing reported withheld: %#v", forwarding)
	}
}

// A keyframe forwarded between losses ends the streak: the next loss is a new
// entry, so the errors show the stream recovered.
func TestForwardedKeyframeEndsARecentErrorStreak(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH264)
	for i, pkt := range newTestH264GOPs(t, 5, 1) {
		gop := i / 6
		if gop != 2 && len(pkt.raw) > testPathMTULimit-1 {
			continue
		}
		send(pkt)
	}

	errs := channel.Stats.Snapshot(true, true, time.Now()).Diagnostics.RecentErrors
	if len(errs) != 2 || !strings.Contains(errs[0], "2 times in a row") || !strings.Contains(errs[1], "2 times in a row") {
		t.Fatalf("expected two streaks of two keyframe losses: %v", errs)
	}
}

func TestNewSenderRestartsJPEGBackpressureCount(t *testing.T) {
	stats := NewIngestStats(0, 9000, 9100)
	first := testRTPPacketForCodec(t, jpegRTPPayloadType, 1, 9000, true, []byte{0})
	stats.RecordRTPPacket(first.packet, len(first.raw), nil)
	stats.RecordJPEGFrameDroppedBackpressure()
	next := withSSRC(t, []testRTP{testRTPPacketForCodec(t, jpegRTPPayloadType, 500, 9000, true, []byte{0})}, 1234)[0]
	stats.RecordRTPPacket(next.packet, len(next.raw), nil)

	if dropped := stats.Snapshot(false, true, time.Now()).Forwarding.FramesDroppedBackpressure; dropped != 0 {
		t.Fatalf("expected the previous sender's backpressure drops forgotten, got %d", dropped)
	}
}

// A duplicate is behind the stream, not a jump forward by almost 2^16.
func TestDuplicateIsNotASequenceGap(t *testing.T) {
	stats := NewIngestStats(0, 9000, 9100)
	for _, sequence := range []uint16{10, 11, 10, 12} {
		pkt := testRTPPacketForCodec(t, h264RTPPayloadType, sequence, 9000, true, []byte{0x41, 0x9a})
		stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
	}
	snapshot := stats.Snapshot(true, false, time.Now())
	if snapshot.Diagnostics.EstimatedSequenceGaps != 0 || snapshot.RTP.LastSequenceNumber != 12 {
		t.Fatalf("expected no gap and the newest sequence 12: gaps %d, last %d",
			snapshot.Diagnostics.EstimatedSequenceGaps, snapshot.RTP.LastSequenceNumber)
	}
}

// A duplicate of a JPEG frame's last fragment is not another lost frame.
func TestDuplicateJPEGMarkerIsNotAnotherLostFrame(t *testing.T) {
	channel := &Channel{Stats: NewIngestStats(0, 9000, 9100)}
	channel.FramePeers.add(1, nil)
	media := mustNewChannelMedia(t, videoCodecJPEG)
	frame := jpegFixtureFrame(t, fixtureI420, 10, 9000)
	last := frame[len(frame)-1]
	ingestAndForward(channel, media, []testRTP{frame[0], last, last}, 1<<16)

	if dropped := channel.Stats.Snapshot(false, false, time.Now()).Forwarding.FramesDroppedIncomplete; dropped != 1 {
		t.Fatalf("expected the frame dropped once, got %d", dropped)
	}
}

func TestFramesWithheldIsReportedForH265Only(t *testing.T) {
	for _, tt := range []struct {
		codec  videoCodec
		packet func() testRTP
		want   bool
	}{
		{videoCodecH264, func() testRTP {
			return testRTPPacketForCodec(t, h264RTPPayloadType, 1, 9000, true, []byte{0x41, 0x9a})
		}, false},
		{videoCodecH265, func() testRTP { return testRTPPacket(t, 1, 9000, true, []byte{0x02, 0x01}) }, true},
	} {
		channel, _, send := newTestIngest(t, tt.codec)
		send(tt.packet())
		if got := channel.Stats.Snapshot(false, true, time.Now()).Forwarding.FramesWithheldAwaitingKeyframe != nil; got != tt.want {
			t.Fatalf("codec %v: expected frames_withheld_awaiting_keyframe reported %v", tt.codec, tt.want)
		}
	}
}

// The sequences from the QA probe on insight#280: only a packet that never
// arrives is a gap.
func TestSequenceGapsCountOnlyPacketsThatNeverArrive(t *testing.T) {
	for _, tt := range []struct {
		name      string
		sequences []uint16
		gaps      uint64
		last      uint16
	}{
		{"in order", []uint16{100, 101, 102, 103, 104, 105}, 0, 105},
		{"one pair swapped", []uint16{100, 101, 103, 102, 104, 105}, 0, 105},
		{"one duplicate", []uint16{100, 101, 101, 102, 103, 104}, 0, 104},
		{"one lost", []uint16{100, 101, 103, 104, 105}, 1, 105},
		{"across the 16-bit wrap", []uint16{65533, 65534, 65535, 0, 1, 2}, 0, 2},
		{"lost, then a duplicate", []uint16{100, 102, 102, 103}, 1, 103},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stats := NewIngestStats(0, 9000, 9100)
			for i, sequence := range tt.sequences {
				pkt := testRTPPacketForCodec(t, h264RTPPayloadType, sequence, 3000*uint32(i), true, []byte{0x41, 0x9a})
				stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
			}
			snapshot := stats.Snapshot(true, false, time.Now())
			if snapshot.Diagnostics.EstimatedSequenceGaps != tt.gaps || snapshot.RTP.LastSequenceNumber != tt.last {
				t.Fatalf("expected %d gaps and last sequence %d, got %d and %d", tt.gaps, tt.last,
					snapshot.Diagnostics.EstimatedSequenceGaps, snapshot.RTP.LastSequenceNumber)
			}
		})
	}
}

// A sender restarts its sequence and clock with the same SSRC. Its new packets
// are the newest, and a loss after the restart still counts.
func TestSameSSRCRestartRebasesSequenceGaps(t *testing.T) {
	stats := NewIngestStats(0, 9000, 9100)
	send := func(sequence uint16, timestamp uint32) {
		pkt := testRTPPacketForCodec(t, h264RTPPayloadType, sequence, timestamp, true, []byte{0x41, 0x9a})
		stats.RecordRTPPacket(pkt.packet, len(pkt.raw), nil)
	}
	send(20000, 9_000_000)
	send(20001, 9_003_000)
	send(0, 0) // restart
	send(1, 3000)
	send(3, 9000) // 2 lost

	snapshot := stats.Snapshot(true, false, time.Now())
	if snapshot.Diagnostics.EstimatedSequenceGaps != 1 || snapshot.RTP.LastSequenceNumber != 3 {
		t.Fatalf("expected the restart rebased and one gap after it: gaps %d, last %d",
			snapshot.Diagnostics.EstimatedSequenceGaps, snapshot.RTP.LastSequenceNumber)
	}
}

// A stray SSRC sends the first packet of a unit it never finishes. When the
// sender resumes, that unfinished unit is not its own, so its next frames are
// intact.
func TestStrayUnfinishedUnitDoesNotBreakTheResumedSender(t *testing.T) {
	channel, _, send := newTestIngest(t, videoCodecH265)
	send(testRTPPacket(t, 10, 9000, true, []byte{0x26, 0x01})) // IRAP
	send(withSSRC(t, []testRTP{h265FU(t, 700, 50000, false, 0x80|1)}, 999)...)
	send(testRTPPacket(t, 11, 12000, true, []byte{0x02, 0x01}))
	send(testRTPPacket(t, 12, 15000, true, []byte{0x02, 0x01}))

	forwarding := channel.Stats.Snapshot(false, true, time.Now()).Forwarding
	if forwarding.FramesForwarded != 3 || forwarding.FramesDroppedIncomplete != 0 || withheld(forwarding) != 0 {
		t.Fatalf("expected the IRAP and both deltas forwarded: %#v", forwarding)
	}
}
