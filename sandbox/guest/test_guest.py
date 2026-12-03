import importlib.util
import io
import sys
import tarfile
import tempfile
import types
import unittest
from importlib.machinery import SourceFileLoader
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


if __name__ == "__main__":
    unittest.main()
