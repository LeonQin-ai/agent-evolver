import http.client
import importlib.util
import json
import socket
import sys
import tempfile
import threading
import time
import unittest
from contextlib import closing
from importlib.machinery import SourceFileLoader
from pathlib import Path
from unittest.mock import patch


source = Path(__file__).resolve().parents[1] / "evolver-sandbox-gateway"
loader = SourceFileLoader("evolver_gateway", str(source))
gateway = importlib.util.module_from_spec(importlib.util.spec_from_loader(loader.name, loader))
loader.exec_module(gateway)

TOKEN = b"x" * 48
ARCHIVE = b"test archive"
PASSED = b'{ "status": "passed", "output": "{ }", "exit_code": 0 }\n'
HEADERS = {
    "Authorization": "Bearer " + TOKEN.decode(),
    "Content-Type": "application/x-tar",
}


class GatewayTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.spool = Path(directory.name)
        self.settings = gateway.Settings(
            host="127.0.0.1", port=0, proxy=Path(sys.executable),
            proxy_config=self.spool / "client.json", spool=self.spool, token=TOKEN,
        )
        self.server = gateway.Gateway(self.settings)
        self.addCleanup(self.server.server_close)
        thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 3)
        self.addCleanup(self.server.shutdown)

    def request(self, method="POST", route=gateway.ROUTE, body=ARCHIVE, headers=HEADERS):
        with closing(http.client.HTTPConnection("127.0.0.1", self.server.server_port, timeout=3)) as conn:
            conn.request(method, route, body, headers)
            response = conn.getresponse()
            return response.status, response.read()

    def test_authenticated_archive_and_exact_report(self):
        def adapter(settings, path):
            self.assertEqual(settings, self.settings)
            self.assertEqual(path.parent, self.spool)
            self.assertRegex(path.name, r"^candidate-[a-z0-9_]+\.tar$")
            self.assertEqual(path.read_bytes(), ARCHIVE)
            return PASSED

        with patch.object(gateway, "run_local", side_effect=adapter) as runner:
            self.assertEqual(self.request(), (200, PASSED))
        runner.assert_called_once()
        deadline = time.monotonic() + 1
        while list(self.spool.iterdir()) and time.monotonic() < deadline:
            time.sleep(0.01)
        self.assertEqual(list(self.spool.iterdir()), [])

    def test_no_execution_for_invalid_requests(self):
        tests = [
            (401, "POST", gateway.ROUTE, {"Content-Type": "application/x-tar"}),
            (404, "POST", gateway.ROUTE + "?cmd=ignored", HEADERS),
            (404, "POST", "/" + gateway.ROUTE, HEADERS),
            (405, "GET", gateway.ROUTE, HEADERS),
            (415, "POST", gateway.ROUTE, {**HEADERS, "Content-Type": "application/json"}),
            (415, "POST", gateway.ROUTE, {**HEADERS, "Content-Encoding": "gzip"}),
            (411, "POST", gateway.ROUTE, HEADERS),
            (413, "POST", gateway.ROUTE, {**HEADERS, "Content-Length": str(gateway.ARCHIVE_LIMIT + 1)}),
            (400, "POST", gateway.ROUTE, {**HEADERS, "Transfer-Encoding": "chunked"}),
        ]
        with patch.object(gateway, "run_local") as runner:
            for expected, method, route, headers in tests:
                with self.subTest(method=method, route=route, expected=expected):
                    if expected == 411:
                        with socket.create_connection(("127.0.0.1", self.server.server_port), timeout=3) as conn:
                            conn.sendall(b"POST /v1/sandbox/run HTTP/1.0\r\n"
                                         b"Authorization: Bearer " + TOKEN +
                                         b"\r\nContent-Type: application/x-tar\r\n\r\n")
                            with conn.makefile("rb") as reply:
                                self.assertIn(b" 411 ", reply.readline())
                    else:
                        self.assertEqual(self.request(method, route, ARCHIVE, headers)[0], expected)
        runner.assert_not_called()
        self.assertEqual(list(self.spool.iterdir()), [])

    def test_busy_slot_returns_429(self):
        with patch.object(gateway, "run_local") as runner:
            self.assertTrue(self.server.workers.acquire(blocking=False))
            try:
                self.assertEqual(self.request()[0], 429)
            finally:
                self.server.workers.release()
        runner.assert_not_called()

    def test_adapter_error_can_return_unchanged(self):
        failure = b'{"status":"error","error":"local slot unavailable"}\n'
        with patch.object(gateway, "run_local", return_value=failure):
            self.assertEqual(self.request(), (200, failure))

    def test_nonloopback_bind_requires_tls(self):
        token = self.spool / "token"
        token.write_bytes(TOKEN + b"\n")
        token.chmod(0o600)
        client = self.settings.proxy_config
        client.write_text("{}", encoding="utf-8")
        settings = {
            "host": "127.0.0.1", "port": 8443, "proxy": sys.executable,
            "proxy_config": str(client), "spool": str(self.spool), "token_file": str(token),
        }
        config = self.spool / "gateway.json"
        config.write_text(json.dumps(settings), encoding="utf-8")
        local, tls = gateway.load_config(config)
        self.assertIsNone(tls)
        self.assertEqual(local.token, TOKEN)
        settings["host"] = "0.0.0.0"
        config.write_text(json.dumps(settings), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "TLS"):
            gateway.load_config(config)
