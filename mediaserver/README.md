# Insight mediaserver

`mediaserver` is a standalone container for looping prerecorded sources. It serves interleaved RTSP over TCP on port 8554 and multipart MJPEG over HTTP on port 8088. For the colo deployment, point `colo-rtsp` and `colo-http` at the published TCP endpoints.

## Run

```sh
docker run -d --name mediaserver --restart unless-stopped \
  --read-only --tmpfs /tmp \
  --mount "type=bind,source=/path/to/media,target=/media,readonly" \
  -p 8554:8554/tcp -p 8088:8088/tcp \
  ghcr.io/sima-neat/insight-mediaserver:latest
```

The mounted files must be readable by UID 10001. Put the listeners on a trusted network or bind the published ports to a dedicated interface. The container accepts anonymous viewers, restricts RTSP publishing to loopback, and exposes MediaMTX’s management API only on loopback. RTSP/UDP, WebRTC, SRT, HLS, and RTMP are disabled.

At startup the server scans the top level of `/media` for supported video files and assigns sorted, zero-based `srcN` IDs independently for each protocol. RTSP accepts H.264, HEVC, and RTP-compatible MJPEG. Automatic HTTP discovery selects MJPEG AVI files. Restart the container to rescan. Use pre-encoded renditions with regular keyframes for fast RTSP startup.

For a stable deployment, put a `mediaserver.json` in the volume. Map the legacy RTSP and HTTP IDs separately during a migration. Paths must be relative to the media volume and may reference subdirectories. An invalid manifest fails startup.

```json
{
  "schema_version": 1,
  "sources": [
    {"protocol": "rtsp", "id": "src0", "file": "video-avc.mp4"},
    {"protocol": "http", "id": "src0", "file": "video-mjpeg.avi"}
  ]
}
```

- RTSP playback at `rtsp://colo-rtsp:8554/src0`. Configure the player for TCP.
- MJPEG playback at `http://colo-http:8088/src0.mjpeg`. The HTTP index and `/streams.json` list sources.
- `/healthz` returns the latest local status and responds with HTTP 503 during startup or when a configured source is unavailable. `MEDIASERVER_HTTP_MAX_READERS` sets the concurrent HTTP viewer limit (default 64).

## Discover streams

Fetch the combined RTSP and HTTP catalog from `GET /media-sources.json` on
port 8088. On a Kerrigan-managed DevKit, read `http.discovery_url` from
`/etc/colo-services.json`.

```sh
curl -fsS "$(jq -r .http.discovery_url /etc/colo-services.json)" |
  jq -r '.links["h264-rtsp"][]'
```

The `links` object contains ready-to-use playback URLs. Each key is always
present. A group with no configured sources has an empty array.

```json
{
  "h264-rtsp": ["rtsp://media.example:8554/src0"],
  "h265-rtsp": ["rtsp://media.example:8554/src1"],
  "mjpeg-rtsp": ["rtsp://media.example:8554/src2"],
  "mjpeg-http": ["http://media.example:8088/src0.mjpeg"]
}
```

The same response includes `schema_version` and `sources`. Each source has its
own `url` alongside its ID, transport, codec, path, and container listener
port. Dimensions and the numeric frame rate are included when available.
Source IDs are unique within each transport. Use explicit manifest IDs for
fixtures that need to stay stable when the mounted inventory changes.

By default, HTTP links use the host and port in the discovery request, and RTSP
links use that hostname with TCP port 8554. Set `MEDIASERVER_RTSP_ORIGIN`
(for example, `rtsp://colo-rtsp.example:9554`) or `MEDIASERVER_HTTP_ORIGIN`
(for example, `https://colo-http.example`) when clients use different hosts,
published ports, or an HTTPS proxy. Set these on the mediaserver container
that serves discovery.

The catalog describes the media inventory loaded at startup. Check `/healthz`
for current readiness. The existing `/streams.json` endpoint continues to
list HTTP MJPEG sources.

For Kerrigan-managed DevKits, allow TCP 8554 and 8088 to the deployed colo address in the effective DevKit egress policy. Verify the destination DNS and playback from a managed DevKit.

## IoT reporting

