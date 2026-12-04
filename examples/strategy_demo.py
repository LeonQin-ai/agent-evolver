#!/usr/bin/env python3
"""Verify strategy promotion and rollback through a disposable local daemon.

From the project root in PowerShell, with PostgreSQL running locally:
    $env:EVOLVER_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable'
    python examples/strategy_demo.py

This requires Go, psql, a database account that can create schemas, and port
8085 free. Pass --go and --psql in environments where they are outside PATH.
Use a local test database. The demo creates and removes its own random schema.
"""

import argparse
import hashlib
import http.client
import json
import os
import secrets
import subprocess
import sys
import tempfile
import time
from contextlib import contextmanager, nullcontext
from pathlib import Path
from urllib.parse import parse_qs, unquote, urlencode, urlsplit, urlunsplit


ROOT = Path(__file__).resolve().parent.parent
ADDRESS = "127.0.0.1"
PORT = 8085
CREATION_FLAGS = subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def database(url, namespace):
    dsn = urlsplit(url)
    require(
        dsn.scheme in ("postgres", "postgresql")
        and dsn.hostname in ("localhost", "127.0.0.1", "::1")
        and dsn.username and dsn.path.startswith("/") and len(dsn.path) > 1
        and not dsn.fragment,
        "Use a loopback PostgreSQL URL with explicit user and database.",
    )
    options = parse_qs(dsn.query, keep_blank_values=True, strict_parsing=True)
    require(
        not options or (
            set(options) == {"sslmode"}
            and len(options["sslmode"]) == 1
            and options["sslmode"][0] in ("disable", "allow", "prefer", "require", "verify-ca", "verify-full")
        ),
        "The demo database URL accepts only the sslmode query option.",
    )
    psql_environment = {key: value for key, value in os.environ.items() if not key.upper().startswith("PG")}
    psql_environment.update(
        PGHOST=dsn.hostname,
        PGPORT=str(dsn.port or 5432),
        PGUSER=unquote(dsn.username),
        PGDATABASE=unquote(dsn.path[1:]),
        PGPASSWORD=unquote(dsn.password or ""),
        PGSSLMODE=options.get("sslmode", ["prefer"])[0],
        PGOPTIONS="-c client_min_messages=warning",
        PGCONNECT_TIMEOUT="5",
    )
    scoped = urlunsplit(dsn._replace(query=urlencode({**options, "search_path": [namespace]}, doseq=True)))
    return scoped, psql_environment


def schema_command(psql, environment, command):
    subprocess.run(
        [psql, "--no-psqlrc", "--no-password", "--quiet", "--set=ON_ERROR_STOP=1", "--command", command],
        env=environment,
        check=True,
        timeout=15,
        creationflags=CREATION_FLAGS,
    )


def fetch(method, path, *, body=None, headers=None, expected=200):
    connection = http.client.HTTPConnection(ADDRESS, PORT, timeout=5)
    sent = dict(headers or {})
    try:
        if body is not None:
            sent["Content-Type"] = "application/json"
        connection.request(method, path, None if body is None else json.dumps(body), sent)
        response = connection.getresponse()
        content = response.read()
        require(response.status == expected, f"{method} {path} returned HTTP {response.status}, expected {expected}")
        return json.loads(content) if response.status < 300 else None
    finally:
        connection.close()


def ready(process):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        require(process.poll() is None, "The Evolver daemon exited before becoming available.")
        try:
            if fetch("GET", "/health") == {"status": "ok"}:
                return
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(0.1)
    raise RuntimeError("The Evolver daemon did not become available.")


def trace_ids(prefix, count, audit=False):
    inserted = 0
    for index in range(10_000):
        key = f"{prefix}-{index}"
        first, second = hashlib.sha256(key.encode("ascii")).digest()[:2]
        if first >= 86 and (second < 64) == audit:
            yield key
            inserted += 1
            if inserted == count:
                return
    raise RuntimeError("Could not find enough deterministic fixture IDs for the evidence partition.")


