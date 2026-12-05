"""Check delivery, rollback, and policy ownership on an expendable container."""

import argparse
import hashlib
import json
import os
import re
import shutil
import signal
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import uuid
from urllib.request import ProxyHandler, build_opener

urlopen = build_opener(ProxyHandler({})).open


def check_profile_errors(tool, directory):
    path = Path(directory) / "invalid.json"
    for spec, message in [([], "JSON object"),
                          ({"schema_version": 1, "uplink_mbps": 10, "destinations": [{}]}, "cidr"),
                          ({"schema_version": 1, "uplink_mbps": 10, "destinations": {}}, "destinations"),
                          ({"schema_version": 1, "uplink_mbps": 10, "uplnik_mbps": 10}, "uplnik_mbps"),
                          ({"schema_version": 1, "uplink_mbps": 10, "destinations": [
                              {"cidr": "192.0.2.1", "rate_mbps": 2, "brust_kib": 8}]}, "brust_kib")]:
        path.write_text(json.dumps(spec))
        result = subprocess.run([sys.executable, tool, "validate", "--profile", str(path)],
                                capture_output=True, text=True)
        assert result.returncode != 0 and message in result.stderr, result
        assert "Traceback" not in result.stderr, result.stderr


def check_interrupted_apply(tool, container, profile, directory, tc):
    wrapper = Path(directory) / "tc"
    gate = Path(directory) / "root-created"
    actual_tc = shutil.which("tc")
    wrapper.write_text(f"#!{sys.executable}\n" + """
import os, subprocess, sys, time
from pathlib import Path
args = sys.argv[1:]
is_add = args[:2] == ['qdisc', 'add']
if is_add and os.environ.get('EGRESS_TEST_FAIL'):
    print('injected tc diagnostic', file=sys.stderr)
    sys.exit(7)
""" + f"subprocess.run([{actual_tc!r}, *args], check=True)\n" + """
if is_add:
    Path(os.environ['EGRESS_TEST_GATE']).touch()
    time.sleep(60)
""")
    wrapper.chmod(0o755)
    env = {**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
           "EGRESS_TEST_GATE": str(gate)}
    command = [sys.executable, tool, "apply", "--container", container, "--profile", str(profile)]
    failed = subprocess.run(command, env={**env, "EGRESS_TEST_FAIL": "1"},
                            capture_output=True, text=True)
    assert failed.returncode != 0 and "injected tc diagnostic" in failed.stderr, failed
    assert "Traceback" not in failed.stderr, failed.stderr
    for recovery in ("clear", "apply"):
        gate.unlink(missing_ok=True)
        process = subprocess.Popen(command, env=env, start_new_session=True,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        try:
            deadline = time.monotonic() + 10
            while not gate.exists() and process.poll() is None and time.monotonic() < deadline:
                time.sleep(0.05)
            assert gate.exists(), process.communicate(timeout=1)
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=5)
            process.stderr.close()
        recover = [sys.executable, tool, recovery, "--container", container]
        if recovery == "apply":
            recover += ["--profile", str(profile)]
        subprocess.run(recover, check=True)
        roots = json.loads(subprocess.check_output([*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True))
        assert roots[0]["kind"] == ("htb" if recovery == "apply" else "noqueue"), roots
        if recovery == "apply":
            classes = subprocess.check_output([*tc, "class", "show", "dev", "eth0"], text=True)
            assert "class htb 7b00:10 " in classes, classes
        subprocess.run([sys.executable, tool, "clear", "--container", container], check=True)
    print("Interrupted apply recovered through both clear and apply")


def check_failed_change(tool, container, profile, directory, tc, url, expected):
    base = [sys.executable, tool, "apply", "--container", container, "--profile"]
    replacement = json.loads(profile.read_text())
    replacement["destinations"][0]["rate_mbps"] = 4
    path = Path(directory) / "replacement.json"
    path.write_text(json.dumps(replacement))
    subprocess.run([*base, str(profile)], check=True)
    gate = Path(directory) / "root-created"
    gate.unlink(missing_ok=True)
    env = {**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
           "EGRESS_TEST_GATE": str(gate)}
    # The preceding test's tc wrapper pauses after root creation.
    process = subprocess.Popen([*base, str(path)], env=env, start_new_session=True,
                               stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    try:
        deadline = time.monotonic() + 10
        while not gate.exists() and process.poll() is None and time.monotonic() < deadline:
            time.sleep(0.05)
        assert gate.exists(), "Replacement did not create its root queue"
    finally:
        if process.poll() is None:
            os.killpg(process.pid, signal.SIGKILL)
        process.wait(timeout=5)
        process.stderr.close()
    actual_tc = shutil.which("tc")
    wrapper = Path(directory) / "tc"
    wrapper.write_text(f"#!{sys.executable}\nimport subprocess,sys\n"
                       "if 'tbf' in sys.argv and '4mbit' in sys.argv:\n"
                       " print('injected replacement failure',file=sys.stderr);sys.exit(7)\n"
                       f"subprocess.run([{actual_tc!r}, *sys.argv[1:]],check=True)\n")
    wrapper.chmod(0o755)
    for _ in range(2):
        # First recovers an interrupted replacement; second fails a normal change.
        result = subprocess.run([*base, str(path)], env=env, capture_output=True, text=True)
        assert result.returncode != 0 and "injected replacement failure" in result.stderr, result
        classes = subprocess.check_output([*tc, "class", "show", "dev", "eth0"], text=True)
        assert "class htb 7b00:10 " in classes, classes
    started = time.monotonic()
    with urlopen(url, timeout=15) as response:
        assert response.read() == expected
    elapsed = time.monotonic() - started
    assert elapsed >= 2.5, f"The original 2 Mb/s budget was not restored: {elapsed}"
    subprocess.run([*base, str(profile)], check=True)
    subprocess.run([sys.executable, tool, "clear", "--container", container], check=True)
    print("Failed and killed profile replacements restored the original paced delivery")


def check_tunnels(tool, container, profile, tc):
    ip = [*tc[:-1], "ip"]
    created = []
    try:
        for name, mode in [("egress-ipip", "ipip"), ("egress-sit", "sit")]:
            result = subprocess.run([*ip, "tunnel", "add", name, "mode", mode,
                                     "local", "192.0.2.1", "remote", "192.0.2.2"],
                                    capture_output=True, text=True)
            if result.returncode:
                print(f"Kernel lacks {mode} tunnel support: {result.stderr.strip()}")
                continue
            created.append(name)
            subprocess.run([*ip, "link", "del", name], check=True)
            created.remove(name)
        if not json.loads(subprocess.check_output([*ip, "-j", "link", "show"], text=True)):
            raise AssertionError("No network interfaces found")
        subprocess.run([sys.executable, tool, "apply", "--container", container,
                        "--profile", str(profile)], check=True)
        subprocess.run([sys.executable, tool, "clear", "--container", container], check=True)
        links = json.loads(subprocess.check_output([*ip, "-j", "link", "show"], text=True))
        if any(link["ifname"] == "tunl0" for link in links):
            subprocess.run([*ip, "link", "set", "tunl0", "up"], check=True)
            try:
                result = subprocess.run([sys.executable, tool, "apply", "--container", container,
                                         "--profile", str(profile)], capture_output=True, text=True)
                assert result.returncode != 0 and "single eth0" in result.stderr, result
            finally:
                subprocess.run([*ip, "link", "set", "tunl0", "down"], check=True)
        names = [link["ifname"] for link in links if link["ifname"] not in {"lo", "eth0"}]
        print(f"Inert fallback tunnels accepted: {names}; activated fallback rejected when supported")
    finally:
        for name in created:
            subprocess.run([*ip, "link", "del", name], check=True)


def check_mtu(tool, container, profile, tc, gateway):
    ip = [*tc[:-1], "ip"]
    original = json.loads(subprocess.check_output([*ip, "-j", "link", "show", "eth0"], text=True))[0]["mtu"]
    try:
        subprocess.run([*ip, "link", "set", "eth0", "mtu", "9000"], check=True)
        result = subprocess.run([sys.executable, tool, "apply", "--container", container,
                                 "--profile", str(profile)], capture_output=True, text=True)
        assert result.returncode != 0 and "MTU 9000" in result.stderr, result
        roots = json.loads(subprocess.check_output([*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True))
        assert roots[0]["kind"] == "noqueue", roots
        # Reproduce the kernel behavior independently of the helper's classifier.
        subprocess.run([*tc, "qdisc", "add", "dev", "eth0", "root", "tbf", "rate", "100mbit",
                        "burst", "2kb", "latency", "100ms"], check=True)
        try:
            subprocess.run(["docker", "exec", container, "python3", "-c",
                            "import socket;s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM);"
                            f"s.sendto(b'x'*8000,({gateway!r},9))"], check=True)
            queues = json.loads(subprocess.check_output([*tc, "-s", "-j", "qdisc", "show", "dev", "eth0"], text=True))
            assert any(q.get("stats", q).get("drops", 0) > 0 for q in queues), queues
        finally:
            subprocess.run([*tc, "qdisc", "del", "dev", "eth0", "root"], check=True)
        print("Jumbo packet drop reproduced with 2 KiB TBF; unsafe profile rejected before mutation")
    finally:
        subprocess.run([*ip, "link", "set", "eth0", "mtu", str(original)], check=True)


def check_multiple_networks(tool, container, profile, tc):
    name = "egress-test-" + uuid.uuid4().hex[:12]
    subprocess.run(["docker", "network", "create", name], check=True, stdout=subprocess.DEVNULL)
    try:
        subprocess.run(["docker", "network", "connect", name, container], check=True)
        try:
            result = subprocess.run([sys.executable, tool, "apply", "--container", container,
                                     "--profile", str(profile)], capture_output=True, text=True)
            assert result.returncode != 0 and "single eth0" in result.stderr, result
            roots = json.loads(subprocess.check_output([*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True))
            assert roots[0]["kind"] == "noqueue", roots
        finally:
            subprocess.run(["docker", "network", "disconnect", name, container], check=True)
        subprocess.run([sys.executable, tool, "apply", "--container", container,
                        "--profile", str(profile)], check=True)
        subprocess.run(["docker", "network", "connect", name, container], check=True)
        try:
            subprocess.run([sys.executable, tool, "clear", "--container", container], check=True)
            roots = json.loads(subprocess.check_output([*tc, "-j", "qdisc", "show", "dev", "eth0"], text=True))
            assert roots[0]["kind"] == "noqueue", roots
        finally:
            subprocess.run(["docker", "network", "disconnect", name, container], check=True)
    finally:
        subprocess.run(["docker", "network", "rm", name], check=True, stdout=subprocess.DEVNULL)
    print("Multi-network apply rejected; an existing owned policy can still be cleared")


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
        check_profile_errors(tool, directory)
        profile = Path(directory) / "profile.json"
        profile.write_text(json.dumps({
            "schema_version": 1, "uplink_mbps": 10000, "port": 18554,
            "destinations": [{"cidr": gateway + "/32", "rate_mbps": 2,
                              "burst_kib": 2, "latency_ms": 100}],
        }))
        check_interrupted_apply(tool, container, profile, directory, tc)
        check_failed_change(tool, container, profile, directory, tc, url, expected)
        check_tunnels(tool, container, profile, tc)
        check_mtu(tool, container, profile, tc, gateway)
        check_multiple_networks(tool, container, profile, tc)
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


def prepare_prune_check(container):
    tool = str(Path(__file__).with_name("egress.py"))
    data = json.loads(subprocess.check_output(["docker", "inspect", container], text=True))[0]
    inode = Path(f"/proc/{data['State']['Pid']}/ns/net").stat().st_ino
    state = Path("/run/insight-mediaserver-egress")
    marker = state / f"{data['Id']}-{inode}.json"
    with tempfile.TemporaryDirectory() as directory:
        profile = Path(directory) / "prune.json"
        profile.write_text(json.dumps({"schema_version": 1, "uplink_mbps": 10000,
                                      "destinations": [{"cidr": "192.0.2.1/32", "rate_mbps": 2}]}))
        subprocess.run([sys.executable, tool, "apply", "--container", container,
                        "--profile", str(profile)], check=True)
    subprocess.run([sys.executable, tool, "prune"], check=True)
    assert marker.exists(), "Prune removed ownership for a live namespace"
    return tool, marker, state / f"{inode}.lock"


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
        prune_check = prepare_prune_check(container) if args.image else None
        if prune_check:
            tool, marker, lock = prune_check
            pid = subprocess.check_output(["docker", "inspect", "--format", "{{.State.Pid}}", container], text=True).strip()
            with tempfile.TemporaryDirectory() as directory:
                pin = Path(directory) / "namespace-pin"
                pin.touch()
                subprocess.run(["mount", "--bind", f"/proc/{pid}/ns/net", str(pin)], check=True)
                try:
                    subprocess.run(["docker", "rm", "-f", container], check=True)
                    subprocess.run([sys.executable, tool, "prune"], check=True)
                    assert marker.exists(), "Prune removed ownership for a pinned namespace mount"
                finally:
                    subprocess.run(["umount", str(pin)], check=True)
    finally:
        if args.image and subprocess.run(["docker", "inspect", container], capture_output=True).returncode == 0:
            subprocess.run(["docker", "rm", "-f", container], check=True)
    if prune_check:
        tool, marker, lock = prune_check
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            subprocess.run([sys.executable, tool, "prune"], check=True)
            if not marker.exists() and not lock.exists():
                break
            time.sleep(0.1)
        assert not marker.exists() and not lock.exists()
        print("Prune retained live and bind-mounted namespaces; removed dead-namespace markers and locks")


if __name__ == "__main__":
    main()
