"""A recording fake for build_test.sh: Gitea, ArgoCD, the gateway.

Usage: fake_server.py <port> <log.jsonl>
Every request is appended to the log as one JSON line {"method", "path",
"auth", "body"}. Answers:
  GET  /api/v1/applications/<name>   an application document named <name>, marked as
                                     Acme/Site's (FAKE_ANNOTATION overrides, also to ""),
                                     deploying into FAKE_NS (default site) and running
                                     FAKE_DEPLOYED_SHA when that is set
  GET  .../compare/<base>...<head>   total_commits: with FAKE_NEWER, head b*40 is ahead of
                                     base a*40 and not the other way round; else 1
  GET  .../branches/<branch>         {"commit": {"id": FAKE_HEAD}} when that is set; else {}
  GET  .../commits/<sha>/statuses    the statuses posted so far, newest first
  POST /api/registry/build-tokens    {"token": "reg-tok-1"}
  POST /api/changes/candidates       with FAKE_CANDIDATE_409=replaced: 409 with reason
                                     "replaced"; =waiting: 409 without a reason
  POST /api/changes/build-settings   SETTINGS_ANSWER: args whose values hold quotes, $, backticks
                                     and newlines; FAKE_SETTINGS=wait_once: 409 no_change_yet the
                                     first time; =replaced: 409 replaced; =badname: an arg named
                                     "BAD NAME"
  anything else                      200 with {}; POST /__stop stops the server.
"""
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

port, log = int(sys.argv[1]), sys.argv[2]
statuses = []
settings_calls = []
SETTINGS_ANSWER = {
    "args": [
        {"name": "API_URL", "value": "https://api.example.com/v1?a=1&b=2 $HOME `id` \"q\" 'x'; rm -rf /\nline two\n"},
        {"name": "EMPTY", "value": ""},
    ],
    "log": ["The build gets these settings as build args: API_URL, EMPTY.",
            "STRIPE_KEY is a secret, so the build doesn't get it; your app reads it when it runs."],
}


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
        path = self.path.split("?")[0]
        if path.startswith("/api/v1/applications/"):
            name = path.rsplit("/", 1)[-1]
            notes = {"hatchyard.dev/source-repo": os.environ.get("FAKE_ANNOTATION", "Acme/Site")}
            if os.environ.get("FAKE_DEPLOYED_SHA"):
                notes["hatchyard.dev/deployed-sha"] = os.environ["FAKE_DEPLOYED_SHA"]
            self._answer({"metadata": {"name": name, "annotations": notes},
                          "spec": {"destination": {"namespace": os.environ.get("FAKE_NS", "site")},
                                   "source": {"repoURL": "https://gitea.example/acme/site-deploy.git", "path": ".",
                                              "kustomize": {"images": ["old=gitea.example/acme/site:old"]}}}})
            return
        if "/compare/" in path:
            base, _, head = path.rsplit("/", 1)[-1].partition("...")
            total = 1
            if os.environ.get("FAKE_NEWER"):
                total = 2 if (base[:1], head[:1]) == ("a", "b") else 0
            self._answer({"total_commits": total})
            return
        if "/branches/" in path:
            self._answer({"commit": {"id": os.environ["FAKE_HEAD"]}} if os.environ.get("FAKE_HEAD") else {})
            return
        if path.endswith("/statuses"):
            self._answer(list(reversed(statuses)))
            return
        self._answer({})

    def do_POST(self):
        if self.path == "/__stop":
            self._answer({"stopped": True})
            threading.Thread(target=self.server.shutdown, daemon=True).start()
            return
        body = self._record()
        if self.path == "/api/registry/build-tokens":
            self._answer({"token": "reg-tok-1", "expires": "2099-01-01T00:00:00Z"})
            return
        if self.path == "/api/changes/build-settings":
            settings_calls.append(1)
            mode = os.environ.get("FAKE_SETTINGS", "")
            if mode == "wait_once" and len(settings_calls) == 1:
                self._answer({"error": "No change waits for this commit yet.", "reason": "no_change_yet"}, 409)
            elif mode == "replaced":
                self._answer({"error": "Change #3 of this commit was replaced by a newer change.", "reason": "replaced"}, 409)
            elif mode == "badname":
                self._answer({"args": [{"name": "BAD NAME", "value": "x"}], "log": []})
            else:
                self._answer(SETTINGS_ANSWER)
            return
        if self.path == "/api/changes/candidates" and os.environ.get("FAKE_CANDIDATE_409"):
            if os.environ["FAKE_CANDIDATE_409"] == "replaced":
                self._answer({"error": "Change #24 of this commit is past building (replaced by a newer change), so it takes no more images; push again to make a new change.", "reason": "replaced"}, 409)
            else:
                self._answer({"error": "No change waits for this commit yet: the push's change opens when Gitea reports the push. Send the report again shortly."}, 409)
            return
        if "/statuses/" in self.path and isinstance(body, dict):
            statuses.append({"context": body.get("context"), "status": body.get("state")})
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