def seed(token):
    cohorts = (
        ("train-good", "recoverable", 5, True, False),
        ("train-bad", "unrecoverable", 2, False, False),
        ("audit-bad", "unrecoverable", 12, False, True),
    )
    receipts = {"training": 0, "audit": 0}
    for prefix, category, count, recovered, audit in cohorts:
        for key in trace_ids(prefix, count, audit):
            receipt = fetch(
                "POST", "/v1/evidence/traces",
                body={"id": key, "category": category, "succeeded": False, "retry_succeeded": recovered},
                headers={"Authorization": f"Bearer {token}"},
            )
            require(receipt["id"] == key, "Evidence receipt did not match the submitted trace.")
            receipts["audit" if audit else "training"] += 1
    return receipts


def run_strategy(key):
    created = fetch("POST", "/v1/runs", headers={"Idempotency-Key": key}, expected=202)
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        run = fetch("GET", f"/v1/runs/{created['id']}")
        require(not run["cancelled_at"], f"Unexpected cancellation for {key}.")
        if run["completed_at"]:
            return run
        time.sleep(0.15)
    raise RuntimeError(f"The daemon did not complete {key} within 20 seconds.")


def check_state(state, revision, generation, threshold, frozen):
    actual = (state["revision"], state["generation"], state["min_failures"], state["frozen"])
    require(actual == (revision, generation, threshold, frozen), f"Unexpected channel state {actual}.")


def proposals(run):
    return run["tasks"]["propose"]["result"]


def verify(operator, evidence, observe):
    baseline = fetch("GET", "/v1/strategy")
    check_state(baseline, 0, 0, 2, False)
    observe("baseline", {key: baseline[key] for key in ("revision", "generation", "min_failures", "frozen")})
    observe("evidence", seed(evidence))
    first = run_strategy("demo-promote")
    shadow = first["tasks"]["strategy_shadow"]["result"]
    require(first["strategy_revision"] == 0 and shadow["action"] == "promoted", "Baseline run did not promote.")
    require(proposals(first) == ["recoverable", "unrecoverable"], "Baseline did not exercise both categories.")
    promoted = fetch("GET", "/v1/strategy")
    check_state(promoted, first["id"], 1, 3, False)
    require(len(shadow["evidence"]) == 12, "Promotion did not use all twelve audited fixtures.")
    observe("promoted", {
        "run": first["id"], "pinned_revision": first["strategy_revision"],
        "proposals": proposals(first), "revision": promoted["revision"],
        "min_failures": promoted["min_failures"], "audited": len(shadow["evidence"]),
        "gain": shadow["net_recovery_gain"],
    })
    follow = run_strategy("demo-new-revision")
    require(
        follow["strategy_revision"] == first["id"] and proposals(follow) == ["recoverable"],
        "The promoted revision did not change the next run's actual proposals.",
    )
    observe("next_run", {"run": follow["id"], "pinned_revision": follow["strategy_revision"], "proposals": proposals(follow)})
    headers = {"Authorization": f"Bearer {operator}"}
    fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 1}, expected=401)
    fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 0}, headers=headers, expected=409)
    fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 1}, headers=headers)
    rolled_back = fetch("GET", "/v1/strategy")
    check_state(rolled_back, 0, 2, 2, True)
    require(
        [event["action"] for event in rolled_back["events"]] == ["rollback", "promote"],
        "Expected both promotion and rollback in the audit log.",
    )
    observe("rollback", {
        "revision": rolled_back["revision"], "generation": rolled_back["generation"],
        "min_failures": rolled_back["min_failures"], "frozen": rolled_back["frozen"],
        "events": [event["action"] for event in rolled_back["events"]],
    })
    restored = run_strategy("demo-restored-revision")
    require(
        restored["strategy_revision"] == 0 and proposals(restored) == proposals(first),
        "Rollback did not restore baseline behavior.",
    )
    observe("restored", {"run": restored["id"], "pinned_revision": restored["strategy_revision"], "proposals": proposals(restored)})
    return {
        "status": "passed",
        "promoting_run": first["id"],
        "baseline_proposals": proposals(first),
        "revision": promoted["revision"],
        "audited_evidence_count": len(shadow["evidence"]),
        "next_run_proposals": proposals(follow),
        "restored_proposals": proposals(restored),
        "rollback_generation": rolled_back["generation"],
        "frozen": rolled_back["frozen"],
    }


@contextmanager
def running_daemon(exe, work, env):
    log = work / "daemon.log"
    with log.open("wb") as stream:
        process = subprocess.Popen([str(exe)], env=env, cwd=work, stderr=stream, creationflags=CREATION_FLAGS)
        try:
            ready(process)
            yield process
        except Exception:
            if log.stat().st_size:
                print(log.read_text(encoding="utf-8", errors="replace"), file=sys.stderr)
            raise
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


