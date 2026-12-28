package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
)

const (
	ingestActiveTTL   = 3 * time.Second
	videoRTPClockRate = 90000
	maxRecentErrors   = 8
	// A recently dropped viewer stays diagnosable, but no further back than
	// that. Peers are registered per negotiation attempt, so any client that
	// retries — a reconnecting tile, or a browser that cannot decode the
	// channel — would otherwise grow these maps for as long as vf runs.
	maxRetiredPeers = 8
)

// retiredPeerStates are the connection states a peer never leaves.
func isRetiredPeerState(state string) bool {
	return state == "closed" || state == "failed"
}

// pruneRetiredPeers keeps the newest retired peers and drops the rest. Peer IDs
// are allocated monotonically, so ordering by ID is ordering by registration.
func pruneRetiredPeers(retired []uint64, delete func(uint64)) {
	if len(retired) <= maxRetiredPeers {
		return
	}
	sort.Slice(retired, func(i, j int) bool { return retired[i] < retired[j] })
	for _, id := range retired[:len(retired)-maxRetiredPeers] {
		delete(id)
	}
}

type IngestStats struct {
	mu sync.Mutex

	channel         int
	udpPort         int
	metadataUDPPort int

	firstPacketAt time.Time
	lastPacketAt  time.Time
	remoteAddr    string

	packetsReceived  uint64
	bytesReceived    uint64
	packetsForwarded uint64
	bytesForwarded   uint64
	droppedNoTrack   uint64
	writeErrors      uint64
	malformedPackets uint64

	framesForwarded                uint64
	framesDroppedIncomplete        uint64
	framesWithheldAwaitingKeyframe uint64
	keyframesForwarded             uint64
	keyframesDroppedIncomplete     uint64
	jpegFramesDroppedBackpressure  uint64

	largestPacketBytes int

	socket socketDiagnostics

	ssrc             uint32
	payloadType      uint8
	payloadTypesSeen map[uint8]uint64
	lastSequence     uint16
	lastRTPTimestamp uint32
	haveSequence     bool
	sequenceGaps     uint64
	// The first sequence number of the current baseline, and the numbers
	// received within lateSequenceWindow of the newest, to tell a late packet
	// that fills a counted gap from a duplicate.
	sequenceBase       uint16
	recentSequences    [lateSequenceWindow]uint16
	recentSequenceSeen [lateSequenceWindow]bool

	haveTransit bool
	lastTransit int64
	jitter      float64

	sampleStartedAt time.Time
	sampleBytes     uint64
	samplePackets   uint64
	bitrateBps      float64
	packetRatePPS   float64

	metadataFirstMessageAt time.Time
	metadataLastMessageAt  time.Time
	metadataRemoteAddr     string

	metadataMessagesReceived  uint64
	metadataBytesReceived     uint64
	metadataMessagesForwarded uint64
	metadataBytesForwarded    uint64
	metadataDroppedNoDC       uint64
	metadataDroppedQueueFull  uint64
	metadataSendErrors        uint64
	metadataInvalidJSON       uint64
	metadataChunkDatagrams    uint64
	metadataReassembled       uint64
	metadataReassemblyDrops   uint64

	metadataSampleStartedAt time.Time
	metadataSampleBytes     uint64
	metadataSampleMessages  uint64
	metadataBitrateBps      float64
	metadataMessageRateMPS  float64

	seenSPS                  bool
	seenPPS                  bool
	seenVPS                  bool
	mediaCodec               videoCodec
	idrCount                 uint64
	keyframeCount            uint64
	lastKeyframeRTPTimestamp uint32
	lastSPSAt                time.Time
	lastPPSAt                time.Time
	lastVPSAt                time.Time
	lastIDRAt                time.Time
	lastKeyframeAt           time.Time
	nalTypeCounts            map[uint8]uint64
	packetizationModesSeen   map[string]uint64
	// From the most recent first JPEG fragment.
	jpegHeader     jpegMainHeader
	haveJPEGHeader bool

	peers      map[uint64]string
	nextPeerID uint64

	recentErrors []string
	// The newest entry's message and how many times it repeated in a row, so a
	// steady failure takes one entry instead of pushing the others out.
	lastRecentError        string
	lastRecentErrorRepeats int
	lastRecentErrorFirstAt string

	// The sender before the last SSRC change, kept while the new SSRC has sent
	// fewer than straySSRCPackets packets: if the previous sender returns, the
	// new SSRC was a stray and the previous sender's diagnostics come back.
	previousSender         senderDiagnostics
	havePreviousSender     bool
	packetsSinceSSRCChange int
}

// What IngestStats knows about one sender, as restarted on an SSRC change.
type senderDiagnostics struct {
	ssrc                           uint32
	lastSequence                   uint16
	lastRTPTimestamp               uint32
	framesForwarded                uint64
	framesDroppedIncomplete        uint64
	framesWithheldAwaitingKeyframe uint64
	keyframesForwarded             uint64
	keyframesDroppedIncomplete     uint64
	jpegFramesDroppedBackpressure  uint64
	largestPacketBytes             int
}

type IngestStatsResponse struct {
	Time        string                  `json:"time"`
	ActiveTTLMS int64                   `json:"active_ttl_ms"`
	Channels    []ChannelIngestSnapshot `json:"channels"`
}

