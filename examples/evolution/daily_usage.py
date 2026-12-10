#!/usr/bin/env python3
"""Exercise real Light Agent task traffic during an automatically scheduled daily run."""

import argparse
import datetime as dt
import json
import os
from pathlib import Path
import secrets
import socket
import tempfile
import time

from examples.support import control_plane as control
from examples.support.daily import ask, collect_pairs, say, show_results, wait_archive, wait_daily
from examples.support.light_agent import native_agent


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
