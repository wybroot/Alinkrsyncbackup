"""Exercise migration, recovery, and rollback on a new disposable repository."""
import argparse
import hashlib
import json
import pathlib
import shutil
import sqlite3
import subprocess
import tempfile
import time

parser = argparse.ArgumentParser()
parser.add_argument("previous", type=pathlib.Path, help="M4 binary")
parser.add_argument("current", type=pathlib.Path, help="current alinkbackup binary")
parser.add_argument("--mib", type=int, default=8)
args = parser.parse_args()
if args.mib <= 0:
    parser.error("--mib must be positive")


def sha(path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


def schema(root):
    with sqlite3.connect(root / "catalog.db") as db:
        version = db.execute("PRAGMA user_version").fetchone()[0]
        if db.execute("PRAGMA integrity_check").fetchone()[0] != "ok":
            raise RuntimeError("SQLite integrity check failed")
    db.close()
    return version


with tempfile.TemporaryDirectory(prefix="alink-upgrade-") as tmp:
    root = pathlib.Path(tmp)
    if shutil.disk_usage(root).free < (args.mib * 3 + 64) * 1024**2:
        raise SystemExit("Insufficient temporary space. Set TMPDIR to a volume with space for the source, pool and restored copy.")
    state = root / "state"
    src = root / "source"
    src.mkdir()
    sample = src / "sample.bin"
    with sample.open("wb") as f:
        for i in range(args.mib):
            f.write(hashlib.shake_256(str(i).encode()).digest(1024 * 1024))
    checksum = sha(sample)

    def run(binary, op, *options):
        proc = subprocess.run([binary.resolve(), op, "-state", state, *options],
                              check=True, stdout=subprocess.PIPE, timeout=1200)
        return json.loads(proc.stdout)

    run(args.previous, "init", "-pool", root / "pool")
    version = run(args.previous, "backup", "-job", "trial", "-source", src)
    if schema(state) != 3:
        raise RuntimeError("expected M4 catalog")
    shutil.copytree(state, root / "pre-upgrade")
    run(args.current, "verify", "-id", version["ID"])
    if schema(state) != 4:
        raise RuntimeError("expected catalog v4")
    start = time.monotonic()
    report = run(args.current, "restore", "-id", version["ID"], "-to", root / "restored")
    if report["State"] != "succeeded" or sha(root / "restored" / sample.name) != checksum:
        raise RuntimeError("restore mismatch")
    elapsed = round(time.monotonic() - start, 3)
    state.rename(root / "upgraded")
    (root / "pre-upgrade").rename(state)
    old = run(args.previous, "verify", "-id", version["ID"])
    if old["Digest"] != version["Digest"] or schema(state) != 3:
        raise RuntimeError("rollback mismatch")
    print(json.dumps(dict(schema=[3, 4, 3], restored_mib=args.mib, seconds=elapsed,
                          version=version["ID"], sha256=checksum)))
