"""Verify the new-instance workflow without registering or starting any service."""
import json
from pathlib import Path
import secrets
import sqlite3
import subprocess
import sys
import tempfile

base = Path(__file__).resolve().parent
binary = base / "alinkbackup"
if not binary.exists():
    binary = base.parent / "bin" / "alinkbackup"


def run(*args, secret=None, reject=False):
    result = subprocess.run(args, input=secret, capture_output=True, timeout=120)
    if secret and (secret in result.stdout or secret in result.stderr):
        raise RuntimeError("password in command output")
    if bool(result.returncode) != reject:
        raise RuntimeError(result.stderr.decode() or "expected command failure")
    return result.stdout


with tempfile.TemporaryDirectory(prefix="alink-install-") as temp:
    root = Path(temp).resolve()
    home, source = root / "备份 控制台", root / "文档"
    source.mkdir()
    sample = source / "合同.txt"
    sample.write_text("A")
    args = [binary, "setup", "-home", home, "-source", source, "-admin", "owner", "-port", "18888"]
    run(sys.executable, "-B", base / "setup.py", "--home", home, "--source", source, "--check")
    run(binary, "setup", "-home", source / "nested", "-source", source, "-check", reject=True)
    run(*args, "-password-stdin", secret=b"short", reject=True)
    if home.exists():
        raise RuntimeError("preflight wrote the final directory")
    password = secrets.token_hex(24).encode()
    report = json.loads(run(*args, "-password-stdin", secret=password))
    launch = home / "console"
    if report["Address"] != "127.0.0.1:18888" or report["State"] != "installed":
        raise RuntimeError("unexpected defaults")
    run(*args, "-password-stdin", secret=secrets.token_hex(32).encode(), reject=True)
    check = json.loads(run(launch, "check"))
    health = json.loads(run(launch, "health"))
    if check["Repo"] != report["Repo"] or health["Repo"] != report["Repo"]:
        raise RuntimeError("wrong pool")
    templates = json.loads((home / "profiles.json").read_text())
    for alias, kind, folder in (("linux", "local", "inbox"), ("windows", "windows", "inbox"), ("replica", "local-target", "replica")):
        if templates[alias] != {"Kind": kind, "Root": str(home / folder)} or not (home / folder).is_dir():
            raise RuntimeError("incorrect trial profile")
    profile = home / "profiles.json"
    profile.chmod(0o644)
    run(launch, "check", reject=True)
    profile.chmod(0o600)
    for name in ("profiles.json", "state/catalog.db", "state/signing.key", "destinations.json", "sources.json", "console", "alinkbackup.service"):
        path = home / name
        if path.stat().st_mode & 0o077 or password in path.read_bytes():
            raise RuntimeError("unexpected permissions or password storage")
    with sqlite3.connect(home / "state/catalog.db") as db:
        if db.execute("SELECT name,role FROM accounts").fetchall() != [("owner", "admin")]:
            raise RuntimeError("unexpected account")
        if db.execute("SELECT id,host,due FROM plans").fetchall() != [(report["Plan"], "docs", 0)]:
            raise RuntimeError("unexpected plan")
    db.close()
    installed, state = home / "alinkbackup", home / "state"
    registration = [launch, "primary-add", "-name", "cold"]
    for bad in (source / "nested", home / "recovered" / "nested"):
        run(*registration, "-pool", bad, reject=True)
        if bad.exists():
            raise RuntimeError("failed pool registration left a directory")
    run(*registration, "-pool", root / "cold")
    run(launch, "check")
    options = json.loads(run(installed, "restore-scopes", "-state", state))
    job_id = report["Plan"]
    if [v["Scope"] for v in options] != [f"job:{job_id}", f"primary:{job_id}:default", f"primary:{job_id}:cold"]:
        raise RuntimeError("unexpected CLI restore scopes")
    user = [installed, "user", "-state", state, "-name", "read-docs", "-role", "restorer", "-scope"]
    run(*user, options[-1]["Scope"], secret=secrets.token_hex(16).encode())
    def grant():
        with sqlite3.connect(state / "catalog.db") as conn:
            return conn.execute("SELECT scope,revision,hash FROM accounts WHERE name='read-docs'").fetchone()
    previous = grant()
    if not previous or previous[0] != options[-1]["Scope"]:
        raise RuntimeError("missing CLI grant")
    for scope in ("job:missing", f"primary:{job_id}:unknown", f"replica:{job_id}:missing"):
        run(*user, scope, secret=secrets.token_hex(16).encode(), reject=True)
    if grant() != previous:
        raise RuntimeError("invalid CLI grant changed account")
    operator = [installed, "user", "-state", state, "-name", "oncall", "-role", "operator", "-scope"]
    run(*operator, options[0]["Scope"], secret=secrets.token_hex(16).encode())
    run(*operator, options[-1]["Scope"], secret=secrets.token_hex(16).encode(), reject=True)
    with sqlite3.connect(state / "catalog.db") as conn:
        if conn.execute("SELECT role,scope FROM accounts WHERE name='oncall'").fetchone() != ("operator", f"job:{job_id}"):
            raise RuntimeError("unexpected operator scope")
    saved = json.loads(run(installed, "backup", "-state", state, "-job", report["Plan"], "-source", source))
    sample.write_text("B")
    output = home / "recovered" / "test"
    run(installed, "restore", "-state", state, "-id", saved["ID"], "-to", output)
    if sample.read_text() != "B" or (output / sample.name).read_text() != "A":
        raise RuntimeError("restore mismatch")
    print("安装预检、连接模板与权限、管理员、重复执行保护、停用计划、配置和隔离恢复均通过。")
