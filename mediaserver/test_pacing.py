"""Check long-timestamp stream-copy pacing without waiting for weeks of uptime."""

import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import threading
import time


def main():
    publisher = os.environ.get("MEDIASERVER_PUBLISHER_FFMPEG", "ffmpeg")
    with tempfile.TemporaryDirectory() as directory:
        fixture = Path(directory) / "source.mp4"
        subprocess.run([
            "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
            "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=30",
            "-frames:v", "60", "-c:v", "libx264", "-bf", "0", str(fixture),
        ], check=True, timeout=30)
        # A large starting timestamp exercises the same float rounding as a
        # large elapsed clock in readrate_sleep. Stream copy preserves frames.
        command = [
            publisher, "-nostdin", "-hide_banner", "-loglevel", "error",
            "-copyts", "-itsoffset", "1987200", "-re", "-fflags", "+genpts+igndts",
            "-stream_loop", "-1", "-i", str(fixture), "-map", "0:v:0", "-an",
            "-c:v", "copy", "-frames:v", "360", "-flush_packets", "1",
            "-f", "framecrc", "pipe:1",
        ]
        arrivals = []
        rows = []
        started = time.monotonic()
        with subprocess.Popen(command, stdout=subprocess.PIPE) as process:
            deadline = threading.Timer(30, process.kill)
            deadline.start()
            try:
                for line in process.stdout:
                    if line.startswith(b"#") or not line.strip():
                        continue
                    rows.append(line.decode().strip())
                    arrivals.append(time.monotonic() - started)
                assert process.wait(timeout=5) == 0, "Publisher failed"
            finally:
                deadline.cancel()
                if process.poll() is None:
                    process.kill()
                    process.wait()
        assert len(rows) == 360, f"Expected 360 frames, received {len(rows)}"
        # Ignore the initial read-ahead burst. Allow occasional scheduler stalls;
        # the precision regression repeatedly bunches a large fraction of frames.
        times = [stamp for stamp in arrivals if stamp >= 2]
        gaps = [later - earlier for earlier, later in zip(times, times[1:])]
        assert len(gaps) >= 240, "Insufficient paced frames"
        compressed = sum(gap < 0.005 for gap in gaps) / len(gaps)
        result = {
            "frames": len(rows), "measured_intervals": len(gaps),
            "median_gap_ms": statistics.median(gaps) * 1000,
            "max_gap_ms": max(gaps) * 1000,
            "fraction_under_5ms": compressed,
        }
        print(json.dumps(result), flush=True)
        assert compressed < 0.1, f"Publisher repeatedly batches frames: {result}"


if __name__ == "__main__":
    main()
