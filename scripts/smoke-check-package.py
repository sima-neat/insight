#!/usr/bin/env python3
"""Check an installed neat-insight package: its programs, their CPU, and the server's version.

Run it with the Python of the virtualenv Insight is installed in, as
scripts/smoke-test-installed.sh does:

    <venv>/bin/python scripts/smoke-check-package.py
"""

import os
import platform
import subprocess
import sys
from importlib.metadata import version
from pathlib import Path

import neat_insight

# e_machine of an ELF header (bytes 18-19, little-endian) per CPU.
ELF_MACHINE = {"x86_64": b"\x3e\x00", "aarch64": b"\xb7\x00", "arm64": b"\xb7\x00"}


def fail(message):
    print(f"FAIL: {message}", file=sys.stderr)
    sys.exit(1)


def check_elf(path, machine):
    header = path.read_bytes()[:20]
    if header[:4] != b"\x7fELF":
        fail(f"{path} is not an ELF file")
    if header[18:20] != machine:
        fail(f"{path} is built for another CPU than this {platform.machine()} machine")


def normalize(text):
    # Packaging writes an all-digit segment without its leading zeros (a short hash like 0123abc
    # stays as is), so compare segment by segment with those dropped.
    text = text.replace("+", ".+.")
    return ".".join(
        str(int(part)) if part.isdigit() else part for part in text.split(".")
    )


def main():
    root = Path(neat_insight.__file__).resolve().parent
    bin_dir = root / "bin"
    linux = sys.platform.startswith("linux")

    names = ["neat-insight", "mediamtx", "mediamtx.yml", "mediamtx.LICENSE"]
    if linux:
        names.append("ffmpeg_nodelay.so")
    for name in names:
        if not (bin_dir / name).is_file():
            fail(f"missing {bin_dir / name}")
    for name in ("neat-insight", "mediamtx"):
        if not os.access(bin_dir / name, os.X_OK):
            fail(f"{bin_dir / name} is not executable")
    print(f"package files ok ({root})")

    if linux:
        machine = ELF_MACHINE.get(platform.machine())
        if machine is None:
            fail(f"no ELF machine known for {platform.machine()}")
        for name in ("neat-insight", "mediamtx", "ffmpeg_nodelay.so"):
            check_elf(bin_dir / name, machine)
        print(f"binaries built for {platform.machine()} ok")

    # The server reports the version build.sh gave it; it must be the wheel's. Ask through the
    # virtualenv's neat-insight command, the launcher users run, which execs the server.
    launcher = Path(sys.executable).parent / "neat-insight"
    if not launcher.is_file():
        fail(f"missing the neat-insight command beside {sys.executable}")
    wheel = version("neat-insight")
    server = subprocess.run(
        [str(launcher), "--version"], check=True, capture_output=True, text=True
    ).stdout.strip()
    if normalize(server) != normalize(wheel):
        fail(f"the server reports {server}, the wheel is {wheel}")
    print(f"version ok ({wheel})")


if __name__ == "__main__":
    main()