type ChannelIngestSnapshot struct {
	Channel       int                  `json:"channel"`
	UDPPort       int                  `json:"udp_port"`
	Metadata      MetadataSnapshot     `json:"metadata"`
	Active        bool                 `json:"active"`
	FirstPacketAt string               `json:"first_packet_at,omitempty"`
	LastPacketAt  string               `json:"last_packet_at,omitempty"`
	RemoteAddr    string               `json:"remote_addr,omitempty"`
	RTP           RTPIngestSnapshot    `json:"rtp"`
	Forwarding    ForwardingSnapshot   `json:"forwarding"`
	Media         MediaSnapshot        `json:"media"`
	WebRTC        WebRTCSnapshot       `json:"webrtc"`
	Diagnostics   *DiagnosticsSnapshot `json:"diagnostics,omitempty"`
}

type RTPIngestSnapshot struct {
	SSRC               uint32  `json:"ssrc,omitempty"`
	PayloadType        uint8   `json:"payload_type,omitempty"`
	PacketsReceived    uint64  `json:"packets_received"`
	BytesReceived      uint64  `json:"bytes_received"`
	BitrateBPS         float64 `json:"bitrate_bps"`
	PacketRatePPS      float64 `json:"packet_rate_pps"`
	LastSequenceNumber uint16  `json:"last_sequence_number,omitempty"`
	LastTimestamp      uint32  `json:"last_timestamp,omitempty"`
	// The largest video RTP packet (UDP payload) received since the current
	// sender and codec started; IPv4 and UDP add 28 bytes on the wire. Below the
	// sender's packet size, the path to Insight drops full-size datagrams.
	LargestPacketBytes int `json:"largest_packet_bytes"`
}

type ForwardingSnapshot struct {
	WebRTCTrackAttached   bool   `json:"webrtc_track_attached"`
	PacketsForwarded      uint64 `json:"packets_forwarded"`
	BytesForwarded        uint64 `json:"bytes_forwarded"`
	PacketsDroppedNoTrack uint64 `json:"packets_dropped_no_track"`
	WriteErrors           uint64 `json:"write_errors"`

	// Frames (access units) counted while a viewer is attached. A frame that
	// lost a packet before reaching Insight is dropped whole rather than passed
	// on damaged, and the outgoing sequence numbers stay continuous, so the
	// browser cannot see this loss: it shows here only. Every frame and keyframe
	// count below restarts when the codec or the sender's SSRC changes.
	FramesForwarded         uint64 `json:"frames_forwarded"`
	FramesDroppedIncomplete uint64 `json:"frames_dropped_incomplete"`
	// H.265 only: intact frames held back after a loss until a random-access
	// point restores the stream. Frames held while a viewer joins mid-group are
	// not counted.
	FramesWithheldAwaitingKeyframe *uint64 `json:"frames_withheld_awaiting_keyframe,omitempty"`
	// H.264 and H.265 only. A browser decodes nothing until a keyframe arrives,
	// so keyframes_forwarded not growing across a keyframe interval while a
	// viewer is attached means no new picture: for H.264 while frames_forwarded
	// grows, for H.265 while frames_withheld_awaiting_keyframe grows. A
	// forwarded keyframe carries its IDR or IRAP picture complete. A dropped one
	// is recognized by any surviving fragment of that picture, or by its
	// parameter sets when no fragment names another picture type; they are small
	// enough to survive when its full-size fragments are lost.
	KeyframesForwarded         *uint64 `json:"keyframes_forwarded,omitempty"`
	KeyframesDroppedIncomplete *uint64 `json:"keyframes_dropped_incomplete,omitempty"`
	// JPEG only: frames no viewer took because every viewer was behind.
	FramesDroppedBackpressure uint64 `json:"frames_dropped_backpressure,omitempty"`
}

type MetadataSnapshot struct {
	UDPPort                int     `json:"udp_port"`
	Active                 bool    `json:"active"`
	FirstMessageAt         string  `json:"first_message_at,omitempty"`
	LastMessageAt          string  `json:"last_message_at,omitempty"`
	RemoteAddr             string  `json:"remote_addr,omitempty"`
	MessagesReceived       uint64  `json:"messages_received"`
	BytesReceived          uint64  `json:"bytes_received"`
	BitrateBPS             float64 `json:"bitrate_bps"`
	MessageRateMPS         float64 `json:"message_rate_mps"`
	MessagesForwarded      uint64  `json:"messages_forwarded"`
	BytesForwarded         uint64  `json:"bytes_forwarded"`
	DroppedNoDataChan      uint64  `json:"dropped_no_data_channel"`
	DroppedQueueFull       uint64  `json:"dropped_queue_full"`
	SendErrors             uint64  `json:"send_errors"`
	InvalidJSON            uint64  `json:"invalid_json"`
	ChunkDatagramsReceived uint64  `json:"chunk_datagrams_received"`
	MessagesReassembled    uint64  `json:"messages_reassembled"`
	ReassemblyDrops        uint64  `json:"reassembly_drops"`

	MetadataCorrelationSnapshot
}

