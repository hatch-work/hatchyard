"""A recording fake for build_test.sh: Gitea statuses, ArgoCD and the gateway.

Usage: fake_server.py <port> <log.jsonl>
Every request is appended to the log as one JSON line {"method", "path",
"auth", "body"}. Answers: GET /api/v1/applications/<name> with a small app
document, 200 with {} for everything else, and stops on POST /__stop.
"""
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

port, log = int(sys.argv[1]), sys.argv[2]


class Handler(BaseHTTPRequestHandler):
    def _record(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        try:
            body = json.loads(raw.decode("utf-8")) if raw else None
        except ValueError:
            body = raw.decode("utf-8", "replace")
        with open(log, "a", encoding="utf-8") as f:
            f.write(json.dumps({"method": self.command, "path": self.path, "auth": self.headers.get("Authorization", ""), "body": body}) + "\n")
        return body

    def _answer(self, obj, status=200):
        data = json.dumps(obj).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self._record()
        if self.path.startswith("/api/v1/applications/"):
            name = self.path.rsplit("/", 1)[-1]
            self._answer({"metadata": {"name": name}, "spec": {"destination": {"namespace": "site"}, "source": {"repoURL": "https://gitea.example/acme/site-deploy.git", "path": ".", "kustomize": {"images": ["old=gitea.example/acme/site:old"]}}}})
            return
        self._answer({})

    def do_POST(self):
        if self.path == "/__stop":
            self._answer({"stopped": True})
            threading.Thread(target=self.server.shutdown, daemon=True).start()
            return
        self._record()
        if self.path.endswith("/sync") and os.environ.get("FAKE_SYNC_BUSY"):
            # ArgoCD when its automated sync already picked the change up.
            self._answer({"error": "another operation is already in progress", "code": 9}, 400)
            return
        self._answer({}, 201 if self.path.startswith("/api/scans") else 200)

    def do_PATCH(self):
        self._record()
        self._answer({})

    def do_PUT(self):
        self._record()
        self._answer({})

    def log_message(self, *args):
        pass


srv = HTTPServer(("127.0.0.1", port), Handler)
srv.serve_forever()
srv.server_close()
