"""Initialize a new, isolated local-files preview. Never reuse a live instance."""
import argparse
import getpass
import ipaddress
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import warnings


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("instance", type=Path)
    parser.add_argument("address", type=ipaddress.IPv4Address)
    parser.add_argument("--port", type=int, default=8443)
    parser.add_argument("--password-stdin", action="store_true")
    args = parser.parse_args()
    if os.geteuid() != 0:
        parser.error("请使用 sudo 初始化新目录，以设置容器文件属主")
    if not any(args.address in ipaddress.ip_network(net) for net in
               ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8")):
        parser.error("请提供本机私网或回环 IPv4 地址")
    if not 1024 <= args.port <= 65535:
        parser.error("请选择 1024 到 65535 之间的端口")
    root = args.instance.resolve()
    if root.exists() or any(c in str(root) for c in "\r\n'$:"):
        parser.error("请使用尚不存在的新目录，路径中不能含换行、单引号、美元符号或冒号")
    warnings.simplefilter("error", getpass.GetPassWarning)
    if args.password_stdin:
        if sys.stdin.isatty():
            parser.error("请通过管道传入密码")
        password = sys.stdin.buffer.readline(259).rstrip(b"\r\n")
    else:
        password = getpass.getpass("admin 密码 > ").encode()
        if password != getpass.getpass("再次输入 > ").encode():
            parser.error("两次输入不一致")
    if not 12 <= len(password) <= 256:
        parser.error("密码需要 12 到 256 字节")
    os.umask(0o077)
    root.mkdir()
    data = root / "data"
    data.mkdir()
    (data / "source").mkdir()
    (data / "source" / "sample.txt").write_text("Alink Backup\n")
    for path in [*data.rglob("*"), data]:
        os.chown(path, 41808, 41808)
    cmd = ["docker", "run", "--rm", "--pull=never", "--network=none", "--read-only",
           "--cap-drop=ALL", "--security-opt=no-new-privileges", "-i",
           "-v", f"{data}:/data", "alinkbackup-api:preview"]
    subprocess.run([*cmd, "setup", "-home", "/data/instance", "-source", "/data/source",
                    "-admin", "admin", "-password-stdin"], input=password, check=True)
    home = data / "instance"
    (home / "control").mkdir()
    (home / "control.key").write_bytes(secrets.token_bytes(32))
    (home / "targets.json").write_text(json.dumps({
        "vault": {"Driver": "local", "Root": "/data/instance/replica"}}))
    for name in ("control", "control.key", "targets.json"):
        os.chown(home / name, 41808, 41808)
    for name, uid, san in (("api", 41808, "DNS:api"), ("gateway", 41809, f"IP:{args.address}")):
        tls = root / "tls" / name
        tls.mkdir(parents=True)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-days", "90", "-keyout", "server.key", "-out", "server.crt",
                        "-subj", f"/CN=Alink Backup {name}", "-addext", f"subjectAltName={san}",
                        "-addext", "basicConstraints=critical,CA:FALSE",
                        "-addext", "extendedKeyUsage=serverAuth"], cwd=tls, check=True)
        (tls / "server.crt").chmod(0o644)
        for path in [*tls.iterdir(), tls]:
            os.chown(path, uid, uid)
    (root / ".env").write_text(f"ALINK_INSTANCE='{root}'\nALINK_HOME=/data/instance\n"
                               f"ALINK_LAN_IP={args.address}\nALINK_PORT={args.port}\n")
    print(f"实例已创建。启动后访问 https://{args.address}:{args.port}")


if __name__ == "__main__":
    main()