### Provision the AWS IoT identity

Create a dedicated AWS IoT Thing named `colo-media` in the target account and
region. Create and activate an X.509 client certificate, attach it to the Thing,
and save the client certificate, private key, and Amazon Root CA 1 PEM file.
Attach an IoT policy to the certificate with the following permissions. Replace
`REGION` and `ACCOUNT_ID` with the values for the target account.
[AWS IoT setup guide](https://docs.aws.amazon.com/iot/latest/developerguide/create-iot-resources.html)

| Action | Resource |
| --- | --- |
| `iot:Connect` | `arn:aws:iot:REGION:ACCOUNT_ID:client/colo-media` |
| `iot:Publish` | `arn:aws:iot:REGION:ACCOUNT_ID:topic/insight/production/mediaservers/colo-media/status` |

Get the broker hostname using the same AWS account and region.
[AWS IoT endpoint documentation](https://docs.aws.amazon.com/iot/latest/developerguide/server-authentication.html)

```sh
aws iot describe-endpoint --region YOUR_REGION \
  --endpoint-type iot:Data-ATS --query endpointAddress --output text
```

### Configure the container

Save `profile.json` alongside the three PEM files and replace the example
endpoint with the hostname returned above. The certificate paths are relative to
the profile. The container uses `service_id` as its MQTT client ID and connects
over TCP port 8883 by default. If you change the service ID or environment,
update the policy to match.

```json
{
  "service_id": "colo-media",
  "environment": "production",
  "endpoint": "YOUR_DATA_ATS_HOSTNAME",
  "ca_certs": "AmazonRootCA1.pem",
  "certfile": "client.pem",
  "keyfile": "client.key"
}
```

Keep the private key restricted and give container UID 10001 read access to the
profile and credential files. Add these options to the `docker run` command
above, before the image name.

```sh
--mount "type=bind,source=/absolute/path/to/iot-profile,target=/run/mediaserver-iot,readonly" \
-e MEDIASERVER_IOT_PROFILE=/run/mediaserver-iot/profile.json
```

### Verify delivery

In the AWS IoT console's MQTT test client, subscribe to
`insight/production/mediaservers/colo-media/status`. Start the container and
look for a JSON snapshot within about 30 seconds of connecting.

The reporter connects over mutual TLS and sends a QoS 1 snapshot every 30 seconds. The snapshot includes readiness, configured and ready source counts, active playback readers, byte counters, version, and uptime. Each snapshot also lists the first 48 catalog entries with their stream IDs, transports, and codecs. The `catalog_truncated` flag indicates when the HTTP discovery catalog contains more entries. RTSP publishers are excluded from reader counts. The HTTP byte counter accumulates JPEG payload bytes. The RTSP total sums MediaMTX path counters, which can reset when paths restart. Playback continues if the broker is unavailable.

Saving snapshots to S3 requires a separate IoT Rule. For NeatOps, store the
latest snapshot per service with the broker receipt timestamp so the dashboard
can identify stale reports.

## Publisher pacing

The image uses a stream-copy FFmpeg publisher built from the pinned 8.0.1
source archive with `ffmpeg-readrate.patch`. The patch uses double precision for
real-time pacing: single-precision microsecond arithmetic loses frame-level
resolution as elapsed time or media timestamps grow. At roughly 23 days, its
spacing reaches 131 ms, allowing several 30 FPS frames to arrive together.
More CPU cores or link bandwidth does not restore that precision.

The publisher supports the container's H.264, HEVC, and MJPEG inputs in MP4/MOV,
Matroska, and AVI containers, including zlib-compressed MOV headers and
Matroska tracks. The distribution's full FFmpeg and ffprobe remain
available for media generation, probing, and playback. The image selects the
publisher through `MEDIASERVER_PUBLISHER_FFMPEG`.

The smoke test exercises large timestamps in a short stream-copy run and
checks that frames arrive at a steady rate. It also verifies normal RTSP and
HTTP playback. When evaluating scale, measure received frames, source pacing,
and receiver drops as well as aggregate CPU and network usage.

## Pace delivery to slower downstream links

When a fast server fans out the same frame to many readers, low average link
use can still hide packet bursts. Check TCP retransmissions and the receiver's
NIC FIFO counters as well as RTP sequence numbers. TCP can recover missing
segments while delaying complete video frames.

On a Linux Docker host, `egress.py` applies an explicit RTSP budget per IPv4
destination or CIDR. Each destination represents a shared downstream path as
seen by the server, including its address after source NAT. The default port
is 8554. An HTB tree shares the uplink across destinations, and a token bucket
limits each destination's rate and burst size. Other traffic uses the uplink
class.

Copy `egress-profile.example.json` to a deployment configuration and replace its
example addresses and rates. The example uses a 10 Gb/s uplink and an 800 Mb/s
budget for each of two 1 Gb/s paths. The 32 KiB burst and 100 ms queue limit are
explicit settings to measure against the workload. A destination's budget
must accommodate its readers and media bitrate. Queueing adds delivery latency.
Unknown profile and destination keys are rejected. Before changing any queue,
`apply` requires each burst to fit the interface MTU plus its Ethernet header;
for example, MTU 9000 requires at least 9 KiB. `validate` checks the JSON alone,
while `apply` also checks the running container's interfaces and MTU.

```sh
python3 mediaserver/egress.py validate --profile /path/to/egress.json
sudo python3 mediaserver/egress.py apply --container mediaserver --profile /path/to/egress.json
sudo python3 mediaserver/egress.py status --container mediaserver
sudo python3 mediaserver/egress.py clear --container mediaserver
sudo python3 mediaserver/egress.py prune
```

Run the apply step after creating the container and before connecting readers.
Reapply it after recreating the container, because the policy belongs to that
network namespace. The host needs Docker, Python 3, iproute2, and `nsenter`.
The helper records ownership under `/run/insight-mediaserver-egress` and refuses
to replace or remove an unrelated policy. Ownership is recorded atomically
before queue changes. If an apply is interrupted, run `clear` to remove its
partial tree or `apply` to rebuild it. Apply the same completed profile again
to keep the current policy. Applying a different profile recreates the owned queues
and journals the previous profile before removing its tree. A failed replacement
restores that profile. If restoration also fails, the error explains why and the
journal retains the previous profile for the next `apply`. Replacing a root queue
has a brief transition and discards its queued packets; apply before viewers connect.
Clear removes the owned policy and restores the container's default queue.

Apply supports one data interface named `eth0`. Unconfigured kernel fallback
tunnels such as `tunl0` and `sit0` are ignored only while down, unaddressed,
without configured endpoints, and unreferenced by routes. Active or configured
additional interfaces are rejected before changing queues, so a container on
multiple Docker networks requires a separate egress policy. `clear` still
removes an owned `eth0` policy if another interface was attached afterward.
Profile errors and failed commands report their reason on standard error.

`prune` removes this tool's markers, temporary files, and per-namespace lock files
only after their namespace has no process/thread, pinned namespace descriptor,
or namespace mount visible to the host. Live namespace state is retained. A global command
lock serializes pruning with apply/clear; the single global lock file remains.

The native Linux CI check verifies paced delivery without changing response bytes,
idempotent application, recovery after a killed apply, rollback, command error
reporting, multi-network rejection, and refusal to alter an unrelated policy.
It also checks failed profile replacement, default tunnels, jumbo-MTU rejection,
strict profile keys, and pruning after container removal.

## Build and publish

```sh
docker build -t insight-mediaserver:local mediaserver
bash mediaserver/smoke.sh insight-mediaserver:local
# On the Linux Docker host:
sudo python3 mediaserver/test_egress.py --image insight-mediaserver:local
```

The GitHub Actions workflow runs playback and viewer-count smoke tests on Linux amd64 and arm64. After both pass, publishing builds each architecture on its matching native runner, pushes image digests with provenance and SBOMs, and combines them into one manifest. The FFmpeg compile does not use QEMU. Pushes to `develop` publish `:develop`, pushes to `main` publish `:latest`, and tags such as `mediaserver-v1.2.3` publish `:1.2.3`. Published builds also get a commit SHA tag. The workflow uses the repository’s GitHub token for GHCR.
