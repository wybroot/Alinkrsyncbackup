"""Use a disposable TLS MinIO server. No cloud account or permanent buckets."""
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile

import boto3
from botocore.exceptions import ClientError
from replica import publish, restore

IMAGE = "minio/minio@sha256:14cea493d9a34af32f524e538b8346cf79f3321eff8e708c1e2960462bd8936e"


def check(root, endpoint, ca, creds):
    api = boto3.client("s3", endpoint_url=endpoint, region_name="us-east-1",
                       aws_access_key_id=creds["AccessKeyId"], verify=str(ca),
                       aws_secret_access_key=creds["SecretAccessKey"])
    subprocess.run(["curl", "-fsS", "--retry", "12", "--retry-delay", "1", "--retry-all-errors",
                    "--max-time", "5", "--cacert", ca, endpoint + "/minio/health/ready"], check=True)
    bucket = "rc-archive"
    api.create_bucket(Bucket=bucket, ObjectLockEnabledForBucket=True)
    credentials = root / "credentials.json"
    credentials.write_text(json.dumps(creds))
    credentials.chmod(0o600)
    target = dict(Driver="s3", Endpoint=endpoint, Bucket=bucket, Region="us-east-1",
                  Root="replicas", CA=str(ca), Credentials=str(credentials),
                  ObjectLockMode="COMPLIANCE", ObjectLockDays=1)
    version = publish(root, target, root)
    objects = api.list_object_versions(Bucket=bucket)["Versions"]
    if not any(obj["Key"] == f"replicas/{version}.commit" for obj in objects):
        raise RuntimeError("missing publication record")
    for obj in objects:
        ref = dict(Bucket=bucket, Key=obj["Key"], VersionId=obj["VersionId"])
        head = api.head_object(**ref)
        if (ref["VersionId"] in ("", "null") or head["ObjectLockMode"] != "COMPLIANCE"
                or head["ObjectLockRetainUntilDate"] <= datetime.now(timezone.utc)):
            raise RuntimeError("missing retention on archive object")
    part = next(obj for obj in objects if obj["Key"].endswith(".bin"))
    try:
        api.delete_object(Bucket=bucket, Key=part["Key"], VersionId=part["VersionId"])
    except ClientError as exc:
        error = exc.response["Error"]
        if error["Code"] != "InvalidRequest" or "WORM protected" not in error["Message"]:
            raise
    else:
        raise RuntimeError("locked part deleted")
    restore(root, target, root)
    print("Verified version retention and denied deletion for a locked replica")


with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp).resolve()
    certs = root / "certs"
    certs.mkdir()
    ca = certs / "public.crt"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-keyout", certs / "private.key", "-out", ca, "-subj", "/CN=127.0.0.1",
                    "-addext", "subjectAltName=IP:127.0.0.1"], check=True, stderr=subprocess.PIPE)
    creds = dict(AccessKeyId=secrets.token_hex(8), SecretAccessKey=secrets.token_hex(20))
    env = dict(os.environ, MINIO_ROOT_USER=creds["AccessKeyId"], MINIO_ROOT_PASSWORD=creds["SecretAccessKey"])
    cid = subprocess.check_output([
        "docker", "run", "-d", "--rm", "-p", "127.0.0.1::9000", "--user", f"{os.getuid()}:{os.getgid()}",
        "-e", "MINIO_ROOT_USER", "-e", "MINIO_ROOT_PASSWORD", "-e", "HOME=/tmp",
        "-v", f"{certs}:/certs:ro", IMAGE, "server", "--certs-dir", "/certs", "/tmp/data"
    ], env=env, text=True).strip()
    try:
        addr = subprocess.check_output(["docker", "port", cid, "9000/tcp"], text=True).strip()
        check(root, "https://" + addr, ca, creds)
    finally:
        subprocess.run(["docker", "rm", "-f", cid], check=True, stdout=subprocess.DEVNULL)
