"""Verify a restored batch, optionally importing it into a fresh offline container."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import time


def verify(folder):
    marker = folder / "ready.json"
    if marker.is_symlink() or not marker.is_file():
        raise ValueError("Missing regular ready.json")
    batch = json.loads(marker.read_bytes())
    engine = batch["Database"]
    dump = {"mysql": "database.sql", "postgresql": "database.dump"}[engine]
    files = batch["Files"]
    if len(files) != 2 or {f["Name"] for f in files} != {dump, "database.json"}:
        raise ValueError("Wrong batch members")
    for f in files:
        path = folder / f["Name"]
        if path.is_symlink() or not path.is_file() or path.stat().st_size != f["Bytes"] or f["Bytes"] <= 0:
            raise ValueError("Invalid file or length")
        sha = hashlib.sha256()
        with path.open("rb") as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                sha.update(block)
        if sha.hexdigest() != f["SHA256"]:
            raise ValueError("File digest mismatch")
    metadata = json.loads((folder / "database.json").read_bytes())
    db = metadata["Inspection"]["Catalog"]["database"]
    if not re.fullmatch("[A-Za-z0-9][A-Za-z0-9_.-]*", db):
        raise ValueError("Invalid database name")
    return engine, db, folder / dump


def drill(engine, db, dump, args):
    mysql = engine == "mysql"
    command = ["docker", "run", "--pull=never", "--rm", "--detach", "--network=none"]
    if mysql:
        command += ["-e", "MYSQL_ALLOW_EMPTY_PASSWORD=yes", "-e", "MYSQL_DATABASE=" + db,
                    args.image, "--skip-networking", "--event-scheduler=OFF"]
        client = ["mysql", "--protocol=socket", "--batch", "--skip-column-names", "-uroot", db]
        importer = client + ["--binary-mode"]
        process = "mysqld"
    else:
        command += ["-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=" + db,
                    args.image, "postgres", "-c", "listen_addresses="]
        client = ["psql", "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db]
        importer = ["pg_restore", "--exit-on-error", "-U", "postgres", "-d", db]
        process = "postgres"
    cid = subprocess.check_output(command, text=True, timeout=120).strip()
    if not re.fullmatch("[0-9a-f]{64}", cid):
        raise ValueError("Invalid disposable container id")
    pipe = ["docker", "exec", "-i", cid]
    try:
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            pid = subprocess.run(pipe + ["cat", "/proc/1/comm"], capture_output=True, timeout=10)
            if pid.stdout.strip() == process.encode():
                ready = subprocess.run(pipe + client, input=b"SELECT 1;\n", capture_output=True, timeout=10)
                if ready.returncode == 0 and ready.stdout.strip() == b"1":
                    break
            time.sleep(1)
        else:
            raise TimeoutError("Test database not ready")
        with dump.open("rb") as stream:
            subprocess.run(pipe + importer, stdin=stream, stdout=subprocess.DEVNULL, check=True, timeout=7200)
        print("隔离实例导入完成。", flush=True)
        with args.query.open("rb") as stream:
            actual = subprocess.check_output(pipe + client, stdin=stream, timeout=120)
        if actual.rstrip(b"\r\n") != args.expected.read_bytes().rstrip(b"\r\n"):
            raise ValueError("Query result differs from baseline")
        print("业务查询结果与基准一致。")
    finally:
        subprocess.run(["docker", "rm", "-f", "-v", cid], check=True, timeout=60)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("folder", type=Path)
    parser.add_argument("--image", help="Locally installed disposable database image")
    parser.add_argument("--query", type=Path)
    parser.add_argument("--expected", type=Path)
    args = parser.parse_args()
    if any([args.image, args.query, args.expected]) and not all([args.image, args.query, args.expected]):
        parser.error("Specify --image, --query and --expected together")
    engine, db, dump = verify(args.folder)
    print("导出文件与批次清单一致。", flush=True)
    if args.image:
        if args.image.startswith("-"):
            parser.error("Invalid image")
        drill(engine, db, dump, args)
    else:
        print("本次仅验证文件，未执行数据库导入或业务查询。")


if __name__ == "__main__":
    main()
