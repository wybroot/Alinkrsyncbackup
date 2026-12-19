"""Exercise the offline package using synthetic disks. Never call a hypervisor."""
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import uuid
import xml.etree.ElementTree as ET


package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.is_file():
    binary = package.parent / "bin" / "alinkbackup"


def run(*args, reject=None):
    proc = subprocess.run([binary, *args], timeout=180, capture_output=True, text=True)
    if reject:
        if not proc.returncode or reject not in proc.stderr:
            raise RuntimeError(f"expected rejection {reject}, got {proc.stderr}")
        return
    if proc.returncode:
        raise RuntimeError(proc.stderr)
    return json.loads(proc.stdout)


with tempfile.TemporaryDirectory(prefix="alink-vm-") as temp:
    root = Path(temp).resolve()
    state, batch = root / "state", root / "current"
    batch.mkdir()
    cfg = json.loads((package / "vm.example.json").read_text(encoding="utf-8"))
    guest = cfg["office-vm"]["VM"]
    cfg["office-vm"]["Local"] = str(batch)
    sources = root / "sources.json"
    sources.write_text(json.dumps(cfg))
    run("init", "-state", state, "-pool", root / "pool")
    run("serve", "-check", "-state", state, "-sources", sources)
    xml = f"""<domain type="kvm">
      <name>test</name><uuid>{guest}</uuid><memory unit="KiB">2097152</memory><vcpu>2</vcpu>
      <os><type arch="x86_64" machine="pc-q35-8.2">hvm</type></os>
      <devices><interface type="bridge"><source bridge="prod"/></interface>
        <disk type="file" device="disk"><driver type="raw"/><source file="/prod/system"/>
        <target dev="vda" bus="virtio"/></disk>
        <disk type="file" device="disk"><driver type="raw"/><source file="/prod/data"/>
        <target dev="vdb" bus="virtio"/></disk></devices></domain>"""
    files = {"domain.xml": xml.encode(), "vda.raw": b"A" * 4096, "vdb.raw": b"B" * 4096}
    manifest = dict(Format="alink-libvirt-offline-v1", VM=guest, ID=uuid.uuid4().hex,
                    State="shut off", Exported=datetime.now(timezone.utc).isoformat(),
                    Files=[dict(Name=k, Bytes=len(v), SHA256=hashlib.sha256(v).hexdigest())
                           for k, v in files.items()])
    ready = json.dumps(manifest).encode()
    (batch / "ready.json").write_bytes(ready)
    for name, content in files.items():
        (batch / name).write_bytes(content)
    backup = ["backup", "-state", state, "-source", batch, "-job", "office", "-vm", guest]
    (batch / "vdb.raw").unlink()
    run(*backup, reject="摘要不符")
    (batch / "vdb.raw").write_bytes(files["vdb.raw"])
    version = run(*backup)
    run(*backup, reject="重复批次")
    shutil.rmtree(batch)
    result = run("verify", "-state", state, "-id", version["ID"])
    checksum = result["Export"]["ManifestSHA256"]
    if checksum != hashlib.sha256(ready).hexdigest():
        raise RuntimeError("unexpected manifest")
    run("restore", "-state", state, "-id", version["ID"], "-to", batch)
    out = root / "isolated"
    command = ["vm-prepare", "-batch", batch, "-to", out, "-sha256"]
    run(*command, "0" * 64, reject="摘要不符")
    restored = run(*command, checksum)
    run(*command, checksum, reject="新目录")
    config = ET.parse(restored["Config"])
    if (config.findtext("uuid") == guest or config.findtext("uuid") != restored["VM"]
            or config.findall("./devices/interface") or len(config.findall("./devices/disk")) != 2):
        raise RuntimeError("isolated XML check failed")
    for disk in config.findall("./devices/disk/source"):
        path = Path(disk.get("file"))
        if path.parent != out or path.read_bytes() != files[path.name] or path.samefile(batch / path.name):
            raise RuntimeError("disk isolation check failed")
    print("合成双盘批次通过，已核对缺盘拦截、版本摘要、新 UUID、独立磁盘和断网配置。未启动虚拟机。")
