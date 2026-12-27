"""Check the configured share, the unmounted path and a different live share."""
import os
from pathlib import Path
import sys

from replica import cli, publish, restore

op, path = sys.argv[1:]
base = Path(path)
mount = Path(os.environ["MOUNT"])
target = dict(Driver="nas", Root=str(mount), Mount=str(mount), Share=os.environ["SHARE"])
if op == "publish":
    publish(base, target, base)
elif op == "reject":
    cli("archive-list", "-trust", base / "trust.json", "-targets", base / "targets.json",
        "-target", "vault", reject="NAS 未挂载或共享不匹配")
    if any(mount.iterdir()):
        raise RuntimeError("unexpected files on fallback path")
elif op == "restore":
    restore(base, target, base)
else:
    raise ValueError(op)