// MetadataCorrelationSnapshot reports metadata outcomes and retained frame-map
// lifecycle. The two Pending fields are instantaneous depths, the three
// VideoFirstLag fields describe the most recent matches, and the other six are
// cumulative. Every timestamped message leaves through exactly one of matched,
// expired, or evicted, or is still counted in PendingMetadata. Frame mappings
// remain reusable after a match, so their expiry and eviction are neutral buffer
// retirement rather than correlation losses.
type MetadataCorrelationSnapshot struct {
	MatchedVideoFirst    uint64 `json:"matched_video_first"`
	MatchedMetadataFirst uint64 `json:"matched_metadata_first"`
	PendingVideo         uint64 `json:"pending_video"`
	PendingMetadata      uint64 `json:"pending_metadata"`
	ExpiredVideo         uint64 `json:"expired_video"`
	ExpiredMetadata      uint64 `json:"expired_metadata"`
	EvictedVideo         uint64 `json:"evicted_video"`
	EvictedMetadata      uint64 `json:"evicted_metadata"`
	// How long after its frame a video-first message reached Insight, over the
	// most recent matches. A lag above the viewer's video sync buffer means the
	// browser has already presented the frame when the message arrives.
	VideoFirstLagRecentMedianMS *float64 `json:"video_first_lag_recent_median_ms,omitempty"`
	VideoFirstLagRecentMaxMS    *float64 `json:"video_first_lag_recent_max_ms,omitempty"`
	VideoFirstLagSamples        uint64   `json:"video_first_lag_samples"`
	// Diagnostics only; no behaviour correlates on it.
	FrameID json.RawMessage `json:"frame_id,omitempty"`
}

type MediaSnapshot struct {
	Kind      string `json:"kind"`
	Codec     string `json:"codec"`
	ClockRate int    `json:"clock_rate"`
	SeenSPS   bool   `json:"seen_sps"`
	SeenPPS   bool   `json:"seen_pps"`
	IDRCount  uint64 `json:"idr_count"`
	LastSPSAt string `json:"last_sps_at,omitempty"`
	LastPPSAt string `json:"last_pps_at,omitempty"`
	LastIDRAt string `json:"last_idr_at,omitempty"`

	SeenVPS        bool   `json:"seen_vps,omitempty"`
	KeyframeCount  uint64 `json:"keyframe_count,omitempty"`
	LastVPSAt      string `json:"last_vps_at,omitempty"`
	LastKeyframeAt string `json:"last_keyframe_at,omitempty"`

	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	JPEGType *uint8 `json:"jpeg_type,omitempty"`
	JPEGQ    uint8  `json:"jpeg_q,omitempty"`
}

type WebRTCSnapshot struct {
	PeerCount        int            `json:"peer_count"`
	ConnectionStates map[string]int `json:"connection_states"`
}

type DiagnosticsSnapshot struct {
	PayloadTypesSeen       map[string]uint64 `json:"payload_types_seen,omitempty"`
	NALTypeCounts          map[string]uint64 `json:"nal_type_counts,omitempty"`
	PacketizationModesSeen map[string]uint64 `json:"packetization_modes_seen,omitempty"`
	EstimatedSequenceGaps  uint64            `json:"estimated_sequence_gaps"`
	EstimatedJitterMS      float64           `json:"estimated_jitter_ms"`
	MalformedPackets       uint64            `json:"malformed_packets"`
	// The RTP socket's receive buffer as the kernel granted it, which caps the
	// request at net.core.rmem_max. (Linux's SO_RCVBUF reports twice this, to
	// cover its bookkeeping; this is the halved value.)
	SocketReceiveBufferBytes int `json:"socket_receive_buffer_bytes,omitempty"`
	// Datagrams the kernel discarded on the RTP socket, so vf never read them:
	// almost always because the receive buffer was full (it also counts the
	// rare datagram failing its UDP checksum). Linux only; absent where the
	// platform cannot report it.
	SocketOverflowDrops *uint64  `json:"socket_overflow_drops,omitempty"`
	RecentErrors        []string `json:"recent_errors,omitempty"`
}

type nalObservation struct {
	Type  uint8
	Start bool
	Mode  string
}

func NewIngestStats(channel, udpPort int, metadataUDPPort int) *IngestStats {
	return &IngestStats{
		channel:                channel,
		udpPort:                udpPort,
		metadataUDPPort:        metadataUDPPort,
		payloadTypesSeen:       map[uint8]uint64{},
		nalTypeCounts:          map[uint8]uint64{},
		packetizationModesSeen: map[string]uint64{},
		peers:                  map[uint64]string{},
	}
}

