"""Interrupt only our own CLI in a disposable repository, then recover."""
import json
from pathlib import Path
import signal
import subprocess
import tempfile
import threading

package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.is_file():
    binary = package.parent / "bin" / "alinkbackup"

with tempfile.TemporaryDirectory(prefix="alink-drill-") as temp:
    root = Path(temp).resolve()
    state, pool, src = root / "state", root / "pool", root / "source"
    src.mkdir()

    def command(op, *args):
        return [binary, op, "-state", state, *args]

    def run(*args):
        result = subprocess.run(command(*args), capture_output=True, timeout=180)
        if result.returncode:
            raise RuntimeError(result.stderr.decode(errors="replace"))
        return json.loads(result.stdout)

    run("init", "-pool", pool)
    before = run("health")
    sample = src / "合同"
    sample.write_bytes(b"version one")
    backup = ("backup", "-source", src, "-job", "drill")
    first = run(*backup)
    sample.write_bytes(b"version two")
    with (src / "bulk").open("wb") as f:
        f.truncate(16 << 20)
    interrupted = False
    with subprocess.Popen(command(*backup), stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, text=True) as child:
        timer = threading.Timer(180, child.kill)
        timer.start()
        try:
            for line in child.stderr:
                if line.strip() == "读回校验":
                    child.kill()
                    interrupted = True
                    break
            code = child.wait(timeout=30)
        finally:
            timer.cancel()
            if child.poll() is None:
                child.kill()
    if not interrupted or code != -signal.SIGKILL:
        raise RuntimeError("did not interrupt at the verification stage")
    health = run("health")
    if health["Repo"] != before["Repo"] or health["WorkDirectories"] != 1:
        raise RuntimeError("expected an unpublished work directory")
    run("reconcile")
    run("reconcile")
    runs = run("list", "-job", "drill")
    if (sorted(item["State"] for item in runs) != ["failed", "ready"]
            or len(list((pool / "snapshots").iterdir())) != 1):
        raise RuntimeError("unexpected visible versions after reconciliation")
    recovered = root / "recovered"
    run("restore", "-id", first["ID"], "-to", recovered)
    if (recovered / "合同").read_bytes() != b"version one":
        raise RuntimeError("previous version damaged")
    (src / "bulk").unlink()
    second = run(*backup)
    run("verify", "-id", second["ID"])
    if second["ID"] == first["ID"]:
        raise RuntimeError("retry did not create a new version")
    print(json.dumps(dict(result="passed", first=first["ID"], retry=second["ID"],
                          interrupted="readback", reconciliations=2,
                          capacity=health["Capacity"], recovered="version one")))
