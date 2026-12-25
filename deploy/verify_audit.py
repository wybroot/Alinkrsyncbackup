"""Verify an AlinkRsyncBackup audit ZIP in place without extracting files."""
import argparse
import hashlib
import json
import re
import zipfile


def require(condition, message):
    if not condition:
        raise ValueError(message)


def verify(path, expected):
    require(re.fullmatch("[0-9a-fA-F]{64}", expected), "请输入审计记录中的完整 SHA-256")
    digest = hashlib.sha256()
    with open(path, "rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
        require(digest.hexdigest() == expected.lower(), "ZIP 与审计记录中的 SHA-256 不符")
        with zipfile.ZipFile(source) as archive:
            manifest = json.loads(archive.read("manifest.json"))
            require(manifest["Format"] == "alink-audit-v1", "未知归档格式")
            parts = manifest["Parts"]
            require(len(archive.infolist()) == len(parts) + 1, "归档文件数不符")
            rows = 0
            for index, part in enumerate(parts, 1):
                name = f"events-{index:06d}.jsonl"
                require(part["File"] == name, "分卷顺序异常")
                count = 0
                checksum = hashlib.sha256()
                with archive.open(name) as stream:
                    for line in stream:
                        checksum.update(line)
                        event = json.loads(line)
                        require(isinstance(event, dict) and set(event) == {
                            "at", "actor", "action", "target", "outcome"
                        }, f"{name} 记录字段不符")
                        count += 1
                require(count == part["Rows"] and 0 < count <= 1000, f"{name} 条数不符")
                require(checksum.hexdigest() == part["SHA256"], f"{name} 摘要不符")
                rows += count
            require(rows == manifest["Rows"], "总记录数不符")
            return {"id": manifest["ID"], "parts": len(parts), "rows": rows, "sha256": digest.hexdigest()}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="离线核对操作审计归档")
    parser.add_argument("archive")
    parser.add_argument("--sha256", required=True, help="从归档成功记录中取得的整包摘要")
    args = parser.parse_args()
    try:
        print(json.dumps(verify(args.archive, args.sha256)))
    except (OSError, KeyError, TypeError, ValueError, zipfile.BadZipFile) as exc:
        parser.exit(1, f"归档校验失败 · {exc}\n")
