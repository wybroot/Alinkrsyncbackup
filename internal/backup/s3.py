"""Embedded helper for bounded immutable S3 archive objects."""
import datetime
import struct
import json
import os
import stat
import sys
import boto3
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError


class ObjectSizeError(ValueError):
    pass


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


def lock_deadline(response, mode):
    version = response.get("VersionId")
    until = response.get("ObjectLockRetainUntilDate")
    if (not version or version == "null" or not until or until.tzinfo is None
            or response.get("ObjectLockMode") != mode):
        return 0
    return int(until.timestamp())


def run(api, cfg, op, key, limit, src, dst):
    params = {"Bucket": cfg["Bucket"], "Key": cfg["Root"] + "/" + key}
    mode = cfg.get("ObjectLockMode")
    if op == "capabilities":
        bucket = {"Bucket": cfg["Bucket"]}
        if api.get_bucket_versioning(**bucket).get("Status") != "Enabled":
            return 46
        lock = api.get_object_lock_configuration(**bucket)["ObjectLockConfiguration"]
        if lock.get("ObjectLockEnabled") != "Enabled":
            return 46
    elif op == "list":
        prefix = cfg["Root"] + "/"
        pages = api.get_paginator("list_objects_v2")
        for page in pages.paginate(Bucket=cfg["Bucket"], Prefix=prefix, Delimiter="/"):
            for obj in page.get("Contents", []):
                if not obj["Key"].startswith(prefix):
                    continue
                name = obj["Key"][len(prefix):]
                if len(name) == 39 and name.endswith(".commit") and all(c in "0123456789abcdef" for c in name[:32]):
                    dst.write(name.encode("ascii") + b"\n")
    elif op in ("get", "get-locked"):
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
                raise ObjectSizeError("size mismatch")
            if op == "get-locked":
                dst.write(struct.pack(">q", lock_deadline(response, mode)))
            dst.write(data)
        finally:
            stream.close()
    elif op == "put":
        options = {}
        if mode:
            until = datetime.datetime.fromtimestamp(cfg["LockUntil"], datetime.timezone.utc)
            if until <= datetime.datetime.now(datetime.timezone.utc):
                return 46
            options = dict(ObjectLockMode=mode, ObjectLockRetainUntilDate=until,
                           ChecksumAlgorithm="SHA256")
        try:
            response = api.put_object(**params, Body=src.read(), IfNoneMatch="*", **options)
        except ClientError as exc:
            if exc.response["Error"]["Code"] in ("PreconditionFailed", "412"):
                return 45
            raise
        if mode:
            version = response.get("VersionId")
            if not version or version == "null":
                return 46
            head = api.head_object(**params, VersionId=version)
            if head.get("VersionId") != version or lock_deadline(head, mode) < cfg["LockUntil"]:
                return 46
    elif op == "delete" and not mode and key.startswith("probe-"):
        version = api.head_object(**params).get("VersionId")
        if version:
            params["VersionId"] = version
        api.delete_object(**params)
    else:
        raise ValueError("invalid operation")
    return 0


def main():
    # Do not forward credentials, object names or vendor diagnostics to the UI.
    try:
        config = json.loads(sys.stdin.buffer.readline())
        return run(client(config), config, sys.argv[1], sys.argv[2], int(sys.argv[3]),
                   sys.stdin.buffer, sys.stdout.buffer)
    except ClientError as exc:
        code = exc.response.get("Error", {}).get("Code")
        status = exc.response.get("ResponseMetadata", {}).get("HTTPStatusCode")
        if status == 429 or code in ("SlowDown", "Throttling", "ThrottlingException",
                                     "TooManyRequestsException", "RequestLimitExceeded"):
            return 47
        if status in (401, 403) or code in ("AccessDenied", "InvalidAccessKeyId",
                                            "SignatureDoesNotMatch", "ExpiredToken"):
            return 48
        if status in (500, 502, 503, 504):
            return 49
        return 1
    except (BotoCoreError, ObjectSizeError):
        return 50


if __name__ == "__main__":
    sys.exit(main())
