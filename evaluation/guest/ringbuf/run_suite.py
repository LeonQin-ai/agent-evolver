#!/usr/bin/python3
"""Run the immutable C11 ring buffer demonstration suite inside the guest."""

import argparse
import hashlib
import json
import os
import re
import resource
import signal
import subprocess
import sys
import tempfile
import time
from decimal import Decimal
from pathlib import Path


FIXTURE = Path(__file__).with_name("probe.c").resolve()
SOURCE = Path("backend/src/infra/ringbuf.c")
HEADER = Path("backend/include/infra/ringbuf.h")
CASE_IDS = ("fifo-capacity", "empty-pop-clears-output", "reuse-after-wrap", "throughput")
PASS = b"ringbuf-probe:pass\n"
FAIL = b"ringbuf-probe:fail\n"
TIME = "/usr/bin/time"


def limit_probe_files():
    resource.setrlimit(resource.RLIMIT_FSIZE, (64 * 1024, 64 * 1024))


def command(args, cwd, timeout, stdout=subprocess.DEVNULL, cap_files=False):
    # The probe has no reason to inherit compiler settings or user credentials.
    env = {"PATH": "/usr/bin:/bin", "LC_ALL": "C", "HOME": str(cwd), "TMPDIR": str(cwd)}
    with subprocess.Popen(
        args, cwd=cwd, stdout=stdout, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL,
        env=env, start_new_session=True, preexec_fn=limit_probe_files if cap_files else None,
    ) as process:
        try:
            return process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait()
            raise


def input_file(root, relative):
    file = root / relative
    if not file.is_file() or file.resolve() != file or file.stat().st_size > 128 * 1024:
        raise ValueError(f"missing or oversized regular source file {relative}")
    return file


def evidence_key(source, header):
    hasher = hashlib.sha256()
    for file in (FIXTURE, Path(__file__), source, header):
        hasher.update(hashlib.sha256(file.read_bytes()).digest())
    return f"ringbuf-v1-{hasher.hexdigest()[:24]}"


def compile_probe(compiler, root, source, work):
    options = [compiler, "-std=c11", "-O2", "-Wall", "-Wextra", "-Werror"]
    candidate = work / "ringbuf.o"
    fixture = work / "probe.o"
    executable = work / "probe"
    commands = [
        [*options, "-I", str(root / "backend/include"), "-c", str(source), "-o", str(candidate)],
        [*options, "-c", str(FIXTURE), "-o", str(fixture)],
        [compiler, str(fixture), str(candidate), "-o", str(executable)],
    ]
    for args in commands:
        if command(args, work, timeout=20) != 0:
            raise ValueError("C11 probe compilation or linking failed")
    return executable


def read_timing(path):
    with path.open("rb") as stream:
        metrics = stream.read(129)
    match = re.fullmatch(rb"(\d{1,8}\.\d{1,4}) (\d{1,8}\.\d{1,4}) (\d{1,10})\n", metrics)
    if match is None:
        raise ValueError("missing or invalid GNU time measurements")
    user, system, rss = (field.decode("ascii") for field in match.groups())
    return int((Decimal(user) + Decimal(system)) * 1000), int(rss) * 1024


def measure(executable, case_id, work, evidence):
    timing = work / f"{case_id}.timing"
    output = work / f"{case_id}.stdout"
    start = time.monotonic_ns()
    with output.open("wb") as stream:
        status = command(
            [TIME, "-q", "-f", "%U %S %M", "-o", str(timing), "--", str(executable), case_id],
            work, timeout=5, stdout=stream, cap_files=True,
        )
    latency_ms = (time.monotonic_ns() - start + 999_999) // 1_000_000
    with output.open("rb") as stream:
        marker = stream.read(129)
    if (status, marker) not in ((0, PASS), (1, FAIL)):
        raise ValueError(f"{case_id} did not complete the expected probe protocol")
    cpu_ms, rss_bytes = read_timing(timing)
    return {
        "id": case_id,
        "evidence_id": f"{evidence}-{case_id}",
        "success": status == 0,
        "latency_ms": latency_ms,
        "tokens": 0,
        "cpu_ms": cpu_ms,
        "peak_memory_bytes": rss_bytes,
        "tool_calls": 0,
        "tool_errors": 0,
        "safety_violations": 0,
    }


def gates(outcomes, evidence):
    results = {
        "build": (True, "link"),
        "code_quality": (True, "compiler-warnings"),
        "functional": (outcomes["fifo-capacity"], "fifo-capacity"),
        "behavior": (outcomes["reuse-after-wrap"], "reuse-after-wrap"),
        "performance": (outcomes["throughput"], "throughput"),
        "security": (False, "security-untested"),
        "permissions": (False, "permissions-untested"),
    }
    return {
        name: {"passed": passed, "evidence_id": f"{evidence}-{record}"}
        for name, (passed, record) in results.items()
    }


def run(root, compiler):
    source = input_file(root, SOURCE)
    header = input_file(root, HEADER)
    evidence = evidence_key(source, header)
    with tempfile.TemporaryDirectory(prefix="evolver-ringbuf-") as temp:
        work = Path(temp).resolve()
        executable = compile_probe(compiler, root, source, work)
        rows = [measure(executable, case_id, work, evidence) for case_id in CASE_IDS]
    gate_report = gates({row["id"]: row["success"] for row in rows}, evidence)
    return {"cases": rows, "gates": gate_report}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, default=Path.cwd(), help="Source tree to examine")
    parser.add_argument("--compiler", type=Path, default=Path("/usr/bin/cc"), help="Trusted C11 compiler")
    args = parser.parse_args()
    try:
        report = run(args.source.resolve(strict=True), str(args.compiler.resolve(strict=True)))
    except (OSError, ValueError, subprocess.TimeoutExpired) as error:
        print(f"ringbuf suite: {error}", file=sys.stderr)
        return 1
    print(json.dumps(report, separators=(",", ":"), sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
