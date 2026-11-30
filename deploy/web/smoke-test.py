#!/usr/bin/env python3
"""Root-only Debian nginx integration test. Isolated loopback ports; no live config edits."""
import base64
from concurrent.futures import ThreadPoolExecutor
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import secrets
import socket
import ssl
import subprocess
import tempfile
import threading
import time


def main():
    with tempfile.TemporaryDirectory(prefix="tinyprobe-web-test-") as directory:
        root = Path(directory)
        root.chmod(0o755)
        password = secrets.token_urlsafe(24)
        credential = base64.b64encode(("dashboard:" + password).encode()).decode()
        auth = subprocess.run(["htpasswd", "-niBC", "10", "dashboard"],
                              input=password + "\n", text=True, capture_output=True, check=True).stdout
        (root / "password").write_text(auth)
        (root / "password").chmod(0o644)  # Ephemeral test-only hash; directory removed on exit.
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-keyout", str(root / "key"), "-out", str(root / "cert"),
                        "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        context = ssl.create_default_context(cafile=str(root / "cert"))
        received = []

        class Upstream(BaseHTTPRequestHandler):
            def do_GET(self):
                received.append(dict(self.headers))
                self.send_response(200)
                self.send_header("Content-Security-Policy", "default-src 'self'")
                self.end_headers()
                self.wfile.write(b"private-test-data")

            def log_message(self, *_):
                pass

        backend = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        threading.Thread(target=backend.serve_forever, daemon=True).start()
        with socket.socket() as reservation:
            reservation.bind(("127.0.0.1", 0))
            port = reservation.getsockname()[1]
        config = Path(__file__).with_name("nginx.conf").read_text()
        config = config.replace("listen 8443 ssl", f"listen 127.0.0.1:{port} ssl")
        config = config.replace("http://127.0.0.1:4312", f"http://127.0.0.1:{backend.server_port}")
        config = config.replace("/etc/tinyprobe-web/acme/live/tinyprobe-dashboard/fullchain.pem", str(root / "cert"))
        config = config.replace("/etc/tinyprobe-web/acme/live/tinyprobe-dashboard/privkey.pem", str(root / "key"))
        config = config.replace("/etc/tinyprobe-web/dashboard.htpasswd", str(root / "password"))
        config = config.replace("/run/tinyprobe-web", str(root))
        config = config.replace("syslog:server=unix:/dev/log,tag=tinyprobe_web,nohostname", str(root / "access.log"))
        (root / "nginx.conf").write_text(config)
        command = ["nginx", "-c", str(root / "nginx.conf")]
        subprocess.run(command + ["-t"], check=True, capture_output=True)
        with (root / "log").open("w+") as log:
            process = subprocess.Popen(command + ["-g", "daemon off;"], stdout=log, stderr=log)

            def request(path="/", headers=None, method="GET"):
                connection = http.client.HTTPSConnection("127.0.0.1", port, context=context, timeout=15)
                try:
                    connection.request(method, path, headers=headers or {})
                    response = connection.getresponse()
                    return response.status, dict(response.getheaders()), response.read()
                finally:
                    connection.close()

            try:
                for _ in range(50):
                    try:
                        with socket.create_connection(("127.0.0.1", port), timeout=0.1):
                            break
                    except OSError:
                        time.sleep(0.1)
                paths = ["/", "/assets/app.js", "/assets/style.css", "/api/ui/v1/summary",
                         "/api/ui/v1/nodes/example?range=1h", "/api/ui/v1/compare?range=1h&metric=loss",
                         "/api/ui/v1/alerts", "/unknown", "//api/ui/v1/summary", "/%61pi/ui/v1/summary"]
                for path in paths:
                    code, headers, body = request(path)
                    assert code in (401, 429), (path, code)
                    assert b"private-test-data" not in body
                    assert headers.get("Cache-Control") == "no-store"
                    time.sleep(0.55)
                for method in ("HEAD", "POST", "OPTIONS"):
                    assert request(method=method)[0] in (401, 429)
                assert not received, "unauthenticated traffic reached upstream"
                time.sleep(2)
                assert request(headers={"Authorization": "Basic ZGFzaGJvYXJkOndyb25n"})[0] == 401
                headers = {"Authorization": "Basic " + credential, "Cookie": "sensitive",
                           "X-Forwarded-For": "spoofed", "Forwarded": "spoofed", "Host": "untrusted.example"}
                code, response_headers, body = request(headers=headers)
                assert code == 200 and body == b"private-test-data", code
                assert response_headers.get("Content-Security-Policy") == "default-src 'self'"
                for key in ("Authorization", "Cookie", "X-Forwarded-For", "Forwarded"):
                    assert key not in received[-1], key
                with ThreadPoolExecutor(max_workers=12) as pool:
                    codes = list(pool.map(lambda _: request()[0], range(30)))
                assert 429 in codes, "rate limit never rejected a burst"
                # Credential revocation must take effect without restarting Hub/nginx.
                (root / "password").write_text("dashboard:!locked\n")
                time.sleep(6)
                assert request(headers=headers)[0] == 401
                log.flush()
                log.seek(0)
                logs = log.read()
                logs += (root / "access.log").read_text()
                assert password not in logs and credential not in logs and "sensitive" not in logs
                print("PASS: TLS, auth boundary, paths/methods, headers, no-store, rate limit, password revocation, sanitized logs")
            finally:
                process.terminate()
                process.wait(timeout=10)
                backend.shutdown()
                backend.server_close()


if __name__ == "__main__":
    main()
