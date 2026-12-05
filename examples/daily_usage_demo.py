#!/usr/bin/env python3
"""Exercise real Light Agent task traffic during an automatically scheduled daily run."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time

import strategy_demo as control
from use_light_agent import native_agent, read_prompt


def say(label, text):
    print(f"{dt.datetime.now().strftime('%H:%M:%S')}  [{label:<9}] {text}", flush=True)


def replay_ids(prefix, count, partition):
    def matches(key):
        x, y = hashlib.sha256(key.encode("ascii")).digest()[:2]
        actual = "holdout" if x < 86 else ("audit" if y < 64 else "training")
        return actual == partition

    for index in range(10_000):
        key = f"{prefix}-{index}"
        if matches(key):
            yield key
            count -= 1
            if count == 0:
                return
    raise RuntimeError(f"Unable to generate fixture keys for {partition}.")


def ask(light, filename):
    say("USER", read_prompt(filename))
    result = light.read_file(filename)
    control.require(result["tool_ok"] is True, f"Native Light Agent file read failed for {filename}.")
    say("LIGHT", f"task #{result['id']} {result['status']}  file_read=OK")
    answer = " ".join(str(result.get("output", "")).split())
    if answer:
        say("ANSWER", answer[:112])
    return result


def collect_pairs(light, workspace, token):
    cohorts = (
        ("observed-recover", "tool", 5, True, "training"),
        ("observed-missing", "persistent-missing", 2, False, "training"),
        ("audited-missing", "persistent-missing", 12, False, "audit"),
        ("heldout-recover", "tool", 4, True, "holdout"),
    )
    pairs = [
        (key, category, appears)
        for prefix, category, count, appears, partition in cohorts
        for key in replay_ids(prefix, count, partition)
    ]

    def measure(item):
        key, category, appears = item
        filename = f"{key}.txt"
        first = light.read_file(filename)
        control.require(first["tool_ok"] is False, f"Expected a real initial file_read failure for task {first['id']}.")
        if appears:
            (workspace / filename).write_text(f"Fixture file is now available for {key}.\n", encoding="utf-8")
        second = light.read_file(filename)
        control.require(second["tool_ok"] is appears,
                        f"Unexpected native result on repeat attempt for task {second['id']}.")
        body = {"id": key, "category": category, "succeeded": first["tool_ok"], "retry_succeeded": second["tool_ok"]}
        response = control.fetch("POST", "/v1/evidence/traces", body=body,
                                 headers={"Authorization": f"Bearer {token}"})
        control.require(response["id"] == key, "Evidence receipt did not match observed attempts.")
        return category, first["id"], second["id"], second["tool_ok"]

    say("REPLAY", f"Running {len(pairs)} read-only pairs through the real /v1/chat and file_read.")
    say("REPLAY", "Test files appear for the recovery set; the persistent set remains absent.")
    with ThreadPoolExecutor(max_workers=3) as workers:
        for category, first, second, ok in workers.map(measure, pairs):
            say("EVIDENCE", f"{category:<19} initial task #{first:<3} FAILED  repeat #{second:<3} {'OK' if ok else 'FAILED'}")


def wait_daily(expected, operator):
    until = time.monotonic() + 165
    headers = {"Authorization": f"Bearer {operator}"}
    current = None
    cursor = 0
    while time.monotonic() < until:
        for run in control.fetch("GET", "/v1/runs"):
            if run["trigger"] == expected:
                if current is None:
                    say("SCHEDULER", f"Automatically started run #{run['id']} ({run['trigger']})")
                current = run["id"]
                break
        if current is not None:
            page = control.fetch("GET", f"/v1/runs/{current}/progress?after={cursor}", headers=headers)
            for event in page["events"]:
                say("DAG", f"{event['stage']:<18} {event['event']:<10} {event['at']}")
            cursor = page["cursor"]
            if page.get("has_more"):
                continue
            run = control.fetch("GET", f"/v1/runs/{current}")
            if run["completed_at"] is not None:
                return run
        time.sleep(0.25)
    raise RuntimeError("The daily scheduler did not finish before the demo deadline.")


def show_results(run):
    tasks = run["tasks"]
    source = tasks["collect"]["result"]
    native_count = sum(item["id"].startswith("la-") for item in source)
    reviewed = tasks["strategy_shadow"]["result"]
    actual = tasks["select"]["result"]["candidate"]
    control.require(native_count >= 1, "Scheduled run did not ingest actual Light Agent observations.")
    control.require(reviewed["action"] == "promoted", f"Measured evidence did not promote a strategy: {reviewed}")
    control.require(actual and actual["category"] == "tool", f"Real holdout observations did not select the tool policy: {actual}")
    state = control.fetch("GET", "/v1/strategy")
    control.require(state["revision"] == run["id"] and state["min_failures"] == 3,
                    "Daily promotion did not update the active discovery strategy.")
    say("TRACE", f"{native_count} native Light Agent observations in the daily evidence snapshot.")
    say("HOLDOUT", f"{actual['recovered']}/{actual['observed']} observed retries recovered.")
    say("EVOLUTION", f"Threshold 2 -> {state['min_failures']}; active revision #{state['revision']}.")
    say("AUDIT", f"{len(reviewed['evidence'])} distinct measured audit samples; net gain {reviewed['net_recovery_gain']}.")
    return {"status": "passed", "trigger": run["trigger"], "native_observations": native_count,
            "active_revision": state["revision"], "min_failures": state["min_failures"],
            "audited": len(reviewed["evidence"]), "selected": actual}


def wait_archive(directory, run):
    deadline = time.monotonic() + 40
    while time.monotonic() < deadline:
        for path in directory.glob("daily-*.json"):
            record = json.loads(path.read_text(encoding="utf-8"))
            metadata = record["run"]
            if (metadata["id"] == run["id"] and metadata["trigger"] == "daily"
                    and metadata["daily_date"] == run["trigger"].removeprefix("daily:")):
                control.require(metadata["state"] == "completed" and any(
                    event["scope"] == "run" and event["event"] == "completed" for event in record["events"]
                ), "Recorded daily run lacks a completed milestone.")
                say("ARCHIVE", f"Automatically wrote the day's timeline to {path.name}.")
                return path.name
        time.sleep(0.25)
    raise RuntimeError("Timed out waiting for the automatic daily recording.")


def start_demo(args, work, dsn):
    workspace, state_dir = work / "workspace", work / "light-agent-state"
    workspace.mkdir()
    state_dir.mkdir()
    (workspace / "today.txt").write_text("Release notes: finish trace verification before deployment.\n", encoding="utf-8")
    (workspace / "tomorrow.txt").write_text("Next task: check the first scheduled evolution result.\n", encoding="utf-8")
    token, operator = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    with native_agent(args.light_agent, workspace, state_dir, model_config=args.model_config) as light:
        say("RUNTIME", f"Light Agent serving at {light.base_url}.")
        say("RUNTIME", "The planner is a local fixture; file tools, tasks and traces are native."
            if args.model_config is None else "Planner uses the explicitly configured model.")
        utc = dt.datetime.now(dt.timezone.utc)
        schedule_zone = "Etc/GMT+6" if utc.hour == 23 else "UTC"
        now = utc.astimezone(dt.timezone(dt.timedelta(hours=-6))) if utc.hour == 23 else utc
        schedule = (now + dt.timedelta(seconds=58)).replace(second=0, microsecond=0)
        if (schedule - now).total_seconds() < 38:
            schedule += dt.timedelta(minutes=1)
        date = f"daily:{schedule.date().isoformat()}"
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith(
            ("EVOLVER_", "EVOLUTION_", "LIGHT_AGENT_", "PG"))}
        env.update(DATABASE_URL=dsn, EVOLVER_LISTEN=f"127.0.0.1:{args.port}", EVOLUTION_TZ=schedule_zone,
                   EVOLUTION_DAILY_AT=schedule.strftime("%H:%M"), LIGHT_AGENT_URL=light.base_url,
                   LIGHT_AGENT_SOURCE="daily-usage-demo", EVOLVER_RELEASE_TOKEN=operator,
                   EVOLVER_EVIDENCE_TOKEN=token)
        if args.archive_dir:
            env["EVOLVER_DAILY_RECORD_DIR"] = str(args.archive_dir)
        with control.running_daemon(args.evolver, work, env):
            # The disposable daemon must prove that it owns the per-run
            # credential before any fixture reaches this port.
            control.fetch("POST", "/v1/evidence/traces", body={},
                          headers={"Authorization": f"Bearer {token}"}, expected=400)
            say("SCHEDULER", f"Daily schedule: {schedule.astimezone().strftime('%H:%M:%S %Z')}; real wall clock.")
            ask(light, "today.txt")
            if args.require_paged_history:
                page = light.request("/v1/trace/history/page?limit=1")
                control.require(isinstance(page, dict) and page.get("next_cursor") and page.get("records"),
                                "Native paged history did not return the recorded user task.")
                say("CURSOR", "The native paged trace API returned the recorded user task and its cursor.")
            collect_pairs(light, workspace, token)
            ask(light, "tomorrow.txt")
            say("WAIT", "Waiting for the clock; the demo does not call POST /v1/runs.")
            run = wait_daily(date, operator)
            report = show_results(run)
            ask(light, "today.txt")
            if args.archive_dir:
                report["daily_archive"] = wait_archive(args.archive_dir, run)
            say("PASS", "User activity, live collection, scheduled execution and automatic promotion verified.")
            if args.report:
                args.report.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
            if args.linger:
                time.sleep(args.linger)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--light-agent", type=Path, required=True)
    parser.add_argument("--evolver", type=Path, required=True, help="Previously built control-plane binary")
    parser.add_argument("--model-config", type=Path, help="Explicit Light Agent runtime configuration")
    parser.add_argument("--require-paged-history", action="store_true", help="Require native trace cursor support")
    parser.add_argument("--psql", default="psql")
    parser.add_argument("--port", type=int, default=18085)
    parser.add_argument("--report", type=Path)
    parser.add_argument("--archive-dir", type=Path, help="New directory for automatic daily timeline files")
    parser.add_argument("--linger", type=float, default=0)
    args = parser.parse_args()
    for key in ("light_agent", "evolver", "model_config"):
        value = getattr(args, key)
        if value is not None:
            setattr(args, key, value.resolve(strict=True))
    control.require(1 <= args.port <= 65535 and 0 <= args.linger <= 10, "Invalid port or linger.")
    control.PORT = args.port
    with socket.socket() as listener:
        listener.bind((control.ADDRESS, args.port))
    namespace = "evolver_daily_demo_" + secrets.token_hex(6)
    dsn, sql_env = control.database(os.environ.get("EVOLVER_TEST_DATABASE_URL", ""), namespace)
    if args.archive_dir:
        args.archive_dir = args.archive_dir.resolve()
        args.archive_dir.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(prefix="evolver-daily-") as directory:
        control.schema_command(args.psql, sql_env, f"CREATE SCHEMA {namespace}")
        try:
            start_demo(args, Path(directory).resolve(), dsn)
        finally:
            control.schema_command(args.psql, sql_env, f"DROP SCHEMA {namespace} CASCADE")


if __name__ == "__main__":
    main()
