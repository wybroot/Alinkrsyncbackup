"""Offline test. No listener or network delivery."""
import json
from pathlib import Path
import secrets
import subprocess
import tempfile

package = Path(__file__).resolve().parent
binary = package / "alinkbackup"
if not binary.exists():
    binary = package.parent / "bin" / "alinkbackup"

with tempfile.TemporaryDirectory(prefix="alink-notify-") as temp:
    root = Path(temp).resolve()
    state = root / "state"
    sources = root / "sources.json"
    inbox = root / "source"
    inbox.mkdir()
    sources.write_text(json.dumps({"docs": {"Local": str(inbox)}}))
    routes = json.loads((package / "notifications.example.json").read_text())
    config = root / "channels.json"
    for name, route in routes.items():
        secret = root / name
        secret.write_text(secrets.token_hex(32))
        secret.chmod(0o600)
        route["SecretFile"] = str(secret)
    config.write_text(json.dumps(routes))
    subprocess.run([binary, "init", "-state", state, "-pool", root / "pool"],
                   check=True, capture_output=True, timeout=30)
    args = [binary, "serve", "-check", "-state", state, "-sources", sources, "-notifications", config]
    result = subprocess.run(args, capture_output=True, check=True, timeout=30)
    if json.loads(result.stdout)["State"] != "checked":
        raise RuntimeError("configuration check failed")
    (root / "events").chmod(0o644)
    if not subprocess.run(args, capture_output=True, timeout=30).returncode:
        raise RuntimeError("public key file accepted")
    (root / "events").chmod(0o600)
    routes["events"]["URL"] = "http://example.invalid/events"
    config.write_text(json.dumps(routes))
    if not subprocess.run(args, capture_output=True, timeout=30).returncode:
        raise RuntimeError("cleartext webhook accepted")
    print("邮件和 Webhook 配置检查通过，已拒绝公开可读的密钥及明文地址。未发送外部消息。")
