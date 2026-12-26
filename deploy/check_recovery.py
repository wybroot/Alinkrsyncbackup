"""Exercise recovery against two disposable local stores and a new node."""
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile

package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.exists():
    binary = package.parent / "bin" / "alinkbackup"


def run(*args, reject=False):
    proc = subprocess.run([binary, *args], capture_output=True, timeout=180)
    if bool(proc.returncode) != reject:
        raise RuntimeError(f"{args[0]} unexpected result {proc.returncode} {proc.stderr.decode()}")
    return json.loads(proc.stdout) if proc.stdout else None


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


with tempfile.TemporaryDirectory(prefix="alink-recovery-") as tmp:
    root = Path(tmp).resolve()
    node, pool, source, vault = (root / p for p in ("state", "pool", "source", "vault"))
    source.mkdir()
    vault.mkdir()
    run("init", "-state", node, "-pool", pool)
    targets = root / "targets.json"
    spec = {"vault": {"Root": str(vault), "Driver": "local"}}
    targets.write_text(json.dumps(spec))
    location = ["-targets", targets, "-target", "vault"]
    spec["vault"]["ID"] = run("pool-init", "-state", node, *location)["ID"]
    targets.write_text(json.dumps(spec))
    key, saved = root / "control.key", root / "control.alink"
    key.write_bytes(secrets.token_bytes(32))
    key.chmod(0o600)
    cold = root / "cold"
    run("primary-add", "-state", node, "-name", "cold", "-pool", cold)
    trusted, signing = root / "trust.json", root / "offline.key"
    shutil.copy(node / "config.json", trusted)
    shutil.copy(node / "signing.key", signing)
    backup = ["-job", "docs", "-source", source]
    ids = []
    for text in ("earlier", "latest"):
        (source / "合同").write_text(text)
        item = run("backup", "-state", node, *backup, *(["-primary", "cold"] if text == "latest" else []))
        ids.append(item["ID"])
        run("replicate", "-state", node, "-id", item["ID"], *location)
        if text == "earlier":
            run("save-control", "-state", node, "-to", saved, "-control-key", key)
    node.rename(root / "lost")
    pool = pool.rename(root / "relocated")
    cold = cold.rename(root / "cold-relocated")
    mapping = ["-primary-root", f"cold={cold}"]
    control = ["-from", saved, "-control-key", key]
    new = root / "new"
    recover = ["recover", "-state", new, "-pool", pool, *control]
    for bad in ([], ["-primary-root", f"cold={pool}"], ["-primary-root", f"wrong={cold}"], mapping * 2):
        run(*recover, *bad, "-check", reject=True)
        require(not new.exists(), "invalid pool mapping published a control directory")
    recover.extend(mapping)
    run(*recover, "-signing-key", key, reject=True)
    old = pool / "snapshots" / ids[0]
    old.rename(root / "away")
    item = cold / "snapshots" / ids[1] / "tree" / "合同"
    previous_stat = item.stat()
    original = item.read_bytes()
    item.write_bytes(b"broken")
    stray = cold / "snapshots" / "unexpected"
    stray.write_text("invalid")
    damaged = run(*recover, "-check")
    issues = {issue["ID"]: (issue["Primary"], issue["Reason"]) for issue in damaged["Issues"]}
    require(issues == {ids[0]: ("default", "missing"), ids[1]: ("cold", "verification-failed"),
                       "unexpected": ("cold", "invalid-entry")}
            and sorted(issues) == damaged["Quarantined"] and not new.exists(), "wrong pool issue report")
    require(damaged["Pools"]["default"]["Quarantined"] == 1
            and damaged["Pools"]["cold"]["Quarantined"] == 2
            and damaged["Verified"] == 0, "wrong pool quarantine counts")
    (root / "away").rename(old)
    item.write_bytes(original)
    os.utime(item, ns=(previous_stat.st_atime_ns, previous_stat.st_mtime_ns))
    stray.unlink()
    report = run(*recover, "-check", "-signing-key", signing)
    require(report["State"] == "checked" and report["Verified"] == 2 and report["Added"] == 1
            and report["SigningKeyMatched"] and not new.exists(), "unexpected preview")
    pools = report["Pools"]
    require(pools["default"]["Verified"] == 1 and pools["cold"]["Verified"] == 1
            and pools["default"]["Added"] == 0 and pools["cold"]["Added"] == 1,
            "wrong per-pool verified counts")
    impact = report["Impact"]
    require("ReplicaCleanups" in impact and not any(impact.values()), "unexpected pending work")
    readonly = root / "readonly"
    run("recover", "-state", readonly, "-pool", pool, "-trust", trusted, *mapping)
    require(not (readonly / "signing.key").exists(), "unexpected key installation")
    run("restore", "-state", readonly, "-id", ids[0], "-to", root / "old")
    require((root / "old" / "合同").read_text() == "earlier", "wrong recovered version")
    run("restore", "-state", readonly, "-id", ids[1], "-to", root / "moved")
    require((root / "moved" / "合同").read_text() == "latest", "remapped pool restore failed")
    report = run(*recover, "-signing-key", signing)
    require(report["State"] == "recovered" and not report["Quarantined"], "rebuild failed")
    require(report["Impact"] == impact and report["Pools"] == pools, "recovery impact differs from preview")
    run(*recover, reject=True)
    (source / "合同").write_text("after takeover")
    latest = run("backup", "-state", new, *backup)
    run("verify", "-state", new, "-id", latest["ID"])
    source.rename(root / "lost-source")
    pool.rename(root / "lost-pool")
    cold.rename(root / "lost-cold")
    new.rename(root / "lost-new")
    readonly.rename(root / "lost-readonly")
    trust = ["-trust", trusted]
    listing = run("archive-list", *location, *trust)
    require([p["ID"] for p in listing["Versions"]] == ids[::-1]
            and all(p["State"] == "signed" for p in listing["Versions"]), "wrong inventory")
    checked = run("archive-list", *location, *control, "-full")
    require(len(checked["Versions"]) == 2 and all(p["State"] == "verified" for p in checked["Versions"]),
            "full verification failed")
    run("archive-restore", *location, *control, "-id", checked["Versions"][0]["ID"], "-to", root / "output")
    require((root / "output" / "合同").read_text() == "latest", "offline restore mismatch")
    part = next(vault.glob(ids[0] + "-*.bin"))
    part.write_bytes(b"broken!")
    bad = run("archive-list", *location, *trust, "-full", reject=True)
    require(bad["Quarantined"] == ids[:1] and [p["ID"] for p in bad["Versions"]] == ids[1:],
            "corrupt version not separated")
    run("archive-restore", *location, *trust, "-id", ids[0], "-to", root / "invalid", reject=True)
    require(not (root / "invalid").exists(), "published damaged output")
    print("新节点预检、多主池迁移与错配拦截、迁移接管、补登版本、断源查找、独立恢复和损坏拦截通过。")