func (s *IngestStats) RecordRTPPacket(pkt *rtp.Packet, packetBytes int, remote net.Addr) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.firstPacketAt.IsZero() {
		s.firstPacketAt = now
	}
	s.lastPacketAt = now
	if remote != nil {
		s.remoteAddr = remote.String()
	}

	s.packetsReceived++
	s.bytesReceived += uint64(packetBytes)
	s.payloadTypesSeen[pkt.PayloadType]++
	codec := videoCodecForPayloadType(pkt.PayloadType)
	s.updateSample(packetBytes, now)
	if codec == videoCodecUnknown {
		return
	}

	if s.haveSequence && pkt.SSRC != s.ssrc && s.havePreviousSender &&
		pkt.SSRC == s.previousSender.ssrc && s.packetsSinceSSRCChange < straySSRCPackets {
		// The sender a few stray packets interrupted is back.
		s.restoreSender(s.previousSender)
		s.havePreviousSender = false
		s.packetsSinceSSRCChange = straySSRCPackets
	}
	s.packetsSinceSSRCChange++

	previousSSRC := s.ssrc
	s.payloadType = pkt.PayloadType
	newest := s.updateSequenceGap(pkt, previousSSRC)
	s.updateJitter(pkt, now)
	if s.mediaCodec != videoCodecUnknown && codec != s.mediaCodec {
		s.resetMediaDiagnostics()
	} else if s.mediaCodec != videoCodecUnknown && pkt.SSRC != previousSSRC {
		// A new sender: what the previous one delivered says nothing about it.
		s.previousSender = s.senderDiagnostics()
		s.havePreviousSender = true
		s.packetsSinceSSRCChange = 1
		s.resetFrameDiagnostics()
	}
	s.mediaCodec = codec
	if packetBytes > s.largestPacketBytes {
		s.largestPacketBytes = packetBytes
	}
	switch codec {
	case videoCodecH264:
		s.updateH264Media(pkt.Payload, now)
	case videoCodecH265:
		s.updateH265Media(pkt.Payload, pkt.Timestamp, now)
	case videoCodecJPEG:
		if header, _, err := parseJPEGPayload(pkt.Payload); err == nil && header.offset == 0 {
			s.jpegHeader, s.haveJPEGHeader = header, true
		}
	}
	// A late packet leaves the newest sequence number in place.
	if newest {
		s.lastSequence = pkt.SequenceNumber
		s.lastRTPTimestamp = pkt.Timestamp
	}
	s.ssrc = pkt.SSRC
}

func (s *IngestStats) RecordMetadataMessage(messageBytes int, remote net.Addr, payload []byte) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.metadataFirstMessageAt.IsZero() {
		s.metadataFirstMessageAt = now
	}
	s.metadataLastMessageAt = now
	if remote != nil {
		s.metadataRemoteAddr = remote.String()
	}

	s.metadataMessagesReceived++
	s.metadataBytesReceived += uint64(messageBytes)
	if len(payload) > 0 && !json.Valid(payload) {
		s.metadataInvalidJSON++
	}

	s.updateMetadataSample(messageBytes, now)
}

func (s *IngestStats) RecordMetadataReassembly(result metadataReassemblyResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if result.chunked {
		s.metadataChunkDatagrams++
	}
	if result.reassembled {
		s.metadataReassembled++
	}
	s.metadataReassemblyDrops += result.dropped
}

func (s *IngestStats) RecordMetadataForwarded(messageBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataMessagesForwarded++
	s.metadataBytesForwarded += uint64(messageBytes)
}

func (s *IngestStats) RecordMetadataDroppedNoDataChannel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataDroppedNoDC++
}

func (s *IngestStats) RecordMetadataDroppedQueueFull() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataDroppedQueueFull++
}

func (s *IngestStats) RecordMetadataSendError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataSendErrors++
	if err != nil {
		s.addRecentErrorLocked(fmt.Sprintf("metadata datachannel send failed: %v", err))
	} else {
		s.addRecentErrorLocked("metadata datachannel send failed")
	}
}

func (s *IngestStats) RecordForwarded(packetBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packetsForwarded++
	s.bytesForwarded += uint64(packetBytes)
}

// RecordVideoFrameForwarded counts an H.264 or H.265 frame sent to the viewers.
// Its packets are counted by RecordForwarded.
func (s *IngestStats) RecordVideoFrameForwarded(keyframe bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.framesForwarded++
	if keyframe {
		s.keyframesForwarded++
		// The stream recovered: a later keyframe loss is a new streak.
		s.lastRecentError = ""
	}
}

// RecordVideoFramesDropped counts the H.264 or H.265 frames one packet settled
// without forwarding them.
func (s *IngestStats) RecordVideoFramesDropped(outcome accessUnitOutcome) {
	if !outcome.abandoned && outcome.dropped == accessUnitNotDropped {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if outcome.abandoned {
		s.recordFrameIncompleteLocked(outcome.abandonedKeyframe)
	}
	switch outcome.dropped {
	case accessUnitDroppedIncomplete:
		s.recordFrameIncompleteLocked(outcome.keyframe)
	case accessUnitWithheldAwaitingKeyframe:
		s.framesWithheldAwaitingKeyframe++
	}
}

func (s *IngestStats) recordFrameIncompleteLocked(keyframe bool) {
	s.framesDroppedIncomplete++
	if keyframe {
		s.keyframesDroppedIncomplete++
		s.addRecentErrorLocked("keyframe dropped: packets were lost or arrived out of order before vf received them")
	}
}

// RecordSocketDiagnostics stores what the kernel reports about the RTP socket.
func (s *IngestStats) RecordSocketDiagnostics(diagnostics socketDiagnostics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.socket = diagnostics
}

func (s *IngestStats) RecordJPEGFrameForwarded(packets, frameBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.framesForwarded++
	s.packetsForwarded += uint64(packets)
	s.bytesForwarded += uint64(frameBytes)
}

func (s *IngestStats) RecordJPEGFrameIncomplete(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.framesDroppedIncomplete++
	s.addRecentErrorLocked(fmt.Sprintf("jpeg frame dropped: %v", err))
}

func (s *IngestStats) RecordJPEGFrameDroppedBackpressure() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jpegFramesDroppedBackpressure++
}

