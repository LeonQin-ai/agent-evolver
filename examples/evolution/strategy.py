#!/usr/bin/env python3
"""Verify strategy promotion and rollback through a disposable local daemon.

From the project root in PowerShell, with PostgreSQL running locally:
    $env:EVOLVER_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable'
    python -m examples.evolution.strategy

This requires Go, psql, a database account that can create schemas, and port
8085 free. Pass --go and --psql in environments where they are outside PATH.
Use a local test database. The demo creates and removes its own random schema.
"""

import argparse
import http.client
import json
import os
import secrets
import subprocess
import sys
import tempfile
import time
from contextlib import nullcontext
from pathlib import Path

from examples.support import control_plane as control
from examples.support.daily import replay_ids


ROOT = Path(__file__).resolve().parents[2]


def seed(token):
    cohorts = (
        ("train-good", "recoverable", 5, True, False),
        ("train-bad", "unrecoverable", 2, False, False),
        ("audit-bad", "unrecoverable", 12, False, True),
    )
    receipts = {"training": 0, "audit": 0}
    for prefix, category, count, recovered, audit in cohorts:
        for key in replay_ids(prefix, count, "audit" if audit else "training"):
            receipt = control.fetch(
                "POST", "/v1/evidence/traces",
                body={"id": key, "category": category, "succeeded": False, "retry_succeeded": recovered},
                headers={"Authorization": f"Bearer {token}"},
            )
            control.require(receipt["id"] == key, "Evidence receipt did not match the submitted trace.")
            receipts["audit" if audit else "training"] += 1
    return receipts


def run_strategy(key):
    created = control.fetch("POST", "/v1/runs", headers={"Idempotency-Key": key}, expected=202)
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        run = control.fetch("GET", f"/v1/runs/{created['id']}")
        control.require(not run["cancelled_at"], f"Unexpected cancellation for {key}.")
        if run["completed_at"]:
            return run
        time.sleep(0.15)
    raise RuntimeError(f"The daemon did not complete {key} within 20 seconds.")


def check_state(state, revision, generation, threshold, frozen):
    actual = (state["revision"], state["generation"], state["min_failures"], state["frozen"])
    control.require(actual == (revision, generation, threshold, frozen), f"Unexpected channel state {actual}.")


def proposals(run):
    return run["tasks"]["propose"]["result"]


def verify(operator, evidence, observe):
    baseline = control.fetch("GET", "/v1/strategy")
    check_state(baseline, 0, 0, 2, False)
    observe("baseline", {key: baseline[key] for key in ("revision", "generation", "min_failures", "frozen")})
    observe("evidence", seed(evidence))
    first = run_strategy("demo-promote")
    shadow = first["tasks"]["strategy_shadow"]["result"]
    control.require(first["strategy_revision"] == 0 and shadow["action"] == "promoted", "Baseline run did not promote.")
    control.require(proposals(first) == ["recoverable", "unrecoverable"], "Baseline did not exercise both categories.")
    promoted = control.fetch("GET", "/v1/strategy")
    check_state(promoted, first["id"], 1, 3, False)
    control.require(len(shadow["evidence"]) == 12, "Promotion did not use all twelve audited fixtures.")
    observe("promoted", {
        "run": first["id"], "pinned_revision": first["strategy_revision"],
        "proposals": proposals(first), "revision": promoted["revision"],
        "min_failures": promoted["min_failures"], "audited": len(shadow["evidence"]),
        "gain": shadow["net_recovery_gain"],
    })
    follow = run_strategy("demo-new-revision")
    control.require(
        follow["strategy_revision"] == first["id"] and proposals(follow) == ["recoverable"],
        "The promoted revision did not change the next run's actual proposals.",
    )
    observe("next_run", {"run": follow["id"], "pinned_revision": follow["strategy_revision"], "proposals": proposals(follow)})
    headers = {"Authorization": f"Bearer {operator}"}
    control.fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 1}, expected=401)
    control.fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 0}, headers=headers, expected=409)
    control.fetch("POST", "/v1/strategy/rollback", body={"expected_generation": 1}, headers=headers)
    rolled_back = control.fetch("GET", "/v1/strategy")
    check_state(rolled_back, 0, 2, 2, True)
    control.require(
        [event["action"] for event in rolled_back["events"]] == ["rollback", "promote"],
        "Expected both promotion and rollback in the audit log.",
    )
    observe("rollback", {
        "revision": rolled_back["revision"], "generation": rolled_back["generation"],
        "min_failures": rolled_back["min_failures"], "frozen": rolled_back["frozen"],
        "events": [event["action"] for event in rolled_back["events"]],
    })
    restored = run_strategy("demo-restored-revision")
    control.require(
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
        EVOLVER_LISTEN=f"{control.ADDRESS}:{control.PORT}",
        EVOLUTION_DAILY_AT="23:59",
        EVOLUTION_TZ="Etc/GMT+12" if time.gmtime().tm_hour >= 23 else "UTC",
    )
    with control.running_daemon(exe, work, env) as process:
        observe("ready", {"pid": process.pid, "address": f"{control.ADDRESS}:{control.PORT}", "health": control.fetch("GET", "/health")})
        report = verify(op_secret, evidence_secret, observe)
    with control.running_daemon(exe, work, env) as process:
        state = control.fetch("GET", "/v1/strategy")
        check_state(state, 0, 2, 2, True)
        restored = run_strategy("demo-after-restart")
        control.require(proposals(restored) == report["restored_proposals"], "Restart changed the restored policy.")
        observe("restart", {
            "pid": process.pid, "run": restored["id"], "revision": state["revision"],
            "generation": state["generation"], "frozen": state["frozen"], "proposals": proposals(restored),
        })
    report["verified_after_restart"] = True
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", default="go", help="Go executable")
    parser.add_argument("--psql", default="psql", help="PostgreSQL psql executable")
    parser.add_argument("--port", type=int, default=8085, help="Free loopback TCP port")
    parser.add_argument("--events", type=Path, help="Write live verification events to a new JSON Lines file")
    parser.add_argument("--step-pause", type=float, default=0, help="Pause after each event to aid live recording")
    args = parser.parse_args()
    try:
        control.require(1 <= args.port <= 65535, "Port must be between 1 and 65535.")
        control.require(0 <= args.step_pause <= 8, "Step pause must be between zero and eight seconds.")
        control.PORT = args.port
        try:
            control.fetch("GET", "/health")
        except ConnectionRefusedError:
            pass
        else:
            raise RuntimeError(f"Port {control.PORT} is already in use.")
        namespace = "evolver_demo_" + secrets.token_hex(8)
        scoped, sql_env = control.database(os.environ.get("EVOLVER_TEST_DATABASE_URL", ""), namespace)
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
                cwd=ROOT, capture_output=True, text=True, timeout=180, creationflags=control.CREATION_FLAGS,
            )
            control.require(built.returncode == 0, f"Go daemon build failed: {built.stderr.strip()}")
            control.schema_command(args.psql, sql_env, f"CREATE SCHEMA {namespace}")
            try:
                report = disposable_daemon(exe, scoped, work, observe)
            finally:
                control.schema_command(args.psql, sql_env, f"DROP SCHEMA {namespace} CASCADE")
            observe("complete", report)
        print(json.dumps(report, ensure_ascii=True, indent=2))
    except (RuntimeError, ValueError, OSError, http.client.HTTPException, subprocess.SubprocessError) as error:
        print(f"Strategy demo failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
