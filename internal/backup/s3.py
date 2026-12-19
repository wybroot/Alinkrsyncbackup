"""Embedded helper for bounded immutable S3 archive objects."""
import json
import os
import stat
import sys
import boto3
from botocore.config import Config
from botocore.exceptions import ClientError


def client(cfg):
    with open(cfg["Credentials"], "rb") as secret:
        info = os.fstat(secret.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
            raise ValueError("credentials must be private")
        creds = json.load(secret)
    return boto3.client(
        "s3", endpoint_url=cfg["Endpoint"], region_name=cfg["Region"],
        aws_access_key_id=creds["AccessKeyId"],
        aws_secret_access_key=creds["SecretAccessKey"],
        aws_session_token=creds.get("SessionToken"),
        verify=cfg.get("CA") or True,
        config=Config(signature_version="s3v4", connect_timeout=10,
                      read_timeout=60, retries={"mode": "standard", "total_max_attempts": 4},
                      s3={"addressing_style": "path"}))


def run(api, cfg, op, key, limit, src, dst):
    params = {"Bucket": cfg["Bucket"], "Key": cfg["Root"] + "/" + key}
    if op == "list":
        prefix = cfg["Root"] + "/"
        pages = api.get_paginator("list_objects_v2")
        for page in pages.paginate(Bucket=cfg["Bucket"], Prefix=prefix, Delimiter="/"):
            for obj in page.get("Contents", []):
                if not obj["Key"].startswith(prefix):
                    continue
                name = obj["Key"][len(prefix):]
                if len(name) == 39 and name.endswith(".commit") and all(c in "0123456789abcdef" for c in name[:32]):
                    dst.write(name.encode("ascii") + b"\n")
    elif op == "get":
        try:
            response = api.get_object(**params)
        except ClientError as exc:
            if exc.response["Error"]["Code"] in ("NoSuchKey", "404"):
                return 44
            raise
        stream = response["Body"]
        try:
            data = stream.read(limit + 1)
            if len(data) > limit or len(data) != response["ContentLength"]:
                raise ValueError("size mismatch")
            dst.write(data)
        finally:
            stream.close()
    elif op == "put":
        try:
            api.put_object(**params, Body=src.read(), IfNoneMatch="*")
        except ClientError as exc:
            if exc.response["Error"]["Code"] in ("PreconditionFailed", "412"):
                return 45
            raise
    elif op == "delete" and key.startswith("probe-"):
        version = api.head_object(**params).get("VersionId")
        if version:
            params["VersionId"] = version
        api.delete_object(**params)
    else:
        raise ValueError("invalid operation")
    return 0


if __name__ == "__main__":
    config = json.loads(sys.stdin.buffer.readline())
    sys.exit(run(client(config), config, sys.argv[1], sys.argv[2], int(sys.argv[3]),
                 sys.stdin.buffer, sys.stdout.buffer))