func (s *IngestStats) RecordJPEGSendError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErrors++
	s.addRecentErrorLocked(fmt.Sprintf("jpeg datachannel send failed: %v", err))
}

func (s *IngestStats) RecordDroppedNoTrack() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.droppedNoTrack++
}

func (s *IngestStats) RecordWriteError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErrors++
	s.addRecentErrorLocked(fmt.Sprintf("track write failed: %v", err))
}

func (s *IngestStats) RecordMalformedPacket(packetBytes int, remote net.Addr, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if remote != nil {
		s.remoteAddr = remote.String()
	}
	s.malformedPackets++
	s.addRecentErrorLocked(fmt.Sprintf("rtp unmarshal failed from %s (%d bytes): %v", s.remoteAddr, packetBytes, err))
}

func (s *IngestStats) RegisterPeer() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextPeerID++
	peerID := s.nextPeerID
	s.peers[peerID] = "new"
	return peerID
}

func (s *IngestStats) UpdatePeerState(peerID uint64, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == "" {
		state = "unknown"
	}
	s.peers[peerID] = state
	if !isRetiredPeerState(state) {
		return
	}
	retired := make([]uint64, 0, len(s.peers))
	for id, peerState := range s.peers {
		if isRetiredPeerState(peerState) {
			retired = append(retired, id)
		}
	}
	pruneRetiredPeers(retired, func(id uint64) { delete(s.peers, id) })
}

func (s *IngestStats) Snapshot(includeVerbose bool, trackAttached bool, now time.Time) ChannelIngestSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	active := !s.lastPacketAt.IsZero() && now.Sub(s.lastPacketAt) <= ingestActiveTTL
	bitrate := s.bitrateBps
	packetRate := s.packetRatePPS
	if !active {
		bitrate = 0
		packetRate = 0
	}

	codec := s.mediaCodec
	codecName := "unknown"
	if codec == videoCodecH264 {
		codecName = "H264"
	} else if codec == videoCodecH265 {
		codecName = "H265"
	} else if codec == videoCodecJPEG {
		codecName = "JPEG"
	}
	media := MediaSnapshot{
		Kind:      "video",
		Codec:     codecName,
		ClockRate: videoRTPClockRate,
		SeenSPS:   s.seenSPS,
		SeenPPS:   s.seenPPS,
		IDRCount:  s.idrCount,
		LastSPSAt: formatTime(s.lastSPSAt),
		LastPPSAt: formatTime(s.lastPPSAt),
		LastIDRAt: formatTime(s.lastIDRAt),
	}
	if codec == videoCodecH265 {
		media.SeenVPS = s.seenVPS
		media.KeyframeCount = s.keyframeCount
		media.LastVPSAt = formatTime(s.lastVPSAt)
		media.LastKeyframeAt = formatTime(s.lastKeyframeAt)
	}
	if codec == videoCodecJPEG && s.haveJPEGHeader {
		jpegType := s.jpegHeader.typ
		media.Width, media.Height = s.jpegHeader.width, s.jpegHeader.height
		media.JPEGType, media.JPEGQ = &jpegType, s.jpegHeader.q
	}

	snapshot := ChannelIngestSnapshot{
		Channel:       s.channel,
		UDPPort:       s.udpPort,
		Metadata:      s.snapshotMetadataLocked(now),
		Active:        active,
		FirstPacketAt: formatTime(s.firstPacketAt),
		LastPacketAt:  formatTime(s.lastPacketAt),
		RemoteAddr:    s.remoteAddr,
		RTP: RTPIngestSnapshot{
			SSRC:               s.ssrc,
			PayloadType:        s.payloadType,
			PacketsReceived:    s.packetsReceived,
			BytesReceived:      s.bytesReceived,
			BitrateBPS:         roundFloat(bitrate, 1),
			PacketRatePPS:      roundFloat(packetRate, 1),
			LastSequenceNumber: s.lastSequence,
			LastTimestamp:      s.lastRTPTimestamp,
			LargestPacketBytes: s.largestPacketBytes,
		},
		Forwarding: ForwardingSnapshot{
			WebRTCTrackAttached:   trackAttached,
			PacketsForwarded:      s.packetsForwarded,
			BytesForwarded:        s.bytesForwarded,
			PacketsDroppedNoTrack: s.droppedNoTrack,
			WriteErrors:           s.writeErrors,

			FramesForwarded:           s.framesForwarded,
			FramesDroppedIncomplete:   s.framesDroppedIncomplete,
			FramesDroppedBackpressure: s.jpegFramesDroppedBackpressure,
		},
		Media:  media,
		WebRTC: s.snapshotWebRTC(),
	}
	if codec == videoCodecH264 || codec == videoCodecH265 {
		keyframesForwarded, keyframesDropped := s.keyframesForwarded, s.keyframesDroppedIncomplete
		snapshot.Forwarding.KeyframesForwarded = &keyframesForwarded
		snapshot.Forwarding.KeyframesDroppedIncomplete = &keyframesDropped
	}
	if codec == videoCodecH265 {
		withheld := s.framesWithheldAwaitingKeyframe
		snapshot.Forwarding.FramesWithheldAwaitingKeyframe = &withheld
	}

	if includeVerbose {
		snapshot.Diagnostics = &DiagnosticsSnapshot{
			PayloadTypesSeen:         uint8MapToStringMap(s.payloadTypesSeen),
			NALTypeCounts:            uint8MapToStringMap(s.nalTypeCounts),
			PacketizationModesSeen:   copyStringUint64Map(s.packetizationModesSeen),
			EstimatedSequenceGaps:    s.sequenceGaps,
			EstimatedJitterMS:        roundFloat((s.jitter/videoRTPClockRate)*1000, 3),
			MalformedPackets:         s.malformedPackets,
			SocketReceiveBufferBytes: s.socket.receiveBufferBytes,
			SocketOverflowDrops:      s.socket.overflowDropsPointer(),
			RecentErrors:             append([]string(nil), s.recentErrors...),
		}
	}

	return snapshot
}

