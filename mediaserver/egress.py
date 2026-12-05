"""Apply an explicit RTSP egress budget per IPv4 destination on a Linux Docker host."""

import argparse
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import re
import subprocess
import sys

HANDLE = "7b00:"
STATE = Path("/run/insight-mediaserver-egress")
FALLBACK_TUNNELS = {"tunl0": "ipip", "sit0": "sit", "ip6tnl0": "ip6tnl",
                    "gre0": "gre", "gretap0": "gretap", "ip6gre0": "ip6gre",
                    "ip6gretap0": "ip6gretap", "erspan0": "erspan",
                    "ip6erspan0": "ip6erspan", "ip_vti0": "vti", "ip6_vti0": "vti6"}


def error_detail(error):
    if isinstance(error, subprocess.CalledProcessError) and error.stderr:
        return error.stderr.strip()
    return str(error)


def integer(value, minimum, maximum, name):
    if type(value) is not int or not minimum <= value <= maximum:
        raise ValueError(f"{name} must be an integer from {minimum} to {maximum}")
    return value


def known_keys(value, allowed, name):
    unknown = set(value) - set(allowed)
    if unknown:
        raise ValueError(f"Unknown {name} keys: {', '.join(sorted(unknown))}")


def prune():
    # Inventory process/thread namespaces, pinned namespace FDs, and named mounts.
    # The global command lock prevents our own namespace handles racing this scan.
    live = set()
    paths = list(Path("/proc").glob("[0-9]*/task/[0-9]*/ns/net"))
    paths += list(Path("/run/docker/netns").glob("*")) + list(Path("/run/netns").glob("*"))
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        if " - nsfs " in line:
            mount = re.sub(r"\\([0-7]{3})", lambda match: chr(int(match[1], 8)), line.split()[4])
            paths.append(Path(mount))
    for path in paths:
        try:
            live.add(path.stat().st_ino)
        except (FileNotFoundError, ProcessLookupError):
            pass
    for directory in Path("/proc").glob("[0-9]*/fd"):
        try:
            for path in directory.iterdir():
                try:
                    link = os.readlink(path)
                except (FileNotFoundError, ProcessLookupError):
                    continue
                if link.startswith("net:[") and link.endswith("]"):
                    live.add(int(link[5:-1]))
        except (FileNotFoundError, ProcessLookupError):
            pass
    removed = []
    for path in STATE.iterdir():
        match = re.fullmatch(r"(?:[0-9a-f]{64}-([0-9]+)\.(?:json|tmp)|([0-9]+)\.lock)", path.name)
        if not match:
            continue
        if int(match[1] or match[2]) in live:
            continue
        with path.open() as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                continue
            path.unlink()
            removed.append(path.name)
    return removed


