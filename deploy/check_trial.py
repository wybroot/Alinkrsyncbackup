"""Check an unpacked Linux preview using disposable local data. Write JSON to stdout."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import time


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--m4", type=Path, help="trusted previous M4 binary for upgrade/rollback")
    parser.add_argument("--restore-mib", type=int, help="also measure an isolated restore")
    args = parser.parse_args()
    if args.restore_mib is not None and args.restore_mib < 1:
        parser.error("--restore-mib must be positive")
    root = Path(__file__).resolve().parent
    binary = root / "alinkbackup"
    if not binary.is_file():
        parser.error("Run check_trial.py from an unpacked preview package.")
    if args.m4 and not args.m4.is_file():
        parser.error("M4 binary not found")
    checks = [(name, []) for name in (
        "setup", "install", "pools", "recovery", "windows", "vm", "reliability", "notifications")]
    skipped = []
    if args.m4:
        checks.append(("upgrade", [args.m4.resolve(), binary]))
    else:
        skipped.append("upgrade")
    if args.restore_mib:
        checks.append(("restore_size", ["--mib", str(args.restore_mib)]))
    else:
        skipped.append("restore_size")
    results = []
    report = {"passed": False, "checks": results, "skipped": skipped}
    try:
        report["version"] = subprocess.check_output(
            [binary, "version"], text=True, timeout=15).strip()
        checksum = (root / "alinkwindows.exe.sha256").read_text().split()[0]
        if hashlib.sha256((root / "alinkwindows.exe").read_bytes()).hexdigest() != checksum:
            raise ValueError("Windows helper checksum mismatch")
        for name, params in checks:
            print("Running", name, file=sys.stderr, flush=True)
            started = time.monotonic()
            item = {"name": name, "passed": False}
            results.append(item)
            try:
                run = subprocess.run(
                    [sys.executable, "-B", root / ("check_" + name + ".py"), *params],
                    stdout=subprocess.PIPE, cwd=root, text=True, check=True)
                if name == "restore_size":
                    item["measurement"] = json.loads(run.stdout)
                item["passed"] = True
            finally:
                item["seconds"] = round(time.monotonic() - started, 3)
        report["passed"] = True
    except (OSError, ValueError, IndexError, subprocess.SubprocessError) as exc:
        print(exc, file=sys.stderr)
        report["error"] = str(exc)
    print(json.dumps(report, indent=2, ensure_ascii=False))
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    sys.exit(main())