func (s *IngestStats) snapshotMetadataLocked(now time.Time) MetadataSnapshot {
	active := !s.metadataLastMessageAt.IsZero() && now.Sub(s.metadataLastMessageAt) <= ingestActiveTTL
	bitrate := s.metadataBitrateBps
	messageRate := s.metadataMessageRateMPS
	if !active {
		bitrate = 0
		messageRate = 0
	}
	return MetadataSnapshot{
		UDPPort:                s.metadataUDPPort,
		Active:                 active,
		FirstMessageAt:         formatTime(s.metadataFirstMessageAt),
		LastMessageAt:          formatTime(s.metadataLastMessageAt),
		RemoteAddr:             s.metadataRemoteAddr,
		MessagesReceived:       s.metadataMessagesReceived,
		BytesReceived:          s.metadataBytesReceived,
		BitrateBPS:             roundFloat(bitrate, 1),
		MessageRateMPS:         roundFloat(messageRate, 1),
		MessagesForwarded:      s.metadataMessagesForwarded,
		BytesForwarded:         s.metadataBytesForwarded,
		DroppedNoDataChan:      s.metadataDroppedNoDC,
		DroppedQueueFull:       s.metadataDroppedQueueFull,
		SendErrors:             s.metadataSendErrors,
		InvalidJSON:            s.metadataInvalidJSON,
		ChunkDatagramsReceived: s.metadataChunkDatagrams,
		MessagesReassembled:    s.metadataReassembled,
		ReassemblyDrops:        s.metadataReassemblyDrops,
	}
}

// updateSequenceGap counts the sequence numbers skipped by a jump forward, and
// takes one back when a late packet fills a counted gap, so reordering is not
// loss. It reports whether pkt is the sender's newest packet. As in the
// forwarder, a packet behind by more than lateSequenceWindow numbers or a
// second of media is a restart of the sender's sequence, which starts a new
// baseline.
func (s *IngestStats) updateSequenceGap(pkt *rtp.Packet, previousSSRC uint32) bool {
	sequence := pkt.SequenceNumber
	if !s.haveSequence || pkt.SSRC != previousSSRC {
		s.haveSequence = true
		s.rebaseSequence(sequence)
		return true
	}
	ahead := int16(sequence - s.lastSequence)
	age := int32(s.lastRTPTimestamp - pkt.Timestamp)
	switch {
	case ahead > 0:
		s.sequenceGaps += uint64(ahead - 1)
		s.markSequenceReceived(sequence)
		return true
	case ahead > -lateSequenceWindow && age >= -lateTimestampWindow && age <= lateTimestampWindow:
		slot := sequence % lateSequenceWindow
		duplicate := ahead == 0 || (s.recentSequenceSeen[slot] && s.recentSequences[slot] == sequence)
		if !duplicate && int16(sequence-s.sequenceBase) > 0 && s.sequenceGaps > 0 {
			s.sequenceGaps--
		}
		s.markSequenceReceived(sequence)
		return false
	default:
		s.rebaseSequence(sequence)
		return true
	}
}

func (s *IngestStats) rebaseSequence(sequence uint16) {
	s.sequenceBase = sequence
	clear(s.recentSequenceSeen[:])
	s.markSequenceReceived(sequence)
}

func (s *IngestStats) markSequenceReceived(sequence uint16) {
	slot := sequence % lateSequenceWindow
	s.recentSequences[slot] = sequence
	s.recentSequenceSeen[slot] = true
}

func (s *IngestStats) updateJitter(pkt *rtp.Packet, now time.Time) {
	arrivalRTPUnits := (now.UnixNano() * videoRTPClockRate) / int64(time.Second)
	transit := arrivalRTPUnits - int64(pkt.Timestamp)
	if s.haveTransit {
		d := transit - s.lastTransit
		if d < 0 {
			d = -d
		}
		s.jitter += (float64(d) - s.jitter) / 16
	}
	s.lastTransit = transit
	s.haveTransit = true
}

