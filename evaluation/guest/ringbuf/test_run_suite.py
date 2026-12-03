import json
import os
import shutil
import subprocess
import sys
import unittest
from pathlib import Path


FIXTURE = Path(__file__).resolve().parent
LIGHT_AGENT = FIXTURE.parents[3] / "light-agent"


class RingbufDemoTest(unittest.TestCase):
    def test_suite_lists_visible_fixture_cases(self):
        suite = json.loads((FIXTURE / "suite.json").read_text(encoding="utf-8"))
        source = (FIXTURE / "probe.c").read_text(encoding="utf-8")
        self.assertEqual(len(suite["cases"]), 4)
        for case in suite["cases"]:
            self.assertIn(f'"{case["id"]}"', source)

    @unittest.skipUnless(
        sys.platform.startswith("linux")
        and shutil.which("/usr/bin/cc")
        and shutil.which("/usr/bin/time")
        and (LIGHT_AGENT / "backend/src/infra/ringbuf.c").is_file(),
        "requires Linux, a C11 compiler, GNU time, and the sibling Light Agent source",
    )
    def test_trusted_ringbuf_measurement(self):
        proc = subprocess.run(
            [sys.executable, str(FIXTURE / "run_suite.py"), "--source", str(LIGHT_AGENT)],
            env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
            capture_output=True, check=True, timeout=30,
        )
        self.assertLess(len(proc.stdout), 32 * 1024)
        report = json.loads(proc.stdout)
        self.assertEqual(
            {row["id"]: row["success"] for row in report["cases"]},
            {"fifo-capacity": True, "empty-pop-clears-output": False, "reuse-after-wrap": True, "throughput": True},
        )
        self.assertTrue(report["gates"]["build"]["passed"])
        self.assertFalse(report["gates"]["security"]["passed"])
        self.assertFalse(report["gates"]["permissions"]["passed"])
        for row in report["cases"]:
            self.assertGreater(row["latency_ms"], 0)
            self.assertGreaterEqual(row["peak_memory_bytes"], 0)


if __name__ == "__main__":
    unittest.main()
