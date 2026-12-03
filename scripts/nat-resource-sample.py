#!/usr/bin/env python3
"""Sample Linux Agent and proxy processes while an external client exercises the NAT mapping."""

import argparse
import datetime
import json
from pathlib import Path
import os
import sys
import time


def process_id(value):
    name, separator, pid = value.partition("=")
    if not separator or not name.isidentifier() or not pid.isdecimal() or int(pid) < 2:
        raise argparse.ArgumentTypeError("use NAME=PID with a PID greater than one")
    return name, int(pid)


def fields(path):
    return {key: value.strip() for key, _, value in (line.partition(":") for line in path.read_text().splitlines())}


def kibibytes(value):
    return int(value.split()[0]) * 1024 if value else None


def optional_number(path):
    try:
        value = path.read_text().strip()
        return None if value == "max" else int(value)
    except (FileNotFoundError, PermissionError):
        return None


def proc_identity(pid):
    line = (Path("/proc") / str(pid) / "stat").read_text()
    _, marker, data = line.rpartition(")")
    if not marker:
        raise ValueError(f"malformed stat for PID {pid}")
    stat = data.split()
    return int(stat[19]), int(stat[11]) + int(stat[12])


def proc_sample(pid, started):
    root = Path("/proc") / str(pid)
    current, cpu_ticks = proc_identity(pid)
    if current != started:
        raise ValueError(f"PID {pid} was replaced during the run")
    status = fields(root / "status")
    try:
        pss = kibibytes(fields(root / "smaps_rollup").get("Pss"))
    except (FileNotFoundError, PermissionError):
        pss = None
    fd_count = sockets = 0
    for descriptor in (root / "fd").iterdir():
        try:
            target = os.readlink(descriptor)
        except FileNotFoundError:
            continue
        fd_count += 1
        sockets += target.startswith("socket:[")
    if proc_identity(pid)[0] != started:
        raise ValueError(f"PID {pid} was replaced during sampling")
    return {
        "rss_bytes": kibibytes(status["VmRSS"]),
        "rss_high_water_bytes": kibibytes(status.get("VmHWM")),
        "pss_bytes": pss,
        "threads": int(status["Threads"]),
        "fds": fd_count,
        "socket_fds": sockets,
        "cpu_ticks": cpu_ticks,
    }


def sockets_in_use():
    counts = {"tcp_in_use": 0, "udp_in_use": 0, "tcp_time_wait": 0}
    for name in ("sockstat", "sockstat6"):
        try:
            data = (Path("/proc/net") / name).read_text()
        except FileNotFoundError:
            if name == "sockstat6":
                continue
            raise
        for line in data.splitlines():
            family, _, text = line.partition(":")
            numbers = dict(zip(text.split()[::2], text.split()[1::2]))
            if family in ("TCP", "TCP6"):
                counts["tcp_in_use"] += int(numbers["inuse"])
                counts["tcp_time_wait"] += int(numbers.get("tw", 0))
            if family in ("UDP", "UDP6"):
                counts["udp_in_use"] += int(numbers["inuse"])
    counts["conntrack_entries"] = optional_number(Path("/proc/sys/net/netfilter/nf_conntrack_count"))
    return counts


def add_peaks(peaks, observations):
    for key, value in observations.items():
        if value is not None and (key not in peaks or value > peaks[key]):
            peaks[key] = value


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--process", action="append", required=True, type=process_id, metavar="NAME=PID")
    parser.add_argument("--duration", required=True, type=int, metavar="SECONDS")
    parser.add_argument("--interval", type=int, default=10, metavar="SECONDS")
    parser.add_argument("--cgroup", type=Path, help="optional cgroup v2 path for memory and task gauges")
    args = parser.parse_args()
    if not 1 <= args.interval <= 60 or not 1 <= args.duration <= 259200:
        parser.error("interval must be 1–60 seconds and duration 1–259200 seconds")
    processes = dict(args.process)
    if len(processes) != len(args.process) or len(set(processes.values())) != len(processes) or len(processes) > 8:
        parser.error("use up to eight distinct process names and PIDs")
    if not sys.platform.startswith("linux"):
        parser.error("Linux procfs is required")
    namespace = os.readlink("/proc/self/ns/net")
    if any(os.readlink(f"/proc/{pid}/ns/net") != namespace for pid in processes.values()):
        parser.error("run the sampler in the monitored processes' network namespace")
    if args.cgroup is not None and not (args.cgroup / "cgroup.procs").is_file():
        parser.error("--cgroup must point to the monitored cgroup v2 directory")
    started = {name: proc_identity(pid)[0] for name, pid in processes.items()}
    origin = time.monotonic()
    deadline = origin + args.duration
    peaks = {name: {} for name in processes}
    network_peaks, cgroup_peaks = {}, {}
    previous = {}
    rows = 0
    ticks_per_second = os.sysconf("SC_CLK_TCK")
    while True:
        now = time.monotonic()
        samples = {name: proc_sample(pid, started[name]) for name, pid in processes.items()}
        for name, sample in samples.items():
            old = previous.get(name)
            if old is not None and now > old[0]:
                sample["cpu_percent_of_one_core"] = round((sample["cpu_ticks"] - old[1]) / (now - old[0]) / ticks_per_second * 100, 2)
            previous[name] = (now, sample["cpu_ticks"])
            add_peaks(peaks[name], {key: value for key, value in sample.items() if key != "cpu_ticks"})
        network = sockets_in_use()
        add_peaks(network_peaks, network)
        group = None
        if args.cgroup is not None:
            group = {key: optional_number(args.cgroup / filename) for key, filename in (
                ("memory_current_bytes", "memory.current"), ("memory_peak_bytes", "memory.peak"),
                ("memory_limit_bytes", "memory.max"), ("tasks", "pids.current"), ("tasks_peak", "pids.peak"),
            )}
            add_peaks(cgroup_peaks, group)
        timestamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
        print(json.dumps({"sampled_at": timestamp, "elapsed_seconds": round(now - origin, 3),
                          "processes": samples, "namespace": network, "cgroup": group}), flush=True)
        rows += 1
        if now >= deadline:
            break
        time.sleep(max(0, min(args.interval, deadline - time.monotonic())))
    print(json.dumps({"complete": True, "sample_count": rows, "duration_seconds": round(now - origin, 3),
                      "process_peaks": peaks, "namespace_peaks": network_peaks, "cgroup_peaks": cgroup_peaks}), flush=True)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError) as err:
        sys.exit(str(err))
