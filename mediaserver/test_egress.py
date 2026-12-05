"""Check delivery, rollback, and policy ownership on an expendable container."""

import argparse
import hashlib
import json
import re
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from urllib.request import ProxyHandler, build_opener

urlopen = build_opener(ProxyHandler({})).open


def check_container(container):
    tool = str(Path(__file__).with_name("egress.py"))
    network = json.loads(subprocess.check_output([
        "docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", container,
    ], text=True))
    address = next(iter(network.values()))
    ip, gateway = address["IPAddress"], address["Gateway"]
    pid = subprocess.check_output([
        "docker", "inspect", "--format", "{{.State.Pid}}", container,
    ], text=True).strip()
    tc = ["nsenter", "-t", pid, "-n", "tc"]
    run = lambda *args, **kwargs: subprocess.run(args, check=True, **kwargs)
    body = b"pacing-test\n" * 65536
    server = (
        "from pathlib import Path;from http.server import HTTPServer,SimpleHTTPRequestHandler;"
        "from functools import partial;"
        f"Path('/tmp/egress-test.bin').write_bytes({body[:12]!r} * 65536);"
        "HTTPServer(('0.0.0.0',18554),partial(SimpleHTTPRequestHandler,directory='/tmp')).serve_forever()"
    )
    # Keep the transfer smaller than the container's temporary filesystem.
    expected = body[:12] * 65536
    run("docker", "exec", "-d", container, "python3", "-c", server)
    url = f"http://{ip}:18554/egress-test.bin"
    for _ in range(40):
        try:
            with urlopen(url, timeout=1) as response:
                assert hashlib.sha256(response.read()).digest() == hashlib.sha256(expected).digest()
            break
        except OSError:
            time.sleep(0.1)
    else:
        raise AssertionError("Temporary HTTP source did not start")
    with tempfile.TemporaryDirectory() as directory:
        profile = Path(directory) / "profile.json"
        profile.write_text(json.dumps({
            "schema_version": 1, "uplink_mbps": 10000, "port": 18554,
            "destinations": [{"cidr": gateway + "/32", "rate_mbps": 2,
                              "burst_kib": 2, "latency_ms": 100}],
        }))
        try:
            run(sys.executable, tool, "apply", "--container", container, "--profile", str(profile))
            started = time.monotonic()
            with urlopen(url, timeout=15) as response:
                actual = response.read()
            elapsed = time.monotonic() - started
            assert actual == expected, "Pacing changed the response bytes"
            assert elapsed >= 1.5, f"The transfer bypassed its rate budget: {elapsed:.3f}s"
            run(sys.executable, tool, "apply", "--container", container, "--profile", str(profile))
            # Older iproute2 releases emit invalid JSON for detailed HTB class stats.
            classes = subprocess.check_output(
                [*tc, "-s", "class", "show", "dev", "eth0"], text=True,
            )
            selected = re.search(r"(?m)^class htb 7b00:10 .*\n\s*Sent (\d+) bytes", classes)
            assert selected and int(selected[1]) >= len(expected), classes
            print(f"Destination pacing preserved {len(actual)} bytes over {elapsed:.2f}s")
        finally:
            run(sys.executable, tool, "clear", "--container", container)
        roots = json.loads(subprocess.check_output(
            [*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True,
        ))
        assert len(roots) == 1 and roots[0]["kind"] == "noqueue", roots
        run(*tc, "qdisc", "add", "dev", "eth0", "root", "fq")
        try:
            for action in ("apply", "clear"):
                command = [sys.executable, tool, action, "--container", container]
                if action == "apply":
                    command += ["--profile", str(profile)]
                result = subprocess.run(command, capture_output=True, text=True)
                assert result.returncode != 0, f"{action} accepted an unrelated policy"
                roots = json.loads(subprocess.check_output(
                    [*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True,
                ))
                assert roots[0]["kind"] == "fq", roots
        finally:
            run(*tc, "qdisc", "del", "dev", "eth0", "root")
    print("Egress delivery, rollback, and ownership checks passed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("container", nargs="?")
    parser.add_argument("--image")
    args = parser.parse_args()
    if bool(args.container) == bool(args.image):
        parser.error("Provide a container or --image")
    container = args.container
    if args.image:
        container = subprocess.check_output([
            "docker", "run", "-d", "--rm", "--read-only", "--tmpfs", "/tmp",
            "--entrypoint", "python3", args.image, "-c", "import time;time.sleep(180)",
        ], text=True).strip()
    try:
        check_container(container)
    finally:
        if args.image:
            subprocess.run(["docker", "rm", "-f", container], check=True)


if __name__ == "__main__":
    main()
