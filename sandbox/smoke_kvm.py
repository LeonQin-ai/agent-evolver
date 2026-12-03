"""Run a smoke capsule through a provisioned Firecracker smoke image."""

import argparse
import io
import json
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


def run(sandbox: Path, config: Path, spool: Path, timeout: int):
    sample = b"agent-evolver sandbox smoke\n"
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
    if checks != EXPECTED or any(value is not True for value in checks.values()):
        raise ValueError(f"unexpected isolation checks: {checks!r}")
    return checks


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--sandbox", required=True, type=Path, help="absolute path to the non-root sandbox proxy")
    cli.add_argument("--config", required=True, type=Path, help="sandbox client config bound to the smoke image")
    cli.add_argument("--spool", required=True, type=Path, help="sandbox input spool configured on the execution host")
    cli.add_argument("--timeout", type=int, default=180)
    args = cli.parse_args()
    if sys.platform != "linux":
        cli.error("the smoke test requires the configured Linux/KVM execution host")
    if not all(path.is_absolute() for path in (args.sandbox, args.config, args.spool)):
        cli.error("all paths must be absolute")
    if not 1 <= args.timeout <= 980:
        cli.error("--timeout must be between 1 and 980 seconds")
    try:
        print(json.dumps(run(args.sandbox, args.config, args.spool, args.timeout), sort_keys=True))
    except (OSError, ValueError, KeyError, subprocess.TimeoutExpired) as error:
        print(f"sandbox smoke: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