def disposable_daemon(exe, scoped_dsn, work, observe):
    op_secret, evidence_secret = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    env = {
        key: value for key, value in os.environ.items()
        if not key.upper().startswith(("EVOLVER_", "EVOLUTION_", "LIGHT_AGENT_", "PG"))
    }
    # Move the clock's daily trigger away from the test window.
    env.update(
        DATABASE_URL=scoped_dsn,
        EVOLVER_RELEASE_TOKEN=op_secret,
        EVOLVER_EVIDENCE_TOKEN=evidence_secret,
        EVOLVER_LISTEN=f"{ADDRESS}:{PORT}",
        EVOLUTION_DAILY_AT="23:59",
        EVOLUTION_TZ="Etc/GMT+12" if time.gmtime().tm_hour >= 23 else "UTC",
    )
    with running_daemon(exe, work, env) as process:
        observe("ready", {"pid": process.pid, "address": f"{ADDRESS}:{PORT}", "health": fetch("GET", "/health")})
        report = verify(op_secret, evidence_secret, observe)
    with running_daemon(exe, work, env) as process:
        state = fetch("GET", "/v1/strategy")
        check_state(state, 0, 2, 2, True)
        restored = run_strategy("demo-after-restart")
        require(proposals(restored) == report["restored_proposals"], "Restart changed the restored policy.")
        observe("restart", {
            "pid": process.pid, "run": restored["id"], "revision": state["revision"],
            "generation": state["generation"], "frozen": state["frozen"], "proposals": proposals(restored),
        })
    report["verified_after_restart"] = True
    return report


def main():
    global PORT
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="go", help="Go executable")
    parser.add_argument("--psql", default="psql", help="PostgreSQL psql executable")
    parser.add_argument("--port", type=int, default=8085, help="Free loopback TCP port")
    parser.add_argument("--events", type=Path, help="Write live verification events to a new JSON Lines file")
    parser.add_argument("--step-pause", type=float, default=0, help="Pause after each event to aid live recording")
    args = parser.parse_args()
    try:
        require(1 <= args.port <= 65535, "Port must be between 1 and 65535.")
        require(0 <= args.step_pause <= 8, "Step pause must be between zero and eight seconds.")
        PORT = args.port
        try:
            fetch("GET", "/health")
        except ConnectionRefusedError:
            pass
        else:
            raise RuntimeError(f"Port {PORT} is already in use.")
        namespace = "evolver_demo_" + secrets.token_hex(8)
        scoped, sql_env = database(os.environ.get("EVOLVER_TEST_DATABASE_URL", ""), namespace)
        event_stream = args.events.open("x", encoding="utf-8") if args.events else nullcontext()
        with event_stream as events, tempfile.TemporaryDirectory(prefix="evolver-demo-") as directory:
            started_at = time.monotonic()

            def observe(stage, data):
                if events is not None:
                    entry = {"stage": stage, "elapsed_ms": round((time.monotonic() - started_at) * 1000), "data": data}
                    events.write(json.dumps(entry, ensure_ascii=True, separators=(",", ":")) + "\n")
                    events.flush()
                if stage != "complete" and args.step_pause:
                    time.sleep(args.step_pause)

            work = Path(directory).resolve()
            exe = work / ("evolver.exe" if os.name == "nt" else "evolver")
            built = subprocess.run(
                [args.go, "build", "-mod=readonly", "-o", str(exe), "."],
                cwd=ROOT, capture_output=True, text=True, timeout=180, creationflags=CREATION_FLAGS,
            )
            require(built.returncode == 0, f"Go daemon build failed: {built.stderr.strip()}")
            schema_command(args.psql, sql_env, f"CREATE SCHEMA {namespace}")
            try:
                report = disposable_daemon(exe, scoped, work, observe)
            finally:
                schema_command(args.psql, sql_env, f"DROP SCHEMA {namespace} CASCADE")
            observe("complete", report)
        print(json.dumps(report, ensure_ascii=True, indent=2))
    except (RuntimeError, ValueError, OSError, http.client.HTTPException, subprocess.SubprocessError) as error:
        print(f"Strategy demo failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