def load_profile(path):
    spec = json.loads(Path(path).read_text())
    if not isinstance(spec, dict):
        raise ValueError("The profile must be a JSON object")
    known_keys(spec, ("schema_version", "uplink_mbps", "port", "destinations"), "profile")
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
        known_keys(entry, ("cidr", "rate_mbps", "burst_kib", "latency_ms"), f"destinations[{index}]")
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

    def write_marker(self, profile, state, previous_profile=None):
        temporary = self.marker.with_suffix(".tmp")
        temporary.write_text(json.dumps({"profile": profile, "namespace_inode": self.inode,
                                         "state": state, "previous_profile": previous_profile}, indent=2))
        temporary.replace(self.marker)

    def roots(self):
        return [item for item in json.loads(self.tc("-s", "-j", "qdisc", "show", "dev", "eth0"))
                if item.get("root")]

    def owned(self, roots):
        return (len(roots) == 1 and roots[0]["kind"] == "htb"
                and roots[0]["handle"] == HANDLE and self.marker.exists())

    def remove_tree(self):
        roots = self.roots()
        if len(roots) == 1 and roots[0]["kind"] == "noqueue":
            return
        if not self.owned(roots):
            raise ValueError("Refusing to remove an egress policy this tool does not own")
        self.tc("qdisc", "del", "dev", "eth0", "root")

    def clear(self):
        self.remove_tree()
        self.marker.unlink(missing_ok=True)

    def validate_network(self, profile):
        links = json.loads(self.run("ip", "-d", "-j", "address", "show"))
        routes = []
        for family in ("-4", "-6"):
            routes += json.loads(self.run("ip", family, "-j", "route", "show", "table", "all"))
        routed = {r.get("dev") for r in routes}
        routed.update(h.get("dev") for r in routes for h in r.get("nexthops", []))
        interfaces = []
        for item in links:
            name = item["ifname"]
            if name == "lo":
                continue
            details = item.get("linkinfo", {})
            endpoints = details.get("info_data", {})
            if (name in FALLBACK_TUNNELS and details.get("info_kind") == FALLBACK_TUNNELS[name]
                    and "UP" not in item.get("flags", []) and not item.get("addr_info")
                    and name not in routed
                    and all(endpoints.get(key) in {None, "any", "0.0.0.0", "::"}
                            for key in ("local", "remote"))):
                continue
            interfaces.append(name)
        if interfaces != ["eth0"]:
            raise ValueError("Only a single eth0 data interface is supported; "
                             f"found {', '.join(interfaces) or 'none'}. "
                             "Multi-network containers require a separate egress policy")
        primary = next(item for item in links if item["ifname"] == "eth0")
        # TBF counts the Ethernet header as well as the MTU-sized IP packet.
        frame_bytes = primary["mtu"] + 14
        for destination in profile["destinations"]:
            if destination["burst_kib"] * 1024 < frame_bytes:
                minimum = (frame_bytes + 1023) // 1024
                raise ValueError(f"burst_kib for {destination['cidr']} must be at least {minimum} "
                                 f"for eth0 MTU {primary['mtu']} plus its Ethernet header")

    def apply(self, profile):
        self.validate_network(profile)
        roots = self.roots()
        previous = None
        marker = json.loads(self.marker.read_text()) if self.marker.exists() else {}
        if self.owned(roots):
            if marker["profile"] == profile and marker.get("state", "active") == "active":
                return
            previous = marker["profile"] if marker.get("state", "active") == "active" else marker.get("previous_profile")
        elif len(roots) == 1 and roots[0]["kind"] == "noqueue":
            previous = marker.get("previous_profile") if marker.get("state") == "pending" else None
        else:
            raise ValueError("Refusing to replace an existing egress policy")
        # Record ownership before mutation. A killed apply remains recoverable;
        # a pending marker must never make a partial tree look fully applied.
        self.write_marker(profile, "pending", previous)
        try:
            self.remove_tree()
            self.install_tree(profile)
            self.write_marker(profile, "active")
        except BaseException:
            try:
                self.remove_tree()
                if previous:
                    self.validate_network(previous)
                    self.install_tree(previous)
                    self.write_marker(previous, "active")
                else:
                    self.marker.unlink(missing_ok=True)
            except Exception as cleanup_error:
                print(f"egress: rollback failed; previous profile retained for retry: {error_detail(cleanup_error)}",
                      file=sys.stderr)
            raise

    def install_tree(self, profile):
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


    def close(self):
        os.close(self.fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["apply", "clear", "status", "validate", "prune"])
    parser.add_argument("--container")
    parser.add_argument("--profile")
    args = parser.parse_args()
    profile = load_profile(args.profile) if args.profile else None
    if args.action in {"apply", "validate"} and profile is None:
        parser.error("--profile is required")
    if args.action == "validate":
        print(json.dumps(profile, indent=2))
        return
    if not args.container and args.action != "prune":
        parser.error("--container is required")
    if sys.platform != "linux" or os.geteuid() != 0:
        parser.error("Run on the Linux Docker host as root")
    STATE.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (STATE / ".lock").open("w") as guard:
        fcntl.flock(guard, fcntl.LOCK_EX)
        if args.action == "prune":
            print(json.dumps({"removed": prune()}, indent=2))
            return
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
