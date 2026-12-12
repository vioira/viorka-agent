#!/usr/bin/env python3
"""Build release assets or compile test packages using the same ABI."""
import argparse
import os
from pathlib import Path
import subprocess
import tempfile


# Asset suffixes are not interchangeable with GOARCH. In particular, GOARM
# defaults to hard float for v6/v7 and MIPS needs both ABI and byte order.
TARGETS = {
    "amd64": {"GOARCH": "amd64", "GOAMD64": "v1"},
    "arm64": {"GOARCH": "arm64", "GOARM64": "v8.0"},
    "armv6": {"GOARCH": "arm", "GOARM": "6,softfloat"},
    "armv7": {"GOARCH": "arm", "GOARM": "7,softfloat"},
    "mips": {"GOARCH": "mips", "GOMIPS": "softfloat"},
    "mipsle": {"GOARCH": "mipsle", "GOMIPS": "softfloat"},
    "mips64": {"GOARCH": "mips64", "GOMIPS64": "softfloat"},
    "mips64le": {"GOARCH": "mips64le", "GOMIPS64": "softfloat"},
}
PROBES = ("freebsd", "darwin", "windows")
UPDATABLE = {"amd64", "arm64"}
RUNNERS = {
    "amd64": [],
    "arm64": ["qemu-aarch64"],
    "armv6": ["qemu-arm", "-cpu", "arm1176"],
    "armv7": ["qemu-arm", "-cpu", "cortex-a8"],
    "mips": ["qemu-mips", "-cpu", "24Kc"],
    "mipsle": ["qemu-mipsel", "-cpu", "24Kc"],
    "mips64": ["qemu-mips64"],
    "mips64le": ["qemu-mips64el"],
}


def build(arch, directory, tests=False, public_key="", goos="linux"):
    if goos != "linux" and (goos not in PROBES or arch not in ("amd64", "arm64")):
        raise ValueError("unsupported release target")
    settings = dict(TARGETS[arch], GOOS=goos, CGO_ENABLED="0")
    env = dict(os.environ, **settings)
    if tests:
        subprocess.run(["go", "test", "-c", "-o", str(directory) + os.sep, "./..."],
                       env=env, check=True)
        return
    suffix = ".exe" if goos == "windows" else ""
    asset = directory / f"viorka-agent-{goos}-{arch}{suffix}"
    args = ["go", "build", "-trimpath"]
    if goos != "linux" or arch not in UPDATABLE:
        # Reduce flash usage. These probes still get detached signatures, but
        # never embed an update trust root or advertise an update supervisor.
        args.extend(["-ldflags", "-s -w"])
    elif public_key:
        args.extend(["-ldflags", f"-X github.com/vioira/viorka-agent/internal/updater.releasePublicKey={public_key}"])
    subprocess.run([*args, "-o", str(asset), "./cmd/viorka-agent"], env=env, check=True)
    info = subprocess.check_output(["go", "version", "-m", str(asset)], text=True).splitlines()
    for key, value in settings.items():
        if f"\tbuild\t{key}={value}" not in info:
            raise SystemExit(f"{asset}: expected {key}={value} in Go build info")
    return asset


def smoke(arch, asset, version):
    def expect(args, code, output):
        result = subprocess.run([*RUNNERS[arch], str(asset.resolve()), *args],
                                stdout=subprocess.PIPE, text=True, timeout=30)
        if (result.returncode, result.stdout.strip()) != (code, output):
            raise SystemExit(f"{asset} {args}: exit {result.returncode}, output {result.stdout!r}")

    expect(["version"], 0, f"viorka-agent {version} (linux/{arch})")
    if arch in UPDATABLE:
        expect(["update-supervisor", "--supported"], 0, "agent.update.v1")
        expect(["uninstall-engine", "--supported"], 0, "local-uninstall.v1")
    else:
        expect(["update-supervisor", "--supported"], 2, "")
        expect(["uninstall-engine", "--supported"], 1, "")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tests", action="store_true", help="compile all test packages only")
    parser.add_argument("--output", type=Path, help="keep binaries in this directory")
    parser.add_argument("--public-key", default="", help="embed the release public key on updatable targets")
    parser.add_argument("--smoke", metavar="VERSION", help="run smoke checks on Linux amd64 with qemu-user")
    parser.add_argument("--probes", action="store_true", help="build the non-Linux probe targets instead")
    args = parser.parse_args()
    if args.tests and (args.output or args.public_key):
        parser.error("--tests cannot be combined with release options")
    if args.smoke and not args.public_key:
        parser.error("--smoke requires --public-key")
    if args.output:
        args.output.mkdir(parents=True, exist_ok=True)
    if args.probes and (args.smoke or args.public_key):
        parser.error("native probes never use the Linux update supervisor")
    targets = [(osname, arch) for osname in PROBES for arch in ("amd64", "arm64")] if args.probes else [("linux", arch) for arch in TARGETS]
    for goos, arch in targets:
        print(f"{goos} {arch}", flush=True)
        # Discard test executables per target to keep peak disk usage bounded.
        with tempfile.TemporaryDirectory(prefix="viorka-linux-") as tmp:
            asset = build(arch, args.output or Path(tmp), args.tests, args.public_key, goos)
            if args.smoke:
                smoke(arch, asset, args.smoke)


if __name__ == "__main__":
    main()
