"""Exercise the release CLI with disposable sources, pools and recovery targets."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

BINARY = Path("bin/alinkbackup").resolve()
PAYLOAD = "文档/合同 A.txt"
DATA = b"version A" * 131072
MTIME = 1700000000123456700


def cli(*args, reject=None):
    proc = subprocess.run([BINARY, *args], text=True, capture_output=True, timeout=180)
    if reject:
        if proc.returncode <= 0 or reject not in proc.stderr:
            raise RuntimeError(f"{args[0]} expected {reject}: {proc.stderr}")
    elif proc.returncode:
        raise RuntimeError(f"{args[0]} failed: {proc.stderr}")
    else:
        return json.loads(proc.stdout)


def publish(root, target, bundle):
    src = root / "source"
    path = src / PAYLOAD
    path.parent.mkdir(parents=True)
    path.write_bytes(DATA)
    path.chmod(0o640)
    os.utime(path, ns=(MTIME, MTIME))
    (src / "空目录").mkdir()
    state = root / "state"
    pool = root / "primary"
    cli("init", "-state", state, "-pool", pool)
    config = root / "targets.json"
    config.write_text(json.dumps({"vault": target}))
    args = ["-state", state, "-targets", config, "-target", "vault"]
    target["ID"] = cli("pool-init", *args)["ID"]
    config.write_text(json.dumps({"vault": target}))
    if cli("pool-probe", *args)["ID"] != target["ID"]:
        raise RuntimeError("target identity changed")
    version = cli("backup", "-state", state, "-job", "docs", "-source", src)["ID"]
    path.write_bytes(b"version B")
    shutil.rmtree(src)
    cli("replicate", *args, "-id", version)
    # Only the public trust anchor, identifiers and synthetic archive leave this job.
    trust = json.loads((state / "config.json").read_text())
    (bundle / "trust.json").write_text(json.dumps({k: trust[k] for k in ("Pool", "Repo", "Public")}))
    (bundle / "ids.json").write_text(json.dumps([version, target["ID"]]))
    shutil.rmtree(state)
    shutil.rmtree(pool)
    return version


def restore(root, target, bundle):
    version, target["ID"] = json.loads((bundle / "ids.json").read_text())
    config = root / "restore-targets.json"
    config.write_text(json.dumps({"vault": target}))
    args = ["-trust", bundle / "trust.json", "-targets", config, "-target", "vault", "-id", version]
    cli("archive-verify", *args)
    out = root / "restored"
    report = cli("archive-restore", *args, "-to", out)
    path = out / PAYLOAD
    if (report["State"] != "succeeded" or path.read_bytes() != DATA or
            path.stat().st_mtime_ns != MTIME or path.stat().st_mode & 0o777 != 0o640 or
            not (out / "空目录").is_dir()):
        raise RuntimeError("restored data or metadata mismatch")
    print("Verified offline recovery of version", version)


def main():
    action, location = sys.argv[1:]
    bundle = Path(location).resolve()
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        target = {"Driver": "local", "Root": str(bundle / "archive")}
        if action == "publish":
            (bundle / "archive").mkdir(parents=True)
            publish(root, target, bundle)
        elif action == "restore":
            restore(root, target, bundle)
        else:
            raise ValueError(action)


if __name__ == "__main__":
    main()
