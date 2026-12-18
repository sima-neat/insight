---
name: sima-use-neat-insight
description: Use when working with the neat-insight Flask API, frontend, media sources, streaming source controls, vf viewer URLs, UDP/RTP ingest statistics, WebRTC egress/browser statistics, metrics endpoints, health checks, or coding-agent API documentation for neat-insight. This skill helps agents inspect service state, upload/delete/inspect media, assign and control media-source streams, debug inbound vf streams and browser delivery, build viewer links, and understand endpoint request/response contracts.
---

# Use Neat Insight

## Overview

Use the neat-insight HTTP API as the control plane for media management, streaming source playback, runtime metrics, environment metadata, and frontend serving. Prefer these APIs over editing persisted state files directly unless the user explicitly asks for low-level debugging.

Default local backend URL is `https://127.0.0.1:9900`. The service uses a local mkcert certificate in normal development, so local API clients may need to trust mkcert or pass an insecure TLS option for diagnostics.

User-facing documentation lives at `https://developer.sima.ai/software/tools/insight/`. Read that documentation when the user asks for conceptual guidance, SDK usage, UI workflows, or installation instructions rather than endpoint-level API details.

Insight is bundled with the Neat Development Environment and can also be installed on a Modalix DevKit with `sima-cli neat install insight@<ref>`. In the SDK, Insight provides RTSP media-source control and WebRTC video rendering from inside the SDK container while exposing host ports that external devices, including a DevKit, can connect to.

## SDK Status And Port Mapping

When running inside the Neat Development Environment, check service state before debugging media paths:

```bash
insight-admin status
neat --json
```

`insight-admin status` checks the supervised Insight service. `neat --json` reports the SDK-visible Insight state and `exposedPorts` map. The port map is the source of truth for clients outside the SDK container.

Default container ports are:

| Name | Default host/container port | Purpose |
| --- | --- | --- |
| `mainUI` | TCP `9900` | Main Insight UI and API. |
| `videoUI` | TCP `8081` | WebRTC Video Viewer UI. |
| `rtsp.tcp` | TCP `8554` | RTSP media-source server. |
| `videoUDP` | UDP `9000-9079` | Video RTP ingest for viewer channels `0-79`. |
| `metadataUDP` | UDP `9100-9179` | Metadata JSON ingest for viewer channels `0-79`. |
| `webRTC` | UDP `40000-40199` by default | WebRTC media transport range. |
| `webSSH` | TCP `8022` | Browser shell to a paired DevKit when available. |

If default host ports are already in use, `sima-cli` can allocate non-default host ports. Do not assume `9900`, `8081`, `8554`, `9000`, or `9100` are the browser/device-facing ports. Parse `neat --json` and use `exposedPorts[*].hostPortStart` and `hostPortEnd`.

Example `neat --json` shape:

```json
{
  "exposedPorts": [
    {"hostPortEnd": null, "hostPortStart": 9900, "name": "mainUI", "protocol": "tcp"},
    {"hostPortEnd": 9179, "hostPortStart": 9100, "name": "metadataUDP", "protocol": "udp"},
    {"hostPortEnd": null, "hostPortStart": 8554, "name": "rtsp.tcp", "protocol": "tcp"},
    {"hostPortEnd": 9079, "hostPortStart": 9000, "name": "videoUDP", "protocol": "udp"},
    {"hostPortEnd": null, "hostPortStart": 8081, "name": "videoUI", "protocol": "tcp"},
    {"hostPortEnd": 40199, "hostPortStart": 40000, "name": "webRTC", "protocol": "udp"},
    {"hostPortEnd": null, "hostPortStart": 8022, "name": "webSSH", "protocol": "tcp"}
  ],
  "insight": {
    "serviceState": "Running",
    "venv": "/opt/neat-insight/venv",
    "webUiUrl": "https://10.0.0.210:9900"
  }
}
```

Endpoint selection rules:

- Browser or external device opening Insight UI: use `insight.webUiUrl` or `mainUI`.
- Browser opening Video Viewer: prefer `/api/viewer-url`, because it uses the mapped `videoUI` port.
- Application inside the SDK container consuming RTSP sources: use `rtsp://127.0.0.1:8554/srcN`.
- Application on a DevKit or another external machine consuming RTSP sources from SDK Insight: use `rtsp://<sdk-host-ip>:<rtsp.tcp hostPortStart>/srcN`.
- Application inside the SDK container sending video or metadata to the viewer: use UDP `9000 + channel` and `9100 + channel`.
- Application on a DevKit or another external machine sending video or metadata to SDK Insight: use `<sdk-host-ip>:<videoUDP hostPortStart + channel>` and `<sdk-host-ip>:<metadataUDP hostPortStart + channel>`.

Keep video and metadata channel numbers aligned. For channel `N`, video goes to the `videoUDP` start port plus `N`, and metadata goes to the `metadataUDP` start port plus `N`.

## Operating Rules

