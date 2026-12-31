"""Verify that catalog probing and the publisher accept a zlib-compressed MOV header."""

import json
import os
from pathlib import Path
import struct
import subprocess
import tempfile
import zlib


def atom(kind, payload):
    return struct.pack(">I4s", len(payload) + 8, kind) + payload


def main():
    publisher = os.environ.get("MEDIASERVER_PUBLISHER_FFMPEG", "ffmpeg")
    with tempfile.TemporaryDirectory() as directory:
        original = Path(directory) / "source.mov"
        compressed = Path(directory) / "compressed.mov"
        subprocess.run([
            "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
            "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=30",
            "-frames:v", "60", "-c:v", "libx264", "-bf", "0", str(original),
        ], check=True, timeout=30)
        data = original.read_bytes()
        offset = 0
        saw_media = False
        replaced = False
        while offset < len(data):
            size, kind = struct.unpack_from(">I4s", data, offset)
            assert 8 <= size <= len(data) - offset, "Unexpected fixture atom size"
            if kind == b"mdat":
                saw_media = True
            if kind == b"moov":
                # Compress only a trailing header so media chunk offsets stay valid.
                assert saw_media and offset + size == len(data)
                header = data[offset + 8:offset + size]
                cmov = atom(b"dcom", b"zlib") + atom(
                    b"cmvd", struct.pack(">I", len(header)) + zlib.compress(header),
                )
                compressed.write_bytes(data[:offset] + atom(b"moov", atom(b"cmov", cmov)))
                replaced = True
            offset += size
        assert replaced, "Fixture has no trailing MOV header"
        info = json.loads(subprocess.check_output([
            "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries",
            "stream=codec_name", "-of", "json", str(compressed),
        ], timeout=10))
        assert info["streams"][0]["codec_name"] == "h264", info
        outputs = []
        for path in (original, compressed):
            output = subprocess.check_output([
                publisher, "-nostdin", "-hide_banner", "-loglevel", "error",
                "-i", str(path), "-map", "0:v:0", "-an", "-c:v", "copy",
                "-f", "framecrc", "pipe:1",
            ], timeout=10)
            outputs.append([line for line in output.splitlines() if line and not line.startswith(b"#")])
        assert len(outputs[0]) == 60 and outputs[0] == outputs[1]
        print("Compressed MOV header: catalog probe succeeded and all 60 publisher frame records match")


if __name__ == "__main__":
    main()
