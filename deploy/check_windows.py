"""Run both sides of a Windows content-batch drill locally on Linux."""
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile

package = Path(__file__).resolve().parent
tools = package if (package / "alinkbackup").exists() else package.parent / "bin"
server = tools / "alinkbackup"
helper = tools / "alinkwindows-linux-amd64"


def run(*args, reject=None):
    result = subprocess.run(args, capture_output=True, text=True, timeout=180)
    if reject is not None:
        if result.returncode == 0 or reject not in result.stderr:
            raise RuntimeError(f"expected rejection {reject}, got {result.stderr}")
        return
    if result.returncode:
        raise RuntimeError(result.stderr)
    return json.loads(result.stdout)


with tempfile.TemporaryDirectory(prefix="alink-windows-") as temp:
    root = Path(temp).resolve()
    state = root / "state"
    source = root / "source"
    source.mkdir()
    ticket = root / "ticket.json"
    host = socket.gethostname()
    sample = source / "文档" / "合同.txt"
    sample.parent.mkdir()
    sample.write_bytes(b"keep")
    (source / "空目录").mkdir()
    (source / "零字节").touch()
    stamp = 1700000000123456700
    os.utime(sample, ns=(stamp, stamp))
    inbox = root / "current"
    run(server, "init", "-state", state, "-pool", root / "pool")
    grant = run(server, "win-ticket", "-state", state, "-job", "docs",
                "-windows", host, "-to", ticket)
    if "Seed" in grant:
        raise RuntimeError("unexpected private ticket data")
    collected = run(helper, "collect", "-source", source, "-to", inbox, "-ticket", ticket)
    ticket.unlink()
    shutil.rmtree(source)
    cfg = json.loads((package / "windows.example.json").read_text(encoding="utf-8"))
    cfg["office-files"].update(Local=str(inbox), Windows=host)
    cfg.pop("server-share")
    config = root / "sources.json"
    config.write_text(json.dumps(cfg))
    run(server, "serve", "-check", "-state", state, "-sources", config)
    backup = [server, "backup", "-state", state, "-job", "docs", "-windows", host, "-source", inbox]
    staged = inbox / "files" / sample.relative_to(source)
    staged.write_bytes(b"fake")
    run(*backup, reject="摘要不符")
    staged.write_bytes(b"keep")
    version = run(*backup)
    run(*backup, reject="重复批次")
    shutil.rmtree(inbox)
    metadata = run(server, "verify", "-state", state, "-id", version["ID"])["Export"]
    if metadata["ID"] != grant["ID"] or metadata["ManifestSHA256"] != collected["ManifestSHA256"]:
        raise RuntimeError("unexpected batch metadata")
    batch, output = root / "batch", root / "output"
    run(server, "restore", "-state", state, "-id", version["ID"], "-to", batch)
    restore = [helper, "restore", "-batch", batch, "-to", output, "-sha256", metadata["ManifestSHA256"]]
    run(*restore)
    restored = output / sample.relative_to(source)
    if (restored.read_bytes() != b"keep" or restored.stat().st_mtime_ns != stamp
            or not (output / "空目录").is_dir() or (output / "零字节").stat().st_size != 0):
        raise RuntimeError("restored content or timestamps do not match")
    run(*restore, reject="输出路径")
    print("Linux 批次演练通过，已检出同大小篡改、重复批次和恢复目录冲突，已核对内容、空目录和修改时间。")
