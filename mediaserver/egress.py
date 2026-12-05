"""Apply an explicit RTSP egress budget per IPv4 destination on a Linux Docker host."""

import argparse
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import sys

HANDLE = "7b00:"
STATE = Path("/run/insight-mediaserver-egress")


def error_detail(error):
    if isinstance(error, subprocess.CalledProcessError) and error.stderr:
        return error.stderr.strip()
    return str(error)


def integer(value, minimum, maximum, name):
    if type(value) is not int or not minimum <= value <= maximum:
        raise ValueError(f"{name} must be an integer from {minimum} to {maximum}")
    return value


def load_profile(path):
    spec = json.loads(Path(path).read_text())
    if not isinstance(spec, dict):
        raise ValueError("The profile must be a JSON object")
    if spec.get("schema_version") != 1:
        raise ValueError("The profile requires schema_version 1")
    uplink = integer(spec.get("uplink_mbps"), 1, 100000, "uplink_mbps")
    port = integer(spec.get("port", 8554), 1, 65535, "port")
    entries = spec.get("destinations", [])
    if not isinstance(entries, list) or not 1 <= len(entries) <= 256 or len(entries) + 1 > uplink:
        raise ValueError("Provide 1 to 256 destinations and enough uplink for 1 Mb/s per class")
    destinations = []
    networks = []
    for index, entry in enumerate(entries):
        if not isinstance(entry, dict) or not isinstance(entry.get("cidr"), str):
            raise ValueError(f"destinations[{index}] requires a string cidr")
        network = ipaddress.IPv4Network(entry["cidr"], strict=False)
        if any(network.overlaps(other) for other in networks):
            raise ValueError("Destination CIDRs must not overlap")
        networks.append(network)
        destinations.append({
            "cidr": str(network),
            "rate_mbps": integer(entry.get("rate_mbps"), 1, uplink, "rate_mbps"),
            "burst_kib": integer(entry.get("burst_kib", 32), 2, 1024, "burst_kib"),
            "latency_ms": integer(entry.get("latency_ms", 100), 1, 1000, "latency_ms"),
        })
    return {"schema_version": 1, "uplink_mbps": uplink, "port": port,
            "destinations": sorted(destinations, key=lambda item: item["cidr"])}


