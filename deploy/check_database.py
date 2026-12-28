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
    if folder.is_symlink() or marker.is_symlink() or not marker.is_file():
        raise ValueError("Missing regular ready.json")
    batch = json.loads(marker.read_bytes())
    engine = batch["Database"]
    dump, format_name = {
        "mysql": ("database.sql", "MySQL SQL, InnoDB single transaction, GTID_PURGED=OFF"),
        "postgresql": ("database.dump", "PostgreSQL custom"),
    }[engine]
    files = batch["Files"]
    members = {dump, "database.json"}
    if (len(files) != 2 or {f["Name"] for f in files} != members
            or {p.name for p in folder.iterdir()} != members | {"ready.json"}):
        raise ValueError("Wrong batch members")
    for f in files:
        path = folder / f["Name"]
        if (path.is_symlink() or not path.is_file() or type(f["Bytes"]) is not int
                or path.stat().st_size != f["Bytes"] or f["Bytes"] <= 0):
            raise ValueError("Invalid file or length")
        sha = hashlib.sha256()
        with path.open("rb") as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                sha.update(block)
        if sha.hexdigest() != f["SHA256"]:
            raise ValueError("File digest mismatch")
    metadata = json.loads((folder / "database.json").read_bytes())
    inspection = metadata["Inspection"]
    if (metadata["Format"] != format_name or metadata["Started"] != batch["Exported"]
            or not batch["Tool"] or inspection["Tool"] != batch["Tool"]):
        raise ValueError("Database metadata differs from batch")
    db = inspection["Catalog"]["database"]
    if not re.fullmatch("[A-Za-z0-9][A-Za-z0-9_.-]*", db):
        raise ValueError("Invalid database name")
    return engine, db, folder / dump


def check_result(actual, expected):
    # Only a missing final newline in a nonempty baseline is optional.
    # A blank line can itself represent a row, even the only row.
    if expected and not expected.endswith(b"\n"):
        expected += b"\n"
    if actual != expected:
        raise ValueError("Query result differs from baseline")


def drill(engine, db, dump, args):
    mysql = engine == "mysql"
    command = ["docker", "run", "--pull=never", "--rm", "--detach", "--network=none"]
    if mysql:
        command += ["-e", "MYSQL_ALLOW_EMPTY_PASSWORD=yes", "-e", "MYSQL_DATABASE=" + db,
                    args.image, "--skip-networking", "--event-scheduler=OFF"]
        client = ["mysql", "--protocol=socket", "--default-character-set=utf8mb4",
                  "--batch", "--skip-column-names", "-uroot", db]
        importer = client + ["--binary-mode"]
        process = "mysqld"
    else:
        command += ["-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=" + db,
                    args.image, "postgres", "-c", "listen_addresses="]
        client = ["psql", "-X", "-qAt", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db]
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
        check_result(actual, args.expected.read_bytes())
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
