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
    version = publish(base, target, base)
    if target["Share"].startswith("127.0.0.1:"):
        # Prime the client cache, then simulate a silent change on the server.
        args = ["-trust", base / "trust.json", "-targets", base / "targets.json",
                "-target", "vault", "-id", version]
        cli("archive-verify", *args)
        part, = (base / "export").glob(version + "-*.bin")
        original = part.read_bytes()
        st = part.stat()

        def rewrite(data):
            part.write_bytes(data)
            os.utime(part, ns=(st.st_atime_ns, st.st_mtime_ns))

        try:
            rewrite(bytes([original[0] ^ 1]) + original[1:])
            cli("archive-verify", *args, reject="分卷 1 内容摘要或长度不同")
        finally:
            rewrite(original)
        cli("archive-verify", *args)
elif op == "reject":
    cli("archive-list", "-trust", base / "trust.json", "-targets", base / "targets.json",
        "-target", "vault", reject="NAS 未挂载或共享不匹配")
    if any(mount.iterdir()):
        raise RuntimeError("unexpected files on fallback path")
elif op == "restore":
    restore(base, target, base)
else:
    raise ValueError(op)