func (s *IngestStats) updateSample(packetBytes int, now time.Time) {
	if s.sampleStartedAt.IsZero() {
		s.sampleStartedAt = now
	}
	s.sampleBytes += uint64(packetBytes)
	s.samplePackets++

	elapsed := now.Sub(s.sampleStartedAt)
	if elapsed < time.Second {
		return
	}
	seconds := elapsed.Seconds()
	s.bitrateBps = (float64(s.sampleBytes) * 8) / seconds
	s.packetRatePPS = float64(s.samplePackets) / seconds
	s.sampleStartedAt = now
	s.sampleBytes = 0
	s.samplePackets = 0
}

func (s *IngestStats) updateMetadataSample(messageBytes int, now time.Time) {
	if s.metadataSampleStartedAt.IsZero() {
		s.metadataSampleStartedAt = now
	}
	s.metadataSampleBytes += uint64(messageBytes)
	s.metadataSampleMessages++

	elapsed := now.Sub(s.metadataSampleStartedAt)
	if elapsed < time.Second {
		return
	}
	seconds := elapsed.Seconds()
	s.metadataBitrateBps = (float64(s.metadataSampleBytes) * 8) / seconds
	s.metadataMessageRateMPS = float64(s.metadataSampleMessages) / seconds
	s.metadataSampleStartedAt = now
	s.metadataSampleBytes = 0
	s.metadataSampleMessages = 0
}

func (s *IngestStats) updateH264Media(payload []byte, now time.Time) {
	for _, obs := range parseH264NALObservations(payload) {
		s.nalTypeCounts[obs.Type]++
		if obs.Mode != "" {
			s.packetizationModesSeen[obs.Mode]++
		}
		switch obs.Type {
		case 5:
			if obs.Start {
				s.idrCount++
				s.lastIDRAt = now
			}
		case 7:
			s.seenSPS = true
			s.lastSPSAt = now
		case 8:
			s.seenPPS = true
			s.lastPPSAt = now
		}
	}
}

func (s *IngestStats) updateH265Media(payload []byte, rtpTimestamp uint32, now time.Time) {
	for _, observation := range parseH265NALObservations(payload) {
		s.nalTypeCounts[observation.Type]++
		if observation.Mode != "" {
			s.packetizationModesSeen[observation.Mode]++
		}
		if observation.Start && observation.Type >= 16 && observation.Type <= 23 {
			if s.keyframeCount == 0 || s.lastKeyframeRTPTimestamp != rtpTimestamp {
				s.keyframeCount++
				s.lastKeyframeAt = now
				s.lastKeyframeRTPTimestamp = rtpTimestamp
			}
		}
		switch observation.Type {
		case 32:
			s.seenVPS = true
			s.lastVPSAt = now
		case 33:
			s.seenSPS = true
			s.lastSPSAt = now
		case 34:
			s.seenPPS = true
			s.lastPPSAt = now
		}
	}
}

func (s *IngestStats) resetMediaDiagnostics() {
	s.seenSPS = false
	s.seenPPS = false
	s.seenVPS = false
	s.idrCount = 0
	s.keyframeCount = 0
	s.lastKeyframeRTPTimestamp = 0
	s.lastSPSAt = time.Time{}
	s.lastPPSAt = time.Time{}
	s.lastVPSAt = time.Time{}
	s.lastIDRAt = time.Time{}
	s.lastKeyframeAt = time.Time{}
	s.haveJPEGHeader = false
	clear(s.nalTypeCounts)
	clear(s.packetizationModesSeen)
	s.havePreviousSender = false
	s.resetFrameDiagnostics()
}

// resetFrameDiagnostics forgets the frame counts and packet size of the
// previous codec or sender. A channel outlives its senders, and these are read
// against absolute values (keyframes_forwarded staying 0, largest_packet_bytes
// below the sender's packet size), which a previous sender's history would mask.
func (s *IngestStats) resetFrameDiagnostics() {
	s.framesForwarded = 0
	s.framesDroppedIncomplete = 0
	s.framesWithheldAwaitingKeyframe = 0
	s.keyframesForwarded = 0
	s.keyframesDroppedIncomplete = 0
	s.jpegFramesDroppedBackpressure = 0
	s.largestPacketBytes = 0
	s.lastRecentError = ""
}

func (s *IngestStats) senderDiagnostics() senderDiagnostics {
	return senderDiagnostics{
		ssrc:                           s.ssrc,
		lastSequence:                   s.lastSequence,
		lastRTPTimestamp:               s.lastRTPTimestamp,
		framesForwarded:                s.framesForwarded,
		framesDroppedIncomplete:        s.framesDroppedIncomplete,
		framesWithheldAwaitingKeyframe: s.framesWithheldAwaitingKeyframe,
		keyframesForwarded:             s.keyframesForwarded,
		keyframesDroppedIncomplete:     s.keyframesDroppedIncomplete,
		jpegFramesDroppedBackpressure:  s.jpegFramesDroppedBackpressure,
		largestPacketBytes:             s.largestPacketBytes,
	}
}

func (s *IngestStats) restoreSender(sender senderDiagnostics) {
	s.ssrc = sender.ssrc
	s.lastSequence = sender.lastSequence
	s.lastRTPTimestamp = sender.lastRTPTimestamp
	s.framesForwarded = sender.framesForwarded
	s.framesDroppedIncomplete = sender.framesDroppedIncomplete
	s.framesWithheldAwaitingKeyframe = sender.framesWithheldAwaitingKeyframe
	s.keyframesForwarded = sender.keyframesForwarded
	s.keyframesDroppedIncomplete = sender.keyframesDroppedIncomplete
	s.jpegFramesDroppedBackpressure = sender.jpegFramesDroppedBackpressure
	s.largestPacketBytes = sender.largestPacketBytes
}

