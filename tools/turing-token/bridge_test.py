#!/usr/bin/env python3
import http.server
import os
import socket
import sys
import tempfile
import threading
import time
import unittest

sys.path.insert(0, os.path.dirname(__file__))
import bridge  # noqa: E402


class Upstream(http.server.ThreadingHTTPServer):
    allow_reuse_address = True


class UpstreamHandler(http.server.BaseHTTPRequestHandler):
    seen_secret = None

    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler API
        type(self).seen_secret = self.headers.get("X-WorkBuddy-Token-Bridge")
        body = b'{"token":"v3:x"}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, _format, *_args):
        return


class BridgeTest(unittest.TestCase):
    @unittest.skipUnless(hasattr(socket, "AF_UNIX"), "Unix socket is not available on Windows")
    def test_forwards_only_with_shared_secret(self):
        upstream = Upstream(("127.0.0.1", 0), UpstreamHandler)
        upstream_thread = threading.Thread(target=upstream.serve_forever, daemon=True)
        upstream_thread.start()

        secret = "a" * 64
        bridge.TARGET_HOST, bridge.TARGET_PORT = upstream.server_address
        bridge.SHARED_SECRET = secret
        with tempfile.TemporaryDirectory() as directory:
            socket_path = os.path.join(directory, "token.sock")
            server = bridge.UnixHTTPServer(socket_path, bridge.BridgeHandler)
            os.chmod(socket_path, 0o660)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            for _ in range(20):
                if os.path.exists(socket_path):
                    break
                time.sleep(0.01)
            client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            client.connect(socket_path)
            client.sendall(b"GET /v1/token HTTP/1.1\r\nHost: local\r\nConnection: close\r\n\r\n")
            response = b""
            while True:
                chunk = client.recv(4096)
                if not chunk:
                    break
                response += chunk
            client.close()
            server.shutdown()
            server.server_close()

        upstream.shutdown()
        upstream.server_close()
        self.assertIn(b"200 OK", response)
        self.assertEqual(UpstreamHandler.seen_secret, secret)


if __name__ == "__main__":
    unittest.main()
