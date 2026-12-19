"""Interactive installer for a new local instance. Does not start a listener."""
import argparse
import getpass
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys
import warnings


def main():
    parser = argparse.ArgumentParser(description="初始化 Alink 备份控制台和本机文件任务")
    parser.add_argument("--home", help="尚不存在的安装目录")
    parser.add_argument("--source", help="已有的本机文件目录")
    parser.add_argument("--admin", help="初始管理员账号")
    parser.add_argument("--port", type=int, help="回环监听端口")
    parser.add_argument("--check", action="store_true", help="仅检查环境和路径")
    args = parser.parse_args()
    base = Path(__file__).resolve().parent
    binary = base / "alinkbackup"
    if not binary.is_file():
        binary = base.parent / "bin" / "alinkbackup"
    print("Alink 本机安装向导 · 仅用于新实例")
    if os.geteuid() == 0:
        print("当前为 root。建议用专用的非特权服务账号安装和运行。")
    home = args.home or input("新的安装目录绝对路径 > ").strip()
    source = args.source or input("需要备份的本机目录绝对路径 > ").strip()
    admin = args.admin or ("admin" if args.check else input("管理员账号 [admin] > ").strip() or "admin")
    port = args.port if args.port is not None else (8080 if args.check else input("本机端口 [8080] > ").strip() or 8080)
    cmd = [binary, "setup", "-home", home, "-source", source, "-admin", admin, "-port", str(port)]
    info = json.loads(subprocess.check_output([*cmd, "-check"]))
    print(f"安装到 {home}\n来源为 {source}\n管理员为 {admin}\n监听 {info['Address']}")
    volume = info["Volume"]
    print(f"目标可用 {volume['Free'] / (1 << 30):.2f} GiB", volume["Message"])
    print("初始任务停用，管理员仅能向预设隔离目录恢复。向导不会启动服务或读取业务文件内容。")
    if args.check:
        return
    if input("输入 INSTALL 创建实例，其他输入取消 > ").strip() != "INSTALL":
        print("已取消，未创建实例。")
        return
    warnings.simplefilter("error", getpass.GetPassWarning)
    while True:
        secret = getpass.getpass("管理员密码（12 到 256 字节）> ")
        if not 12 <= len(secret.encode()) <= 256:
            print("密码长度不符合要求。")
            continue
        if secret == getpass.getpass("请重复输入密码 > "):
            break
        print("两次输入不一致，请重新设置。")
    result = json.loads(subprocess.check_output([*cmd, "-password-stdin"], input=secret.encode()))
    launcher = Path(home) / "console"
    print("已创建仓库", result["Repo"], flush=True)
    subprocess.run([launcher, "check"], check=True, stdout=subprocess.DEVNULL)
    print("配置检查通过。前台启动命令为", shlex.quote(str(launcher)), "serve")
    print("服务启动后访问 http://" + result["Address"])


if __name__ == "__main__":
    try:
        main()
    except (KeyboardInterrupt, EOFError):
        sys.exit("向导已中断。若安装目录已生成，请使用其中的 console health 核对状态。")
    except getpass.GetPassWarning:
        sys.exit("当前终端不支持隐藏输入，请改用支持该功能的终端。")
    except subprocess.CalledProcessError:
        sys.exit("操作失败。若安装目录已生成，请检查配置并保留原目录。")
    except (OSError, ValueError) as exc:
        sys.exit(str(exc))