func (s *IngestStats) snapshotWebRTC() WebRTCSnapshot {
	states := map[string]int{}
	peerCount := 0
	for _, state := range s.peers {
		states[state]++
		if state != "closed" && state != "failed" {
			peerCount++
		}
	}
	return WebRTCSnapshot{PeerCount: peerCount, ConnectionStates: states}
}

func (s *IngestStats) addRecentErrorLocked(message string) {
	if message == "" {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if len(s.recentErrors) > 0 && message == s.lastRecentError {
		s.lastRecentErrorRepeats++
		s.recentErrors[len(s.recentErrors)-1] = fmt.Sprintf("%s %s (%d times in a row, last at %s)",
			s.lastRecentErrorFirstAt, message, s.lastRecentErrorRepeats, now)
		return
	}
	s.lastRecentError = message
	s.lastRecentErrorRepeats = 1
	s.lastRecentErrorFirstAt = now
	s.recentErrors = append(s.recentErrors, fmt.Sprintf("%s %s", now, message))
	if len(s.recentErrors) > maxRecentErrors {
		s.recentErrors = s.recentErrors[len(s.recentErrors)-maxRecentErrors:]
	}
}

func parseH264NALObservations(payload []byte) []nalObservation {
	if len(payload) == 0 {
		return nil
	}
	nalType := payload[0] & 0x1f
	switch nalType {
	case 1, 2, 3, 4, 5, 6, 7, 8, 9:
		return []nalObservation{{Type: nalType, Start: true, Mode: "single-nal"}}
	case 24:
		return parseSTAPA(payload)
	case 28:
		if len(payload) < 2 {
			return nil
		}
		return []nalObservation{{
			Type:  payload[1] & 0x1f,
			Start: payload[1]&0x80 != 0,
			Mode:  "fu-a",
		}}
	default:
		return []nalObservation{{Type: nalType, Start: true, Mode: "other"}}
	}
}

func parseSTAPA(payload []byte) []nalObservation {
	var observations []nalObservation
	offset := 1
	for offset+2 <= len(payload) {
		size := int(payload[offset])<<8 | int(payload[offset+1])
		offset += 2
		if size <= 0 || offset+size > len(payload) {
			break
		}
		observations = append(observations, nalObservation{
			Type:  payload[offset] & 0x1f,
			Start: true,
			Mode:  "stap-a",
		})
		offset += size
	}
	return observations
}

func parseH265NALObservations(payload []byte) []nalObservation {
	if len(payload) < 2 {
		return nil
	}
	nalType := (payload[0] >> 1) & 0x3f
	switch {
	case nalType <= 47:
		return []nalObservation{{Type: nalType, Start: true, Mode: "single-nal"}}
	case nalType == 48:
		return parseH265AP(payload)
	case nalType == 49:
		if len(payload) < 3 {
			return nil
		}
		return []nalObservation{{
			Type:  payload[2] & 0x3f,
			Start: payload[2]&0x80 != 0,
			Mode:  "fu",
		}}
	default:
		return []nalObservation{{Type: nalType, Start: true, Mode: "other"}}
	}
}

func parseH265AP(payload []byte) []nalObservation {
	var observations []nalObservation
	for offset := 2; offset+2 <= len(payload); {
		size := int(payload[offset])<<8 | int(payload[offset+1])
		offset += 2
		if size < 2 || offset+size > len(payload) {
			break
		}
		observations = append(observations, nalObservation{
			Type:  (payload[offset] >> 1) & 0x3f,
			Start: true,
			Mode:  "ap",
		})
		offset += size
	}
	return observations
}

func shouldIncludeAll(r *http.Request) bool {
	return truthyQuery(r, "all")
}

func shouldIncludeVerbose(r *http.Request) bool {
	return truthyQuery(r, "verbose")
}

func truthyQuery(r *http.Request, key string) bool {
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return value == "1" || value == "true" || value == "yes" || value == "on"
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func roundFloat(value float64, precision int) float64 {
	scale := 1.0
	for i := 0; i < precision; i++ {
		scale *= 10
	}
	if value >= 0 {
		return float64(int(value*scale+0.5)) / scale
	}
	return float64(int(value*scale-0.5)) / scale
}

func uint8MapToStringMap(input map[uint8]uint64) map[string]uint64 {
	if len(input) == 0 {
		return nil
	}
	keys := make([]int, 0, len(input))
	for key := range input {
		keys = append(keys, int(key))
	}
	sort.Ints(keys)
	output := make(map[string]uint64, len(input))
	for _, key := range keys {
		output[strconv.Itoa(key)] = input[uint8(key)]
	}
	return output
}

func copyStringUint64Map(input map[string]uint64) map[string]uint64 {
	if len(input) == 0 {
		return nil
	}
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	output := make(map[string]uint64, len(input))
	for _, key := range keys {
		output[key] = input[key]
	}
	return output
}
