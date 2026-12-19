"""Exercise the unpacked preview against disposable files, without a listener."""
import json
from pathlib import Path
import subprocess
import tempfile

package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.is_file():
    binary = package.parent / "bin" / "alinkbackup"

with tempfile.TemporaryDirectory(prefix="alink-check-") as temp:
    root = Path(temp).resolve()
    state = root / "state"

    def run(op, *args):
        raw = subprocess.check_output([binary, op, "-state", state, *args], timeout=120)
        return json.loads(raw)

    def example(kind):
        data = (package / (kind + ".example.json")).read_text(encoding="utf-8")
        cfg = json.loads(data.replace("/srv/alink/", str(root) + "/"))
        path = root / (kind + ".json")
        path.write_text(json.dumps(cfg), encoding="utf-8")
        return path, cfg

    sources, src = example("sources")
    destinations, dest = example("destinations")
    for directory in (src["docs"]["Local"], dest["sandbox"]["Root"], dest["sandbox"]["Work"]):
        Path(directory).mkdir(mode=0o700)
    sample = Path(src["docs"]["Local"]) / "合同.txt"
    sample.write_text("A", encoding="utf-8")
    run("init", "-pool", root / "pool")
    checked = run("serve", "-check", "-sources", sources, "-destinations", destinations)
    if checked["State"] != "checked":
        raise RuntimeError("configuration check failed")
    version = run("backup", "-source", sample.parent, "-job", "docs")
    sample.write_text("B", encoding="utf-8")
    run("verify", "-id", version["ID"])
    restored = root / "restored"
    result = run("restore", "-id", version["ID"], "-to", restored)
    if (result["State"] != "succeeded" or
            (restored / sample.name).read_text(encoding="utf-8") != "A" or
            sample.read_text(encoding="utf-8") != "B"):
        raise RuntimeError("isolation or verification failure")
    print("试用包自检通过，示例配置可用，隔离恢复得到 A，源文件仍为 B。")
