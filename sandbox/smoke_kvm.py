"""Run a smoke capsule through a provisioned Firecracker smoke image."""

from __future__ import annotations

import argparse
import io
import json
import re
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path


EXPECTED = {
    "input_delivered": True,
    "unprivileged": True,
    "root_readonly": True,
    "result_disk_protected": True,
    "input_disk_protected": True,
    "no_guest_nic": True,
}


def run(sandbox: Path, config: Path, spool: Path, timeout: int, marker: str, expected_error: str | None):
    sample = f"agent-evolver sandbox smoke {marker}\n".encode("ascii")
    with tempfile.NamedTemporaryFile(dir=spool.resolve(), prefix="smoke-", suffix=".tar") as file:
        entry = tarfile.TarInfo("smoke.txt")
        entry.size = len(sample)
        entry.mode = 0o444
        with tarfile.open(fileobj=file, mode="w", format=tarfile.USTAR_FORMAT) as capsule:
            capsule.addfile(entry, io.BytesIO(sample))
        file.flush()
        result = subprocess.run(
            [sandbox, "run", "--config", config, "--input", file.name],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=timeout,
            check=False,
        )
    if expected_error is not None:
        report = json.loads(result.stdout)
        if result.returncode != 1 or report.get("status") != "error" or expected_error not in report.get("error", ""):
            raise ValueError(f"runner did not reject snapshot as expected: {report!r}")
        return {"rejected": expected_error}
    if result.returncode:
        detail = result.stdout or result.stderr
        raise ValueError(f"runner exited with code {result.returncode}: {detail.decode(errors='replace').strip()}")
    report = json.loads(result.stdout)
    if (
        not isinstance(report, dict)
        or report.get("status") != "passed"
        or report.get("exit_code") != 0
        or report.get("output_truncated") is not False
        or not isinstance(report.get("output"), str)
    ):
        raise ValueError(f"guest did not complete the smoke suite: {report!r}")
    checks = json.loads(report["output"])
    if checks.get("marker") != marker or any(checks.get(name) is not value for name, value in EXPECTED.items()):
        raise ValueError(f"unexpected isolation checks: {checks!r}")
    if set(checks) != EXPECTED.keys() | {"marker"}:
        raise ValueError(f"unexpected smoke output: {checks!r}")
    return checks


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--sandbox", required=True, type=Path, help="absolute path to the non-root sandbox proxy")
    cli.add_argument("--config", required=True, type=Path, help="sandbox client config bound to the smoke image")
    cli.add_argument("--spool", required=True, type=Path, help="sandbox input spool configured on the execution host")
    cli.add_argument("--timeout", type=int, default=180)
    cli.add_argument("--marker", default="default", help="unique ASCII marker checked inside the guest")
    cli.add_argument("--expect-error", help="require a runner infrastructure error containing this text")
    args = cli.parse_args()
    if sys.platform != "linux":
        cli.error("the smoke test requires the configured Linux/KVM execution host")
    if not all(path.is_absolute() for path in (args.sandbox, args.config, args.spool)):
        cli.error("all paths must be absolute")
    if not 1 <= args.timeout <= 980:
        cli.error("--timeout must be between 1 and 980 seconds")
    if not re.fullmatch(r"[a-z0-9-]{1,40}", args.marker):
        cli.error("--marker must contain 1 to 40 lowercase ASCII letters, digits or hyphens")
    try:
        print(json.dumps(run(args.sandbox, args.config, args.spool, args.timeout, args.marker, args.expect_error), sort_keys=True))
    except (OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
        print(f"sandbox smoke: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
