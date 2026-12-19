"""Time isolated restore and an independent content comparison in a disposable pool."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mib", type=int, default=1024)
    args = parser.parse_args()
    if args.mib < 1:
        parser.error("size must be positive")
    folder = Path(__file__).resolve().parent
    binary = folder / "alinkbackup"
    if not binary.exists():
        binary = folder.parent / "bin" / "alinkbackup"

    with tempfile.TemporaryDirectory(prefix="alink-size-") as temp:
        root = Path(temp)
        if shutil.disk_usage(root).free < (args.mib * 3 + 512) * 1024**2:
            raise SystemExit("Choose a TMPDIR with space for source, backup, restore and reserve.")

        def run(op, *params):
            raw = subprocess.check_output(
                [binary, op, "-state", root / "state", *params], timeout=1800)
            return json.loads(raw)

        run("init", "-pool", root / "pool")
        source = root / "source"
        source.mkdir()
        expected = hashlib.sha256()
        with (source / "sample.bin").open("wb") as stream:
            for _ in range(args.mib):
                chunk = os.urandom(1024**2)
                expected.update(chunk)
                stream.write(chunk)
            stream.flush()
            os.fsync(stream.fileno())
        version = run("backup", "-source", source, "-job", "size-test")
        source.rename(root / "offline")
        start = time.monotonic()
        result = run("restore", "-id", version["ID"], "-to", root / "restore")
        restored = time.monotonic()
        actual = hashlib.sha256()
        with (root / "restore" / "sample.bin").open("rb") as data:
            for chunk in iter(lambda: data.read(1024**2), b""):
                actual.update(chunk)
        elapsed = time.monotonic() - start
        if result["State"] != "succeeded" or actual.digest() != expected.digest():
            raise RuntimeError("Isolated restore verification failed")
        print(json.dumps(dict(version=version["ID"], mib=args.mib, sha256=actual.hexdigest(),
                              restore_seconds=round(restored-start, 3),
                              verified_seconds=round(elapsed, 3))))
        if args.mib == 1024 and elapsed > 300:
            raise SystemExit("1 GiB trial exceeded five minutes")


if __name__ == "__main__":
    main()
