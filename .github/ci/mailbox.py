"""Deliver synthetic notifications to isolated loopback receivers only."""
import email
import email.policy
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
from urllib.request import build_opener, ProxyHandler


def address():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return "127.0.0.1:%d" % sock.getsockname()[1]


def check(root, binary, mailpit):
    secret = secrets.token_hex(32)
    password = secrets.token_hex(24)
    key, cert = root / "key", root / "cert"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                    "-keyout", key, "-out", cert, "-days", "1", "-subj", "/CN=localhost",
                    "-addext", "subjectAltName=IP:127.0.0.1"], stderr=subprocess.PIPE, check=True)
    attempts = []
    received = {}

    class Webhook(BaseHTTPRequestHandler):
        def do_POST(self):
            body = self.rfile.read(int(self.headers["Content-Length"]))
            message = json.loads(body)
            signature = "sha256=" + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
            if (self.path != "/events" or self.headers["Idempotency-Key"] != message["ID"]
                    or not hmac.compare_digest(signature, self.headers["X-Alink-Signature"])):
                self.send_error(400)
                return
            attempts.append((message, time.monotonic()))
            received.setdefault(message["ID"], message)
            if len(attempts) == 1:
                # Persisted, but the sender never got our acknowledgement.
                self.close_connection = True
                return
            self.send_response(202)
            self.end_headers()

    with HTTPServer(("127.0.0.1", 0), Webhook) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        smtp, ui = address(), address()
        while ui == smtp:
            ui = address()
        for file, data in [("hook", secret), ("password", password), ("auth", "sender:"+password+"\n")]:
            (root / file).write_text(data)
            (root / file).chmod(0o600)
        routes = {
            "hook": {"Type": "webhook", "URL": f"https://127.0.0.1:{server.server_port}/events",
                     "SecretFile": str(root / "hook")},
            "email": {"Type": "email", "Server": smtp, "User": "sender",
                      "From": "sender@example.invalid", "To": "alerts@example.invalid",
                      "SecretFile": str(root / "password")},
        }
        (root / "routes.json").write_text(json.dumps(routes))
        opener = build_opener(ProxyHandler())

        def get(path):
            with opener.open("http://" + ui + "/api/v1/" + path, timeout=3) as response:
                return response.read()

        # No inherited Mailpit forwarding, relay or webhook configuration.
        with subprocess.Popen([mailpit, "--disable-version-check", "--listen", ui, "--smtp", smtp,
                               "--smtp-require-tls", "--smtp-tls-cert", cert, "--smtp-tls-key", key,
                               "--smtp-auth-file", root / "auth", "--smtp-disable-rdns",
                               "--database", root / "inbox.db"], cwd=root, env={"HOME": str(root)}) as proc:
            try:
                for _ in range(100):
                    if proc.poll() is not None:
                        raise RuntimeError("Mailpit stopped")
                    try:
                        if json.loads(get("messages"))["total"] == 0:
                            break
                    except OSError:
                        time.sleep(0.1)
                else:
                    raise RuntimeError("Mailpit inbox unavailable or not empty")
                env = dict(os.environ, ALINK_MAILBOX_FIXTURE=str(root), SSL_CERT_FILE=str(cert))
                subprocess.run([binary, "-test.run=^TestMailboxDelivery$", "-test.v", "-test.timeout=120s"],
                               env=env, check=True, timeout=130)
                ids = json.loads((root / "ids.json").read_text())
                inbox = json.loads(get("messages"))
                if inbox["total"] != 2:
                    raise RuntimeError("expected exactly two inbox messages")
                mail_events = []
                for item in sorted(inbox["messages"], key=lambda row: row["Created"]):
                    raw = get("message/" + item["ID"] + "/raw")
                    msg = email.message_from_bytes(raw, policy=email.policy.default)
                    body = json.loads(msg.get_content())
                    event = body["Event"]
                    mail_events.append(event)
                    title = {"raised": "备份系统告警", "resolved": "备份系统恢复"}[event]
                    if (body["ID"] != ids.pop("email/" + event) or body["Job"] != ids["job"]
                            or body["Kind"] != "backup" or msg["To"] != routes["email"]["To"]
                            or msg["From"] != routes["email"]["From"] or msg["Subject"] != title
                            or msg["Message-ID"] != "<" + body["ID"] + "@alinkbackup.local>"):
                        raise RuntimeError("inbox mismatch")
                if mail_events != ["raised", "resolved"]:
                    raise RuntimeError("unexpected inbox order")
            finally:
                proc.terminate()
                server.shutdown()
                thread.join()
        if (len(attempts) != 3 or attempts[0][0] != attempts[1][0]
                or list(received) != [ids["hook/raised"], ids["hook/resolved"]]
                or [m["Event"] for m in received.values()] != ["raised", "resolved"]
                or any(m["Job"] != ids["job"] or m["Kind"] != "backup" for m in received.values())):
            raise RuntimeError("webhook ordering, identity or deduplication mismatch")
        delay = attempts[1][1] - attempts[0][1]
        if delay < 59:
            raise RuntimeError("early retry")
        print(f"Verified 2 inbox messages and 2 unique webhook events, retry after {delay:.1f}s")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        check(Path(tmp).resolve(), Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve())