class Network:
    def __init__(self, container):
        template = ('{"id":"{{.Id}}","pid":{{.State.Pid}},'
                    '"running":{{.State.Running}},"network":"{{.HostConfig.NetworkMode}}"}')
        data = subprocess.check_output(
            ["docker", "inspect", "--type", "container", "--format", template, container], text=True,
        )
        self.info = json.loads(data)
        if not self.info["running"] or self.info["network"] == "host":
            raise ValueError("Use a running container with its own network namespace")
        # Pin the namespace so PID reuse cannot redirect a later command.
        self.fd = os.open(f"/proc/{self.info['pid']}/ns/net", os.O_RDONLY)
        self.inode = os.fstat(self.fd).st_ino
        try:
            cgroup = Path(f"/proc/{self.info['pid']}/cgroup").read_text()
            if self.info["id"] not in cgroup:
                raise ValueError("Run on the container's actual Linux Docker host")
            if self.inode == os.stat("/proc/1/ns/net").st_ino:
                raise ValueError("Refusing to change the host network namespace")
            if self.inode != os.stat(f"/proc/{self.info['pid']}/ns/net").st_ino:
                raise ValueError("The container changed network namespace; retry")
        except BaseException:
            os.close(self.fd)
            raise
        self.marker = STATE / f"{self.info['id']}-{self.inode}.json"

    def run(self, *args):
        result = subprocess.run(
            ["nsenter", f"--net=/proc/self/fd/{self.fd}", *map(str, args)],
            pass_fds=(self.fd,), capture_output=True, text=True, check=True,
        )
        return result.stdout

    def tc(self, *args):
        return self.run("tc", *args)

    def write_marker(self, profile, state):
        temporary = self.marker.with_suffix(".tmp")
        temporary.write_text(json.dumps({"profile": profile, "namespace_inode": self.inode,
                                         "state": state}, indent=2))
        temporary.replace(self.marker)

    def roots(self):
        return [item for item in json.loads(self.tc("-s", "-j", "qdisc", "show", "dev", "eth0"))
                if item.get("root")]

    def owned(self, roots):
        return (len(roots) == 1 and roots[0]["kind"] == "htb"
                and roots[0]["handle"] == HANDLE and self.marker.exists())

    def clear(self):
        roots = self.roots()
        if len(roots) == 1 and roots[0]["kind"] == "noqueue":
            self.marker.unlink(missing_ok=True)
            return
        if not self.owned(roots):
            raise ValueError("Refusing to remove an egress policy this tool does not own")
        self.tc("qdisc", "del", "dev", "eth0", "root")
        self.marker.unlink()

    def apply(self, profile):
        links = json.loads(self.run("ip", "-j", "link", "show"))
        interfaces = [item["ifname"] for item in links if item["ifname"] != "lo"]
        if interfaces != ["eth0"]:
            raise ValueError("Only a single eth0 interface is supported; "
                             f"found {', '.join(interfaces) or 'none'}. "
                             "Multi-network containers require a separate egress policy")
        roots = self.roots()
        if self.owned(roots):
            marker = json.loads(self.marker.read_text())
            if marker["profile"] == profile and marker.get("state", "active") == "active":
                return
            self.clear()
            roots = self.roots()
        if len(roots) != 1 or roots[0]["kind"] != "noqueue":
            raise ValueError("Refusing to replace an existing egress policy")
        # Record ownership before mutation. A killed apply remains recoverable;
        # a pending marker must never make a partial tree look fully applied.
        self.write_marker(profile, "pending")
        try:
            self.tc("qdisc", "add", "dev", "eth0", "root", "handle", HANDLE,
                    "htb", "default", "fffe")
            rate = f"{profile['uplink_mbps']}mbit"
            self.tc("class", "add", "dev", "eth0", "parent", HANDLE,
                    "classid", "7b00:1", "htb", "rate", rate, "ceil", rate, "burst", "128kb", "cburst", "128kb", "quantum", "1514")
            self.tc("class", "add", "dev", "eth0", "parent", "7b00:1",
                    "classid", "7b00:fffe", "htb", "rate", "1mbit", "ceil", rate,
                    "burst", "128kb", "cburst", "128kb", "quantum", "1514")
            for index, destination in enumerate(profile["destinations"]):
                classid = f"7b00:{index + 16:x}"
                ceiling = f"{destination['rate_mbps']}mbit"
                self.tc("class", "add", "dev", "eth0", "parent", "7b00:1",
                        "classid", classid, "htb", "rate", "1mbit", "ceil", ceiling,
                        "burst", f"{destination['burst_kib']}kb",
                        "cburst", f"{destination['burst_kib']}kb", "quantum", "1514")
                self.tc("qdisc", "add", "dev", "eth0", "parent", classid,
                        "handle", f"{index + 0x8a00:x}:", "tbf", "rate", ceiling,
                        "burst", f"{destination['burst_kib']}kb",
                        "latency", f"{destination['latency_ms']}ms")
                self.tc("filter", "add", "dev", "eth0", "parent", HANDLE,
                        "protocol", "ip", "prio", index + 1, "u32",
                        "match", "ip", "protocol", "6", "0xff",
                        "match", "ip", "dst", destination["cidr"],
                        "match", "ip", "sport", profile["port"], "0xffff", "flowid", classid)
            self.write_marker(profile, "active")
        except BaseException:
            try:
                self.clear()
            except Exception as cleanup_error:
                print(f"egress: rollback failed; ownership retained for retry: {error_detail(cleanup_error)}",
                      file=sys.stderr)
            raise

    def close(self):
        os.close(self.fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["apply", "clear", "status", "validate"])
    parser.add_argument("--container")
    parser.add_argument("--profile")
    args = parser.parse_args()
    profile = load_profile(args.profile) if args.profile else None
    if args.action in {"apply", "validate"} and profile is None:
        parser.error("--profile is required")
    if args.action == "validate":
        print(json.dumps(profile, indent=2))
        return
    if not args.container:
        parser.error("--container is required")
    if sys.platform != "linux" or os.geteuid() != 0:
        parser.error("Run on the Linux Docker host as root")
    STATE.mkdir(mode=0o700, parents=True, exist_ok=True)
    network = Network(args.container)
    try:
        with (STATE / f"{network.inode}.lock").open("w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            if args.action == "apply":
                network.apply(profile)
            elif args.action == "clear":
                network.clear()
            print(json.dumps(network.roots(), indent=2))
    finally:
        network.close()


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"egress: {error_detail(error)}", file=sys.stderr)
        sys.exit(1)
