"""A minimal web app with a PostgreSQL database: a guest book.

GET /          the page, with the last 20 messages
POST /         adds a message (form field "message")
GET /healthz   answers 200 when the database answers

DATABASE_URL comes from the Secret Hatchyard writes for this component.
"""
import html
import os
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import psycopg

DATABASE_URL = os.environ["DATABASE_URL"]
SITE_TITLE = os.environ.get("SITE_TITLE", "Guest book")


def db():
    return psycopg.connect(DATABASE_URL, connect_timeout=5)


def migrate():
    with db() as conn:
        conn.execute(
            "CREATE TABLE IF NOT EXISTS messages ("
            " id bigserial PRIMARY KEY,"
            " body text NOT NULL CHECK (length(body) <= 500),"
            " created timestamptz NOT NULL DEFAULT now())"
        )


class Handler(BaseHTTPRequestHandler):
    def send(self, code, body, ctype="text/html; charset=utf-8"):
        data = body.encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/healthz":
            try:
                with db() as conn:
                    conn.execute("SELECT 1")
                return self.send(200, "ok", "text/plain")
            except Exception:
                return self.send(503, "database not ready", "text/plain")
        if self.path != "/":
            return self.send(404, "not found", "text/plain")
        with db() as conn:
            rows = conn.execute("SELECT body FROM messages ORDER BY id DESC LIMIT 20").fetchall()
        items = "".join(f"<li>{html.escape(r[0])}</li>" for r in rows)
        title = html.escape(SITE_TITLE)
        self.send(200, f"""<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>{title}</title>
<style>body{{font-family:system-ui,sans-serif;max-width:36rem;margin:4rem auto;padding:0 1rem}}</style></head>
<body><h1>{title}</h1><form method="post"><input name="message" maxlength="500" required>
<button>Sign</button></form><ul>{items}</ul></body></html>""")

    def do_POST(self):
        try:
            length = max(0, min(int(self.headers.get("Content-Length", 0)), 4096))
        except ValueError:
            length = 0
        form = urllib.parse.parse_qs(self.rfile.read(length).decode())
        msg = form.get("message", [""])[0].strip()[:500]
        if msg:
            with db() as conn:
                conn.execute("INSERT INTO messages (body) VALUES (%s)", (msg,))
        self.send_response(303)
        self.send_header("Location", "/")
        self.end_headers()


if __name__ == "__main__":
    migrate()
    ThreadingHTTPServer(("", 8080), Handler).serve_forever()
