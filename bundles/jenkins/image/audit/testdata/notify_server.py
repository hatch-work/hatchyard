"""A one-request receiver for notify_test.sh: records the POST it gets.

Usage: notify_server.py <port> <out.json>
Writes {"auth", "content_type", "path", "body"} to out.json, answers 204 and exits.
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

port, out = int(sys.argv[1]), sys.argv[2]


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n)
        try:
            body = json.loads(raw.decode("utf-8"))
        except ValueError:
            body = raw.decode("utf-8", "replace")
        with open(out, "w", encoding="utf-8") as f:
            json.dump({"auth": self.headers.get("Authorization", ""), "content_type": self.headers.get("Content-Type", ""), "path": self.path, "body": body}, f)
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass


srv = HTTPServer(("127.0.0.1", port), Handler)
srv.handle_request()
srv.server_close()
