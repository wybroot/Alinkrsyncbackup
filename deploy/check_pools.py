"""Disposable two-pool drill. Only the local entry of the example is used."""
import json
from pathlib import Path
import shutil
import subprocess
import tempfile

package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.exists():
    binary = package.parent / "bin" / "alinkbackup"


def run(*args):
    result = subprocess.run([binary, *args], capture_output=True, timeout=180)
    if result.returncode:
        raise RuntimeError(result.stderr.decode(errors="replace"))
    return json.loads(result.stdout)


with tempfile.TemporaryDirectory(prefix="alink-pools-") as temp:
    root = Path(temp).resolve()
    state, pool = root / "state", root / "pool"
    source, replica = root / "docs", root / "replica"
    source.mkdir()
    replica.mkdir()
    (source / "合同").write_bytes(b"version A")
    run("init", "-state", state, "-pool", pool)
    targets = root / "targets.json"
    template = json.loads((package / "targets.example.json").read_text())["vault"]
    template["Root"] = str(replica)
    targets.write_text(json.dumps({"vault": template}))
    sources = root / "sources.json"
    sources.write_text(json.dumps({"docs": {"Local": str(source)}}))
    run("serve", "-check", "-state", state, "-sources", sources, "-targets", targets)
    args = ["-targets", targets, "-target", "vault"]
    report = run("pool-init", "-state", state, *args)
    template["ID"] = report["ID"]
    targets.write_text(json.dumps({"vault": template}))
    probe = run("pool-probe", "-state", state, *args)
    if probe["ID"] != report["ID"] or probe["Total"] < probe["Free"]:
        raise RuntimeError("pool probe failed")
    version = run("backup", "-state", state, "-job", "docs", "-source", source)
    shutil.rmtree(source)
    run("replicate", "-state", state, "-id", version["ID"], *args)
    trust = root / "trusted.json"
    shutil.copyfile(state / "config.json", trust)
    state.rename(root / "offline-control")
    pool.rename(root / "offline-primary")
    output = root / "restored"
    run("archive-restore", "-trust", trust, "-id", version["ID"], "-to", output, *args)
    if (output / "合同").read_bytes() != b"version A":
        raise RuntimeError("offline copy restoration failed")
    print("本地双池演练通过，已验证容量、断源复制及主池离线后的独立恢复。")
