import importlib.util
import io
import struct
import sys
import tarfile
import tempfile
import types
import unittest
from importlib.machinery import SourceFileLoader
from contextlib import contextmanager
from pathlib import Path
from unittest.mock import patch


loader = SourceFileLoader("evolver_guest", str(Path(__file__).with_name("evolver-guest")))
guest = importlib.util.module_from_spec(importlib.util.spec_from_loader(loader.name, loader))
if sys.platform == "win32":
    with patch.dict(sys.modules, {"resource": types.ModuleType("resource")}), patch("ctypes.CDLL"):
        loader.exec_module(guest)
else:
    loader.exec_module(guest)


def archive(entries):
    content = io.BytesIO()
    with tarfile.open(fileobj=content, mode="w:") as bundle:
        for entry, payload in entries:
            entry.size = len(payload)
            bundle.addfile(entry, io.BytesIO(payload))
    return content.getvalue()


class GuestInputTests(unittest.TestCase):
    def test_regular_archive(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(guest.os, "chown", create=True):
            root = Path(directory)
            data = archive([(tarfile.TarInfo("src/main.c"), b"int main(void) { return 0; }")])
            guest.unpack_candidate(data, root)
            self.assertEqual((root / "src" / "main.c").read_bytes(), b"int main(void) { return 0; }")

    def test_path_traversal_and_links_are_refused(self):
        link = tarfile.TarInfo("link")
        link.type = tarfile.SYMTYPE
        link.linkname = "/etc/shadow"
        for entry in (tarfile.TarInfo("../escaped"), tarfile.TarInfo("/absolute"), link):
            with self.subTest(name=entry.name), tempfile.TemporaryDirectory() as directory:
                with self.assertRaises(ValueError):
                    guest.unpack_candidate(archive([(entry, b"")]), Path(directory))

    def test_snapshot_capsule_reads_fresh_blocks_across_sector_boundary(self):
        block_size = 64 << 10
        data = b"a" * block_size + b"b" * 37
        disk = b"EVOINP1\0" + struct.pack(">Q", len(data)) + data

        @contextmanager
        def reader(path, block):
            self.assertEqual(path, guest.INPUT)
            self.assertEqual(block, block_size)
            yield lambda offset: disk[offset:offset + block]

        with patch.object(guest, "direct_reader", reader):
            self.assertEqual(guest.snapshot_capsule(), data)

    def test_barrier_waits_for_resume_and_sets_current_time(self):
        current_time = 1_700_000_000_000_000_000
        resumed = (b"EVORUN1\0" + struct.pack(">Q", current_time)).ljust(guest.SNAPSHOT_BLOCK, b"\0")
        values = iter([bytes(guest.SNAPSHOT_BLOCK), resumed])

        @contextmanager
        def reader(path, block):
            self.assertEqual(path, guest.RESULT)
            self.assertEqual(block, guest.SNAPSHOT_BLOCK)
            yield lambda offset: next(values)

        with tempfile.TemporaryDirectory() as directory:
            result = Path(directory) / "result"
            result.write_bytes(bytes(guest.RESULT_LIMIT))
            with patch.object(guest, "direct_reader", reader), patch.object(guest, "RESULT", result), \
                    patch.object(guest.time, "sleep") as waited, \
                    patch.object(guest.time, "clock_settime_ns", create=True) as set_clock, \
                    patch.object(guest.time, "CLOCK_REALTIME", 0, create=True):
                guest.snapshot_barrier()
            self.assertEqual(result.read_bytes()[:8], b"EVOSNP1\0")
            waited.assert_called_once_with(0.02)
            set_clock.assert_called_once_with(0, current_time)


if __name__ == "__main__":
    unittest.main()
