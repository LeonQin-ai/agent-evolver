import importlib.util
import socket
import struct
import unittest
from importlib.machinery import SourceFileLoader
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch


source = Path(__file__).resolve().parents[1] / "evolver-sandbox-proxy"
loader = SourceFileLoader("evolver_proxy", str(source))
proxy = importlib.util.module_from_spec(importlib.util.spec_from_loader(loader.name, loader))
loader.exec_module(proxy)


class ProxyTests(unittest.TestCase):
    def test_only_plain_tar_spool_basenames_allowed(self):
        spool = Path.cwd() / "spool"
        self.assertEqual(proxy.candidate_name(spool / "case-01.tar", spool), b"case-01.tar")
        for name in ("sub/item.tar", "../item.tar", "invalid!!.tar", "custom.json"):
            with self.subTest(name=name), self.assertRaises(ValueError):
                proxy.candidate_name(spool / name, spool)

    def test_ipc_enforces_message_length(self):
        sender, receiver = socket.socketpair()
        with sender, receiver:
            sender.sendall(b"abcdef")
            sender.shutdown(socket.SHUT_WR)
            with self.assertRaises(ValueError):
                proxy.read_message(receiver, 5, 1)

    def test_wrong_peer_cannot_launch_runner(self):
        connection = Mock()
        connection.getsockopt.return_value = struct.pack("3i", 900, 2000, 2000)
        path = Path.cwd()
        settings = SimpleNamespace(runner=path, config=path, spool=path, uid=1201)
        with patch.object(proxy.socket, "SO_PEERCRED", 17, create=True), patch.object(proxy.subprocess, "run") as launch:
            result = proxy.serve_one(connection, settings)
        self.assertIn(b"not authorized", result)
        launch.assert_not_called()