- Call `/api/health` first when connecting to a running neat-insight instance.
- Use JSON request bodies for POST endpoints except `/api/upload/media`, which uses multipart form field `file`.
- Treat file paths returned by media APIs as relative paths under the neat-insight media directory. Do not send absolute host paths to media-source APIs.
- Use `/api/mediasrc` to read source state before changing assignments or playback.
- Stop active media sources before destructive media operations when possible. `/api/delete-media` also clears matching assignments and cached FPS renditions for deleted files, including files inside a deleted directory.
- Peripherals never captures video: SiMa Sentinel on the board discovers the cameras and microphones (`/run/simaai-sentinel/api.sock`, `GET /v1/peripherals`), and Insight only reads its catalog; only an explicit camera preview captures video and only an explicit microphone test records audio. When Sentinel is missing or fails, surface its error (`peripheral_*` codes, install or update with `sima-cli neat install sentinel`); never add an Insight-side hardware scan as a fallback.
- Preview is the only Peripherals operation that touches the sensor, and only while it runs: over the board connection Insight runs `gst-launch-1.0` (`libcamerasrc` for MIPI, `v4l2src` on the `/dev/v4l/by-id` path for USB, or on `/dev/videoN` only after a Sentinel rescan still reports the scanned camera id there with the same vendor, product and serial; otherwise `409 stale_snapshot`) that writes multipart JPEG (at most 640 px wide, up to 15 fps) to stdout, and relays it at the session's `stream_url` as `multipart/x-mixed-replace`. It uses no vf channel, UDP port, or PyNeat. Discovery never captures. A failed start carries the pipeline's stderr in `detail`. The session's `camera_fps` is the rate the camera runs at: a USB mode's own rate; for MIPI, Sentinel's `max_fps` from one Sentinel rescan after the first frame (no Insight scan is recorded and the preview keeps running), `null` until then or when Sentinel cannot report it.
- Board-facing features (Peripherals) use one selected board from `/api/board`: a saved manual target, else the board Insight runs on, else the SDK-paired DevKit (`DEVKIT_SYNC_DEVKIT_IP`, `_USER`, `_PORT`). Select a board with `POST /api/board/select` only when the user names one; never send passwords, because authentication uses the SSH keys of the account running Insight. For an SSH selection, the DevKit shell targets that board; an on-board selection falls back to the SDK-paired DevKit. Browser launch is enabled only for an SDK-paired target using the default `sima` account; remote Stats still reads its original `cfg.json` target.
- Use `/api/viewer-url` for vf viewer links instead of hand-building them when the browser target should match the current backend host.
- Use `/api/ingest/stats` when debugging whether RTP reaches vf before assuming a browser, ICE, or decoder problem.
- Use `/api/egress/stats` when RTP reaches vf but the browser does not decode, render, or keep a stable WebRTC session.
- Use `neat-insight-metadata-test` or `neat_insight/tools/multisrc-harness.sh` when vf metadata/DataChannel behavior needs reproducible synthetic traffic.
- Overlay colors are assigned per identity from one palette (`webrtc/static/js/metadata-colors.js`): class label for detection, segmentation and classification, `id` for tracking and pose. See `docs/user-interface.md#metadata-colors` before judging colors in a screenshot.
- Use the SDK port map before instructing DevKit-side apps or external tools to connect to Insight. Default ports only apply when the SDK was able to publish the defaults.
- For RTSP media-source URLs copied from the UI, adjust the host and port when the consumer is outside the SDK container.
- Test overlay rendering on `videoUI`, not `mainUI`. Only the vf viewer loads `/static/drawing.js`; the console's Video Viewer bundles no overlay renderer and draws only what a browser cached from an older install.
- Hard-reload the viewer after installing a new Insight before trusting a rendering result. A browser can serve a stale `drawing.js` for days.
- Global Viewer Configuration saves are authoritative: they clear stored channel settings so the change takes effect everywhere. Settings opened from a tile create a later channel override; **Use Global Settings** discards it. Metadata types also have a **Show Overlay** switch; use it instead of treating style rows as visibility controls.
- **Panel Transparency** in the 3D Pose tab adds transparency to auxiliary-panel surfaces without fading the visualization or controls. A global save applies the value to every channel.
- Read `messages_forwarded` as DataChannel delivery, not correlation success. Zero forwarded with peers attached cannot distinguish no viewer from no match; use the correlation counters below.
- Reproduce overlay loss against a wall-clock-paced source before blaming Insight. Metadata pairs with video within one millisecond, so a pipeline that stamps its two branches from different clocks drifts out of tolerance permanently. Model latency does not move source PTS; a known cause is an internal graph boundary replacing source PTS with appsrc running time (sima-neat/core#654).
- Keep changes here proportionate and comment only invariants. Pull requests have been rejected for size and comment density with correct behaviour; value justifications belong in the pull request body.
- A source with `state: "external"` is held by a publisher Insight did not start. Do not call start/assign/stop on it (409); call `/api/mediasrc/takeover` only when the user explicitly wants that stream disconnected. Bulk endpoints leave the external stream alone and report such slots in `skipped_external`; `reset` still clears the stored assignment of every slot.
- A source with `state: "pulled"` is a network stream Insight pulls into the slot (session-only). Do not call start/assign/prepare/takeover on it (409); call stop only when the user wants the pull released. Stop All and Reset stop pulls too and report them in `stopped_pulled`; Auto Assign and Bulk Start skip such slots and report them in `skipped_pulled`. Never echo the URL a user gave for a pull with its credentials; the API never returns them.

## Health And Metrics

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/health` | Return service identity, status, UTC timestamp, and the startup-scoped browser ICE address/public origin applied by Insight. |
| `GET` | `/api/metrics` | Return a point-in-time system metrics payload with CPU, memory, disk, temperature, MLA, remote, and `pipeline_status` compatibility fields. |
| `GET` | `/api/neat-metrics` | Open a server-sent events stream of JSON metrics events from the local metrics broker. |
| `GET` | `/api/ingest/stats` | Return active vf UDP/RTP ingest streams and compact transport, media, forwarding, and WebRTC stats. |
| `GET` | `/api/egress/stats` | Return active vf WebRTC egress peers with RTCP feedback and browser decode/render stats. |
| `GET` | `/api/logs/<logname>` | Return recent `EV74` or `syslog` lines as `text/plain`; unknown or missing logs return 404. |
| `GET` | `/api/system/tools` | Return booleans for `ffmpeg`, `ffprobe`, and `gst-launch-1.0` availability on `PATH`. |

Example:

```bash
curl -k https://127.0.0.1:9900/api/health
curl -k https://127.0.0.1:9900/api/metrics
curl -k https://127.0.0.1:9900/api/ingest/stats
curl -k https://127.0.0.1:9900/api/egress/stats
curl -k https://127.0.0.1:9900/api/system/tools
```

## Ingest Stats

`/api/ingest/stats` proxies vf's non-decoding ingest stats for both video RTP (UDP `9000-9079`) and metadata JSON (UDP `9100-9179`). Use it to answer whether UDP is reaching vf, whether vf has a WebRTC track attached (or, for JPEG, an open viewer DataChannel), whether H.264 or H.265 parameter sets and keyframes are present, and whether metadata is flowing to the viewer.

| Query | Behavior |
| --- | --- |
| none | Return active channels only with compact stats. |
| `all=1` | Include inactive channels, useful for checking configured UDP ports. |
| `verbose=1` | Include diagnostics such as NAL type counts, payload type history, estimated sequence gaps, jitter estimate, malformed packet count, socket receive buffer and overflow drops, and recent errors. |
| `all=1&verbose=1` | Return the full diagnostic view for all vf channels. |

Each channel includes top-level RTP identity fields, an `rtp` object, a `forwarding` object, a `media` object, a `webrtc` object, plus a `metadata` object for the UDP JSON ingest + DataChannel forwarding path. A healthy inbound H.264 stream should normally show increasing `rtp.packets_received`, nonzero `rtp.bitrate_bps`, `media.seen_sps`, `media.seen_pps`, and periodic `media.idr_count` growth. A healthy H.265 stream should also show `media.seen_vps` and periodic `media.keyframe_count` growth. A healthy JPEG stream (RTP payload type 26, RFC 2435) shows `media.codec` `JPEG` with `media.width`, `media.height`, `media.jpeg_type` and `media.jpeg_q` from each frame's first fragment, and, while a viewer is open, `forwarding.frames_forwarded` rising at the frame rate with `forwarding.frames_dropped_incomplete` flat; it has no parameter sets or keyframes. vf rebuilds each frame into a complete JPEG and sends it unchanged over the viewer's `jpeg` DataChannel (no host decode or encode), so `forwarding.packets_forwarded` counts the RTP packets of delivered frames, `frames_dropped_incomplete` counts frames that lost a packet or could not be rebuilt (reason in `diagnostics.recent_errors`), and `frames_dropped_backpressure` counts frames no viewer took because every viewer was behind. Metadata should show increasing `metadata.messages_received`. If it grows while `metadata.messages_forwarded` stays flat, inspect the correlation outcomes below before moving to the DataChannel.

For H.264 and H.265, `forwarding` also counts frames while a viewer is attached: `frames_forwarded`, `frames_dropped_incomplete`, `keyframes_forwarded` and `keyframes_dropped_incomplete`, plus `frames_withheld_awaiting_keyframe` for H.265 frames held back after a loss until a random-access point (frames held while a viewer joins mid-group are not counted). vf drops a frame that lost a packet before it arrived, and it numbers the packets it sends without gaps, so the browser reports no loss for these frames: they show here only. A browser decodes nothing until it gets a keyframe. For every codec, the `forwarding` frame and keyframe counters (JPEG's `frames_dropped_backpressure` too) and `rtp.largest_packet_bytes`, the largest packet since the sender started, restart when the codec or the sender's SSRC changes, so they describe the current sender.

### Keyframes that never arrive

`keyframes_forwarded` not growing across a keyframe interval (Neat sends one every 3 s by default) while a viewer is attached means the viewer gets no new picture. For H.264, `frames_forwarded` keeps growing, and the browser reports packets arriving, no loss, and `frames_received` `0` with a growing PLI count. For H.265, vf withholds the frames after a lost keyframe, so `frames_forwarded` and `packets_forwarded` stay flat, the browser receives no packets at all, and `frames_withheld_awaiting_keyframe` grows instead. Look at how the keyframes were lost:

| Signal | Meaning |
| --- | --- |
| `keyframes_dropped_incomplete` rising with `media.seen_sps` true and no new keyframe (`media.idr_count` for H.264, `media.keyframe_count` for H.265) | Each keyframe's parameter sets or small fragments arrive, but some of its full-size fragments never do. |
| `rtp.largest_packet_bytes` below the sender's packet size (1200 bytes for Neat builds that include sima-neat/core#1776, 1400 for earlier builds and GStreamer's default) | The network path drops full-size datagrams. A tunnel MTU of 1280 (CloudEx) loses every datagram above 1252 bytes of RTP. Lower the sender's RTP packet size. |
| `diagnostics.socket_overflow_drops` rising (Linux only) | The kernel discarded datagrams on vf's socket, almost always because its receive buffer was full. `diagnostics.socket_receive_buffer_bytes` is the buffer the kernel granted, capped by `net.core.rmem_max` (Linux's own `SO_RCVBUF` reports twice this). |

`rtp.largest_packet_bytes` counts the RTP packet, the UDP payload; IPv4 and UDP add 28 bytes on the wire.

Examples:

```bash
curl -k https://127.0.0.1:9900/api/ingest/stats
curl -k 'https://127.0.0.1:9900/api/ingest/stats?all=1&verbose=1'
```

### Metadata Correlation

Overlays are drawn only when a metadata message is matched to the video frame it
describes. Insight matches `metadata.timestamp * 90` against the incoming video
RTP timestamp within ±90 units — one millisecond. Use these fields inside each
channel's `metadata` object to attribute an overlay failure without a packet
capture.

| Field | Meaning |
| --- | --- |
| `matched_video_first` | Metadata matched a frame that was already retained. |
| `matched_metadata_first` | Metadata waited, and a later frame released it. |
| `pending_video` | Frame timestamp mappings retained now for lookup; matches do not remove them. |
| `pending_metadata` | Messages waiting now for their frame. |
| `expired_video` | Frame mappings retired after retention, whether or not they matched metadata. |
| `expired_metadata` | Messages that aged past retention without matching. |
| `evicted_video` | Frame mappings retired inside retention, by capacity or a source restart, whether or not they matched metadata. |
| `evicted_metadata` | Messages dropped inside retention, by capacity or a source restart. |
| `video_first_lag_recent_median_ms` | Median time between a frame's arrival and its metadata's arrival, over the most recent video-first matches. Omitted without samples. |
| `video_first_lag_recent_max_ms` | Largest such lag among the same matches. Omitted without samples. |
| `video_first_lag_samples` | Number of matches the two lag values are based on, at most 256. |
| `messages_forwarded` | Delivered to a browser DataChannel. Not a correlation result. |
| `dropped_no_data_channel` | Reached forwarding, but no browser peer accepted it. |
| `frame_id` | Latest producer frame identifier. Diagnostics only; nothing correlates on it. |

A frame may be described by several metadata types at once. Send one message per
type, all carrying the source frame's `timestamp` in integer milliseconds; the
correlator matches each against the retained frame mapping, and the viewer draws
every type it holds for that frame.
A separate panel accepts `type: "auxiliary-visualization"` for data that should
not cover the video. Its generic `data` object requires `schema_version: 1`, a
stable `id`, a registered `renderer`, and an object `payload`. Auxiliary views
require the exact correlated RTP timestamp; a matched view may remain for 160 ms
across a delivery gap. Multiple IDs become tabs. Keep their channel and source
PTS identical to the video and overlay messages.
The built-in `blazepose-3d` renderer reads named finite `x`, `y`, and `z` values
from `payload.poses[].keypoints[]`. Its **3D Pose** Viewer Configuration tab sets
panel visibility, size, transparency, camera angle, and reference-cube visibility
globally or per channel. The renderer draws each correlated frame directly,
without smoothing or automatic motion. Pose Estimation settings separately
control the 2D overlay, joint markers, and landmark names.
A second ordinary message of the same type for the same frame replaces the first;
auxiliary messages replace only the view with the same `data.id`. Retained
messages draw in arrival order. Metadata without a correlated RTP timestamp uses
the single-message arrival fallback, since types cannot safely be grouped without
a shared frame identity.

A failing drawing strategy does not stop other types or subsequent frames. Check
the browser console for a warning, emitted once per channel and metadata type.
Shared ROI polygons draw once per frame; each type still applies its ROI filter.

Every timestamped message leaves through exactly one of matched, expired, or
evicted, or is still counted in `pending_metadata`. The video fields describe
the lifetime of reusable timestamp mappings, not match or loss outcomes.

Read them in this order:

- `rtp.packets_received` flat: video is not reaching Insight, so correlation
  cannot happen.
- `rtp.packets_received` climbing while `forwarding.packets_forwarded` stays
  flat: frames are not entering correlation. Check
  `forwarding.webrtc_track_attached`, `forwarding.packets_dropped_no_track`, and
  `forwarding.write_errors` first.
- `messages_received` climbing while every correlation outcome stays flat: the
  messages have no usable `timestamp` and bypass correlation. Check
  `invalid_json` and the producer schema.
- `matched_*` both zero while `pending_metadata`, `expired_metadata`, or
  `evicted_metadata` climbs, with `forwarding.packets_forwarded` also climbing:
  timestamps are not matching. Compare the metadata timestamp against the video
  RTP timestamp.
- `matched_*` climbing, then stopping while `forwarding.packets_forwarded` keeps
  climbing: progressive drift. Overlays that "worked and then stopped" are this.
- `evicted_metadata` climbing: unmatched metadata reached the capacity bound or
  was cleared by a source restart.
- `pending_metadata` high with matches still occurring: ordinary arrival skew.
- `matched_video_first` climbing with `video_first_lag_recent_median_ms` above
  the viewer's video sync buffer (300 ms by default): correlation works, but the
  browser has already shown each frame when its metadata arrives. Overlays are
  missing or flicker. Confirm with `metadata_late` in `/api/egress/stats`, then
  raise the video sync buffer for the channel or make the producer send sooner.
- `matched_*` climbing but `messages_forwarded` flat: correlation works. Inspect
  the DataChannel, the viewer, and the browser cache instead.

Two properties to respect when reading:

- Only `pending_video` and `pending_metadata` are instantaneous depths;
  the `video_first_lag_*` fields describe the most recent matches; everything
  else is cumulative. Sample twice over a known interval and compare
  the deltas, or a long-running channel looks broken from its history alone.
- Retention only binds while arrivals fit in the correlator's capacity. At the
  ~100 messages per second measured on a DevKit, capacity holds ~2.5 s, so a
  sustained metadata mismatch can report `evicted_metadata` before
  `expired_metadata`. Both mean timestamped metadata failed to match.

## Egress Stats

`/api/egress/stats` proxies vf's WebRTC delivery stats. Use it after `/api/ingest/stats` confirms RTP is arriving, especially when the viewer has bitrate but no visible video.

| Query | Behavior |
| --- | --- |
| none | Return active channels and peers only. |
| `all=1` | Include inactive channels/peers, useful after reconnects or closed browser sessions. |
| `verbose=1` | Include peer diagnostics such as recent RTCP read errors. |
| `all=1&verbose=1` | Return the full egress diagnostic view. |

`all=1` returns closed and failed peers alongside live ones, so a channel can list far more peers than it has viewers. `peer_count` counts only active peers while the `peers` array holds every returned record, and any total computed across that array includes dead sessions. Filter on each peer's `active` field before aggregating, or omit `all=1` when you want the live view.

A peer is `active` when its connection is up. That is not a statement about how current its numbers are: a viewer whose tab is backgrounded stops reporting while staying connected, so its `browser` block can be minutes old and still appear under an active peer. Compare the peer's `last_browser_report_at` against the response's top-level `time` — both are server timestamps — before trusting `frames_decoded` or `frames_per_second`.

Each channel includes a `metadata` summary with counts of metadata messages dropped due to having no open DataChannel. Each peer includes connection states, RTCP feedback, the latest browser report when the viewer is connected, and a `metadata` object that reflects vf's server-side metadata DataChannel sends (message/byte counters plus rate estimates and send errors). RTCP feedback can show receiver reports, PLI/FIR keyframe requests, NACKs, REMB bitrate estimates, loss, and jitter. A JPEG channel has no RTP track and so no RTCP; each of its peers instead has a `jpeg` object for the frame DataChannel: `state`, `frames_sent`, `bytes_sent`, `frames_dropped_backpressure` (frames skipped while more than 512 KiB was still buffered for that browser), `send_errors`, and `last_sent_at`. For a JPEG tile the browser report's `inbound_rtp` carries the tile's own counters (`frames_received`, `frames_decoded`, `frames_dropped`, `frames_per_second`, `bitrate_bps`, `frame_width`, `frame_height`), and `video` describes the canvas the frames are drawn on. Browser reports come from `RTCPeerConnection.getStats()` plus the video element state, including `frames_decoded`, `frames_dropped`, `frames_per_second`, `ready_state`, `current_time`, and `active`.

Browser reports also include `inbound_rtp.average_jitter_buffer_delay_ms`, `inbound_rtp.decoder_implementation`, `inbound_rtp.power_efficient_decoder`, and a `synchronization` object with the configured video buffer and metadata retention, jitter-buffer support, timestamp matches, arrival fallbacks, misses, expiry, eviction, and pending queue counts.

`synchronization.timestamped_metadata_pending` counts queued messages, including
each metadata type for a shared frame. Both pending counts and the expiry/eviction
counters use messages, and so does `metadata_late`; `timestamp_matches` counts
matched video-frame callbacks.

The `synchronization` object also reports late metadata:

| Field | Meaning |
| --- | --- |
| `metadata_late` | Cumulative count of messages that arrived after their frame had been presented. The browser discards them. |
| `metadata_lateness_recent_median_ms` | Median time by which those messages missed their frame, over the last 5 s of presented frames. Omitted without samples. |
| `metadata_lateness_recent_max_ms` | Largest such time in the same window. Omitted without samples. |

`metadata_late` climbing means the video sync buffer is smaller than the producer's metadata lag. It is not a capacity or loss problem: `metadata_evicted` stays flat. The buffer needed is roughly `video_sync_buffer_ms` plus the lateness. These counters only advance while the viewer tab is visible.

Examples:

```bash
curl -k https://127.0.0.1:9900/api/egress/stats
curl -k 'https://127.0.0.1:9900/api/egress/stats?all=1&verbose=1'
```

## Localizing A Video Problem

"The video is stalled" can fail at any hop between the application and the
browser's decoder. Walk these in order and stop at the first one that fails;
each step names the field that decides it. Take two samples a few seconds apart
and compare deltas, because the counters here are cumulative (the per-sender
frame counters restart only when the sender changes).

| Step | Question | Field | Failing means |
| --- | --- | --- | --- |
| 1 | Is RTP reaching vf? | `rtp.packets_received` rising, channel `active` | Nothing arrived. Check app receiver host/port against `neat --json`, not vf. |
| 2 | Is vf forwarding it? | `forwarding.packets_forwarded` rising with `rtp.packets_received`; for H.264/H.265, also `forwarding.keyframes_forwarded` rising over a span longer than the keyframe interval (3 s by default) | vf is dropping. Check `diagnostics.estimated_sequence_gaps` and `diagnostics.malformed_packets`. If only keyframes are missing, see "Keyframes that never arrive". |
| 3 | Is a viewer attached? | `forwarding.webrtc_track_attached` | No browser is bound to the channel. `forwarding.packets_dropped_no_track` counts what was discarded meanwhile. |
| 4 | Is the browser receiving? | peer `browser.inbound_rtp.packets_received` rising | Transport problem between vf and the browser. Check the peer's ICE and connection states. |
| 5 | Is the browser decoding? | `browser.inbound_rtp.frames_decoded` rising | Frames arrive but do not decode. Continue to step 6. |
| 6 | Which decoder did it get? | `browser.inbound_rtp.decoder_implementation` | A name starting with `Null` means the browser has no decoder for the negotiated codec. Reconnecting cannot fix it. |

Step 5 is where codec problems surface. If `frames_received` rises while
`frames_decoded` stays flat and `frames_dropped` rises to match, the stream
reached the browser intact and the decoder rejected it — vf and the application
are both healthy and the fault is browser-side.

For JPEG, read step 2 as `forwarding.frames_forwarded`, step 3 as an open `jpeg` DataChannel (`webrtc_track_attached`), and step 4 as the peer's `jpeg.frames_sent`; steps 5 and 6 use the tile counters above, and there is no decoder name.

Two field notes that matter when reading this:

- `media.idr_count` stays `0` for H.265. Use `media.keyframe_count` for H.265
  random-access points; `idr_count` applies to H.264 only.
- `forwarding.webrtc_track_attached` means a viewer is bound to the channel,
  not that a track object exists. With no viewer open it is `false` and
  `packets_dropped_no_track` climbs, which is expected rather than a fault.

When `/offer` fails, the HTTP response carries a stable short message; the
underlying cause is written to the vf service log with its channel index. Read
the log rather than inferring from the response text, which is identical across
several different causes.

## Synthetic Metadata Testing

For viewer and vf metadata-path testing, use the bundled metadata sender instead of building ad hoc UDP emitters.

Examples:

```bash
neat-insight-metadata-test --count 1 --types object-detection
neat-insight-metadata-test --count 4 --types object-detection,classification --fps 30
neat_insight/tools/multisrc-harness.sh start --count 16 --meta-types object-detection,segmentation
```

The metadata sender targets UDP `9100+channel` by default and emits JSON compatible with Insight's metadata overlays. It supports `object-detection`, `classification`, `pose-estimation`, `segmentation`, and `tracking`, and sends several identities per type so color assignment can be checked.

## Object Detection Metadata

`type: "object-detection"` carries `data.objects[]`, one entry per detection with `label`, `confidence`, and `bbox` as `[x, y, width, height]` in frame pixels.

A rotated detection adds `oriented_bbox` as `[cx, cy, width, height, angle]`: the box center and size in frame pixels, and its rotation in radians, where a positive angle turns the box clockwise on screen. The viewer then draws the rotated box instead of `bbox`. Keep `bbox` as the upright extent of the rotated box: it still places the label and drives ROI filtering, and viewers without `oriented_bbox` support draw it. A malformed `oriented_bbox`, anything other than five finite numbers, falls back to `bbox`.

```json
{"label": "ship", "confidence": 0.91, "bbox": [558, 300, 164, 121], "oriented_bbox": [640, 360, 160, 50, 0.5]}
```

## Segmentation Metadata

`type: "segmentation"` carries `data.segments[]`, one entry per instance with `label`, `confidence`, `bbox` in frame pixels, `mask_format`, `mask`, and optional `show_rectangle`.

The two mask formats use different coordinate frames:

| `mask_format` | `mask` | Coordinate frame |
| --- | --- | --- |
| `polygon` | `[[x, y], ...]`, at least three points | Frame-absolute. `bbox` optional, derived from the extent when absent. |
| `rle` | `{"size": [h, w], "counts": [...]}` | Bbox-local: `size` covers the `bbox` rectangle, not the image. `bbox` required. |

Segment bounding rectangles are hidden by default for both mask formats. Set
`show_rectangle: true` on a segment to draw its `bbox` outline; only boolean `true`
opts in. The `bbox` still places the label and RLE mask and drives ROI filtering.

RLE runs are column-major, the first run is background, and `counts` is a JSON array of integers — not the compressed byte string `pycocotools.mask.encode()` returns. Send the mask at mask-head resolution; the viewer stretches it onto `bbox` with interpolation.

Dropped segments warn once per channel and id in the browser console. Check there first when segments do not render.

## Media Sources

| Method | Path | Request | Response |
| --- | --- | --- | --- |
| `GET` | `/api/media-files` | None | Recursive folder tree under the media directory; hidden files and macOS archive metadata are omitted. File nodes carry `streamable` (accepted by the media-source streamer), folder nodes carry `streamable_count`; the UI hides files with `streamable: false`. |
| `POST` | `/api/upload/media` | Multipart form field `file` | Streaming `text/plain` progress while saving a file or extracting `zip`, `tar`, `gz`, or `tar.gz` archives. |
| `POST` | `/api/delete-media` | JSON `{"path": "relative/path"}` | `{"message": "Deleted successfully"}`; clears media-source assignments and cached FPS renditions for deleted files (directories included). |
| `POST` | `/api/media-info` | JSON `{"path": "relative/path"}` | File size plus image dimensions for JPG/PNG or video track metadata from ffprobe, including detected codec when available. |
| `GET` | `/api/media-preview/mjpeg?path=<path>` | Query string | Multipart MJPEG preview for MJPEG media files that browsers cannot preview directly. |
| `GET` | `/media/<path:filename>` | Relative media path | Raw media file content for preview or download. |

Examples:

```bash
curl -k https://127.0.0.1:9900/api/media-files
curl -k -F "file=@sample.mp4" https://127.0.0.1:9900/api/upload/media
curl -k -H "Content-Type: application/json" \
  -d '{"path":"sample.mp4"}' \
  https://127.0.0.1:9900/api/media-info
```

## Standard Test Videos

SiMa provides curated test videos that are useful for repeatable Insight and Neat application validation:

```text
https://artifacts.sima-neat.com/assets/videos/720p16/video01.mp4
...
https://artifacts.sima-neat.com/assets/videos/720p16/video16.mp4

https://artifacts.sima-neat.com/assets/videos/480p30/video01.mp4
...
https://artifacts.sima-neat.com/assets/videos/480p30/video16.mp4
```

When the user asks to prepare Insight media and `/api/media-files` returns no usable video files, download one or more standard videos to a temporary location and import them through the media upload API. Do not assume a host filesystem path is visible to Insight; use `/api/upload/media`.

Example:

```bash
tmpdir="$(mktemp -d)"
curl -fL "https://artifacts.sima-neat.com/assets/videos/480p30/video01.mp4" \
  -o "${tmpdir}/video01.mp4"
curl -k -F "file=@${tmpdir}/video01.mp4" \
  https://127.0.0.1:9900/api/upload/media
curl -k https://127.0.0.1:9900/api/media-files
```

For multi-stream testing, import multiple files, then use `/api/mediasrc/auto-assign-all` and `/api/mediasrc/start-bulk`.

## Media Sources

Media sources are indexed source slots. Each source object includes an `index`, an assigned relative `file`, playback `state` (`playing`, `stopped`, `external` or `pulled`), selected `transport`, detected `codec`, `allowed_transports`, and generated stream `urls`. Each source also carries `readers` (current mediamtx readers) and, while external, an `external` object with protocol, address, since, codec_supported, width, height, fps and bitrate_bps; while pulled, a `pull` object with status (`connecting`, `live`, `unreachable`, `auth_failed`), scheme, host, path, error, since, codec_supported, width, height, fps and bitrate_bps.

Codec and transport are derived from the assigned media:

- H.264 media uses RTSP/H.264.
- HEVC/H.265 media uses RTSP/H.265.
- MJPEG media can use RTSP/MJPEG or HTTP multipart MJPEG.

| Method | Path | Request | Behavior |
| --- | --- | --- | --- |
| `GET` | `/api/mediasrc/videos` | None | Return sorted relative media paths accepted by the media-source streamer. |
| `GET` | `/api/mediasrc` | None | Return persisted source assignments, playback states, transport/codec data, allowed transports, and generated stream URLs. `native_fps` is null until the assigned file has been probed; the listing never waits for a probe but starts one in the background, so a later call shows it. |
| `POST` | `/api/mediasrc/assign` | JSON `{"index": 1, "file": "video.mp4", "transport": "rtsp", "fps": 15}` | Assign or clear one source; if it was playing, restart with the new file. Transport is honored only when compatible with the detected codec. `fps` (any whole number from 1, or null for the source rate; a rate no codec level covers for the file's resolution fails at start or prepare) selects the output frame rate; changing `file` without `fps` resets it. Returns 409 for an external slot. |
| `POST` | `/api/mediasrc/auto-assign-all` | None | Stop active sources, assign unique available videos to source slots in index order, and persist stopped assignments. Slots whose file changes lose their `fps` override. |
| `POST` | `/api/mediasrc/start` | JSON `{"index": 1}` | Start one assigned source and mark it `playing`. Returns 409 for an external slot, or if the slot was stopped, reassigned, reset or unassigned while its FPS rendition was being prepared (start it again). |
| `POST` | `/api/mediasrc/prepare` | JSON `{"index": 1}` | Create or reuse the FPS rendition `start` will stream when the slot's `fps` differs from the media's native rate; streams `text/plain` progress ending in `Rendition ready:`, `Reusing rendition:`, `Source frame rate matches`, or `Error:`. Renditions encode one at a time; a waiting prepare repeats `Waiting for another rendition to finish encoding…`. An encode needs the rendition's expected size plus 1 GB free, otherwise it ends in `Error:`. `start` does the same silently when `prepare` is skipped. |
| `GET` | `/api/mediasrc/renditions` | None | Return `{"count": int, "bytes": int}` for all currently stored FPS renditions. |
| `POST` | `/api/mediasrc/renditions/clear` | None | Delete every cached FPS rendition except one a playing source is currently streaming; returns `{"removed": int, "freed_bytes": int, "kept": [rel paths]}`. |
| `POST` | `/api/mediasrc/start-bulk` | JSON `{"count": 4}` | Start the first `count` assigned sources in index order and report `started`, `already_running`, and `errors`. |
| `POST` | `/api/mediasrc/stop` | JSON `{"index": 1}` | Stop one source and persist `stopped`. Returns 409 for an external slot that carries no Insight stream. On a pulled slot it stops the pull: 502 when MediaMTX could not confirm it (the slot stays pulled; retry), 409 while the pull is still being set up (retry in a moment). |
| `POST` | `/api/mediasrc/stop-all` | None | Stop every source and return how many were previously playing. |
| `POST` | `/api/mediasrc/takeover` | JSON `{"index": 2}` | Disconnect the external publisher holding a slot (409 when the slot is not external, 502 when the mediamtx API is unreachable). |
| `POST` | `/api/mediasrc/pull` | JSON `{"index": 3, "url": "rtsp://192.168.1.10:554/stream1", "username": "admin", "password": "…"}` | Pull an existing RTSP/RTSPS stream into the slot (mediamtx forwards it unchanged). 400 with `reason: "auth_failed"` when the camera rejects the credentials, 409 when the slot is streaming, external or pulled, 502 when mediamtx refuses or cannot be reached while configuring the slot. `stop` releases it. |
| `POST` | `/api/mediasrc/reset` | None | Stop all sources and rewrite default empty assignments, including for an externally held slot; the external stream keeps running and its slot is listed in `skipped_external`. |
| `GET` | `/stream/http/src<int:index>.mjpg` | None | Active HTTP multipart MJPEG stream for an HTTP/MJPEG source. |
| `GET` | `/stream/http/src<int:index>.jpg` | None | One JPEG snapshot from an active HTTP/MJPEG source. |
| `GET` | `/stream/preview/src<int:index>.mjpg` | None | Multipart MJPEG preview of any live slot at the source frame rate. Max 4 concurrent (429). |

Common workflow:

```bash
curl -k https://127.0.0.1:9900/api/mediasrc/videos
curl -k -H "Content-Type: application/json" \
  -d '{"index":1,"file":"sample.mp4"}' \
  https://127.0.0.1:9900/api/mediasrc/assign
curl -k -H "Content-Type: application/json" \
  -d '{"index":1}' \
  https://127.0.0.1:9900/api/mediasrc/start
curl -k https://127.0.0.1:9900/api/mediasrc
```

```bash
curl -k -H "Content-Type: application/json" \
  -d '{"index":3,"url":"rtsp://192.168.1.10:554/stream1","username":"admin","password":"secret"}' \
  https://127.0.0.1:9900/api/mediasrc/pull
```

If the consumer runs outside the SDK container, build RTSP URLs from the SDK port map rather than using the container-local default. For source `src1`, use:

```text
rtsp://<sdk-host-ip>:<rtsp.tcp hostPortStart>/src1
```

Use `/api/mediasrc` to confirm source assignment and playback state after starting streams.

## Environment And Viewer

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/envinfo` | Return `is_sima_board` and `is_remote_devkit_configured` frontend flags. |
| `GET` | `/api/buildinfo` | Return parsed local/remote SiMa build metadata, or host platform details when no devkit is configured. |
| `GET` | `/api/server-ip` | Return `CONTAINER_HOST_IP` when set, otherwise infer a browser-reachable local IP or fall back to `127.0.0.1`. |
| `GET` | `/api/viewer-url?mode=light&src=0,1` | Return the HTTPS vf viewer URL using the mapped `videoUI` port when the SDK port map is available. |
| `POST` | `/offer?channel=<N>` | Negotiate a vf viewer connection; returns 503 until supported RTP identifies the channel codec, or 415 when the browser cannot decode an H.264 or H.265 channel. A JPEG channel returns 415 only for a video-only offer (such as the ROI editor preview), which has no DataChannel to deliver its frames. |
| `GET` | `/` | Serve built frontend `index.html`, or 503 when the frontend is not built. |
| `GET` | `/<path:path>` | Serve built frontend assets or fall back to `index.html` for SPA routing. |

Use `/api/server-ip` and `/api/viewer-url` when debugging container, bridge networking, or browser viewer access. The viewer URL uses the backend request host and the mapped `videoUI` port when available, falling back to `8081`.

Hosted environments can opt into a separate browser-facing network configuration by writing `/home/docker/.insight-config/browser-ice-address` and/or `/home/docker/.insight-config/launch-url` before restarting Insight. The ICE file supplies one IPv4 address to both vf and MediaMTX; the launch URL supplies the trusted origin for viewer, WHIP, and HTTP MJPEG links. Missing files retain the existing `CONTAINER_HOST_IP` and request-host/port-map behavior. A present invalid browser ICE address prevents readiness. An invalid launch URL logs a warning and preserves the request-host/port-map fallback.

## GenAI Studio

Insight relays calls to the GenAI Studio backend on a board (started there with `run.sh`, HTTPS port `5000`). The board's self-signed certificate is accepted by Insight, so clients only call Insight.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/genai/settings` | Return the board address in use (`url`) and the configured and default addresses. |
| `POST` | `/api/genai/settings` | Set or clear `url` (`https://host[:port]`); an empty string clears it. |
| `GET`, `POST` | `/api/genai/<path>` | Forward a Studio API call (`health`, `voices`, `v1/…`, `audio/…`, `models/…`, `benchmark/…`, `tts/…`, `piperplus/…`, `supertonic/…`, `voices/…`, `rag/…`, `board-camera/…`) and stream the answer back unchanged, including binary answers such as a `board-camera/snapshot` JPEG; `shutdown` and other paths return 404. |

The default address is `https://127.0.0.1:5000` on a board, otherwise `https://<DEVKIT_SYNC_DEVKIT_IP>:5000`. Relay errors carry a `reason`: `bad-request` (400), `not-relayed` (404), `unreachable` (502), `not-configured` or `invalid-address` (503), and `cfg-unreadable` or `cfg-unwritable` (500).

```bash
curl -k https://127.0.0.1:9900/api/genai/health
curl -k -N https://127.0.0.1:9900/api/genai/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"<loaded-model>","stream":true,"messages":[{"role":"user","content":"Hello"}]}'
curl -k https://127.0.0.1:9900/api/genai/board-camera/devices
curl -k -o frame.jpg 'https://127.0.0.1:9900/api/genai/board-camera/snapshot?device=/dev/video16'
```

## Board And Peripherals

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/board` | Selected board target, its `source` (`manual`, `on-board`, `sdk-env`), defaults, `generation`, and last status. Never connects. |
| `POST` | `/api/board/select` | JSON `{"host", "port", "user"}` saves a manual target; `{"reset": true}` restores the default. |
| `POST` | `/api/board/test` | Connect and read the board's host name, machine, and build version. |
| `POST` | `/api/board/trust-host-key` | JSON `{"fingerprint"}`; trust the key a reflashed board presented (`presented_fingerprint` from `host_key_changed`). |
| `GET` | `/api/peripherals` | Last camera and microphone scan for the selected board, or an empty snapshot with `scanned_at: null`. |
| `POST` | `/api/peripherals/refresh` | Ask SiMa Sentinel to rescan MIPI and USB cameras and ALSA microphones, use the catalog of the scan Sentinel runs for that refresh, and mark each camera mode Available or Unsupported. |
| `GET` | `/api/peripherals/preview` | The running preview session, or `null`. |
| `POST` | `/api/peripherals/cameras/preview` | JSON `{"id"}` plus an optional `{"format", "width", "height", "fps"}` (MIPI: an Available mode; USB: any listed MJPG or raw mode); start the board pipeline, wait up to 10 s (two frame periods for a mode slower than 0.2 fps, at most 60 s) for its first frame, and return the session with its `stream_url`. Refuses a busy camera (`409 camera_in_use`, also when libcamera or v4l2src reports it busy) and never stops the process holding it; `502 tool_missing` when the board has no `gst-launch-1.0` or lacks a GStreamer element the pipeline needs (named in `tool`); `502 command_failed` with the pipeline's stderr in `detail`. |
| `GET` | `/api/peripherals/cameras/preview/<session_id>/stream` | The JPEG frames as `multipart/x-mixed-replace; boundary=frame`, one viewer per session (`409 preview_active` for a second). The preview stops when this response ends, when nobody opens it within 15 s of the start, or after 10 s (two frame periods for a mode slower than 0.2 fps, at most 60 s) without a frame. |
| `POST` | `/api/peripherals/cameras/preview/<session_id>/stop` | Close the stream and kill the pipeline by PID on the board, releasing the camera; returns `{"session": null}` for a session that already ended. |
| `POST` | `/api/peripherals/microphones/test` | JSON `{"id"}` (optional `"seconds"`, 1-30); re-read Sentinel's catalog, then record from that microphone on the board until stopped (at most 30 s, 48 kHz, 2 channels); 202 with the test. One test at a time. |
| `GET` | `/api/peripherals/microphones/test` | The selected board's latest test: live `level_dbfs` and `elapsed_ms` while recording, then `level` and `audio_url`, or `error`; `null` before any test or once a scan lists another device under that id. Never connects. |
| `POST` | `/api/peripherals/microphones/test/stop` | End the test named by `{"token": ...}` (from the start) now; another token stops nothing. The result arrives through `GET`. |
| `GET` | `/api/peripherals/microphones/test/<token>.wav` | The finished recording of the selected board as WAV; 404 once a newer test replaced it, another board was selected, or a scan lists another device under that id. |

Board errors carry `code` and `hint`. `auth_failed` includes the `ssh-copy-id` command to authorize the service account's key; `host_key_changed` (409) includes both fingerprints. Camera discovery never captures frames, changes sensor controls, or publishes streams. Each mode's `support.tier` and `reason` are SiMa Sentinel's own verdict (its per-mode `available` and `reason`, sentinel#43). On Platform 3.0 the modes are the sensor's sizes (`sensor_mode`), and Insight also marks IMX477 sizes wider than 4032 `unsupported`, because libcamera streams them at 4032 wide. With a Sentinel that gives no verdict, Insight applies the same rule: a mode is `available` when Sentinel's `board` block lists the camera's sensor (its `configured_cameras` entry for the camera id) among the sensors the board's camera overlays support, the mode is an ISP output size (`isp_output`), and its format is NV12; otherwise it is `unsupported` with a `reason`. NV12 is a fixed fact about Neat's `CameraInput`, not queried from the board. USB camera modes follow Sentinel's verdict (`available`: MJPEG on the `uvcvideo` driver, which Neat's USB camera input reads; a mode without a verdict is `unsupported` because Sentinel could not tell) only when Sentinel reports the camera's driver (`identity.driver`); an older Sentinel, including one that decides MIPI modes, leaves every USB mode `unsupported` with a reason to update it, and without Sentinel's `board` block every MIPI mode is `unsupported`. A camera or format is `available` when any of its modes is; `exportable` and `default_selection` follow the Available modes. Sentinel failures return `peripheral_missing`, `peripheral_refused`, `peripheral_denied` or `peripheral_unavailable` (503; also Sentinel's 429 when 8 refreshes already wait, with a retry hint), `peripheral_version` or `peripheral_response` (502), and `timeout` (504) when Sentinel's refresh scan does not finish within 10 s or the board does not answer. A request answered after the selected board changed returns 409 `stale_snapshot`; refresh first.

Besides a camera preview, a microphone test is the only Peripherals action that opens a device. It records only from the `plughw:` selector Sentinel's current catalog names for that id, never from a card number, and returns 409 `stale_snapshot` when that microphone's capture target or identity in Sentinel's catalog changed since the scan (a change elsewhere in the catalog, such as a previewing camera's rate, does not count), 409 `microphone_in_use` when a live check at test start finds the capture PCM open (naming the process where visible; Sentinel's own availability does not decide), and 409 `test_running` while another test records. Treat these, a missing `arecord` (`tool_missing`), and a silent result as visible outcomes; never stop another process or switch to a different device.

## Error Handling

Most JSON API errors return `{"error": "message"}` with an HTTP error status. Common statuses are:

- `400` for missing or invalid request fields.
- `403` for unsafe media paths.
- `404` for missing logs, media files, or media-source indexes.
- `500` for local processing or stream startup failures.
- `502` for unreachable or unreadable remote devkit build information, or an unreachable GenAI Studio board.
- GenAI Studio relay errors carry a `reason`: `400 bad-request` for an invalid board address, `404 not-relayed`, `502 unreachable`, `503 not-configured` or `invalid-address`, and `500 cfg-unreadable` or `cfg-unwritable` when Insight's `cfg.json` cannot be read (nothing is changed or relayed) or saved.
- `415` from vf `/offer` when the browser's offer does not advertise the channel's codec, meaning it has no decoder for that stream. This is permanent for that browser; viewers must not retry it. JPEG channels are delivered over a DataChannel and return 415 only for a video-only offer, such as the ROI editor preview.
- `503` from vf `/offer` until RTP payload type 96 (H.264), 98 (H.265), or 26 (JPEG) identifies the channel codec; viewers should retry this response.
- `502` from `/api/mediasrc/pull` when mediamtx refuses or cannot be reached while configuring the slot.

When automating, check HTTP status before trusting the payload, and preserve error strings in user-facing diagnostics.
