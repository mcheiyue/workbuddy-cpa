#!/usr/bin/env python3
"""Bridge the CPA Unix socket to the Wine worker's loopback TCP endpoint."""

import http.client
import os
import socket
import socketserver
import stat
from http.server import BaseHTTPRequestHandler


SOCKET_PATH = os.environ.get("TURING_BRIDGE_SOCKET", "/run/workbuddy-turing/token.sock")
TARGET_HOST = os.environ.get("TURING_TCP_HOST", "127.0.0.1")
TARGET_PORT = int(os.environ.get("TURING_TCP_PORT", "18631"))
SHARED_SECRET = os.environ.get("TURING_BRIDGE_SECRET", "")
UNIX_FAMILY = getattr(socket, "AF_UNIX", None)


def build_upstream_headers(shared_secret, incoming_headers):
    headers = {
        "X-WorkBuddy-Token-Bridge": shared_secret,
        "Connection": "close",
    }
    account_uid = incoming_headers.get("X-WorkBuddy-Account-UID")
    if account_uid is not None:
        headers["X-WorkBuddy-Account-UID"] = account_uid
    return headers


class BridgeHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler API
        if self.path != "/v1/token":
            self._respond(404, b'{"reason":"invalid_request"}')
            return
        if not SHARED_SECRET:
            self._respond(503, b'{"reason":"bridge_unconfigured"}')
            return
        connection = None
        try:
            connection = http.client.HTTPConnection(TARGET_HOST, TARGET_PORT, timeout=10)
            connection.request(
                "GET",
                "/v1/token",
                headers=build_upstream_headers(SHARED_SECRET, self.headers),
            )
            upstream = connection.getresponse()
            body = upstream.read(65536)
            self._respond(upstream.status, body, upstream.getheader("Content-Type"))
        except (OSError, http.client.HTTPException):
            self._respond(503, b'{"reason":"worker_unavailable"}')
        finally:
            if connection is not None:
                connection.close()

    def do_POST(self):  # noqa: N802 - BaseHTTPRequestHandler API
        self._respond(405, b'{"reason":"method_not_allowed"}')

    def _respond(self, status, body, content_type="application/json; charset=utf-8"):
        self.send_response(status)
        self.send_header("Content-Type", content_type or "application/json; charset=utf-8")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, _format, *_args):
        return


class UnixStreamServer(socketserver.TCPServer):
    address_family = UNIX_FAMILY


class UnixHTTPServer(socketserver.ThreadingMixIn, UnixStreamServer):
    daemon_threads = True
    allow_reuse_address = True


def main():
    if UNIX_FAMILY is None:
        raise SystemExit("AF_UNIX is required")
    if not SHARED_SECRET:
        raise SystemExit("TURING_BRIDGE_SECRET is required")
    if TARGET_HOST != "127.0.0.1" or TARGET_PORT < 1 or TARGET_PORT > 65535:
        raise SystemExit("bridge target must be loopback")
    if not SOCKET_PATH.startswith("/"):
        raise SystemExit("bridge socket path must be absolute")
    parent = os.path.dirname(SOCKET_PATH)
    os.makedirs(parent, mode=0o750, exist_ok=True)
    if os.path.exists(SOCKET_PATH):
        if not stat_is_socket(SOCKET_PATH):
            raise SystemExit("token socket path is not a socket")
        os.unlink(SOCKET_PATH)
    server = UnixHTTPServer(SOCKET_PATH, BridgeHandler)
    os.chmod(SOCKET_PATH, 0o660)
    try:
        server.serve_forever(poll_interval=0.5)
    finally:
        server.server_close()
        try:
            os.unlink(SOCKET_PATH)
        except FileNotFoundError:
            pass


def stat_is_socket(path):
    return stat.S_ISSOCK(os.stat(path).st_mode)


if __name__ == "__main__":
    main()
