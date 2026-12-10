#!/usr/bin/env python3
"""Show a signed daily release restoring an interrupted desktop file read on Windows."""

import argparse
import base64
from contextlib import contextmanager
import ctypes
from ctypes import wintypes
import datetime as dt
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import tempfile
from threading import Lock, Thread
import time
from unittest.mock import patch
from urllib.parse import urlencode

from examples.support import control_plane as control, daily
from examples.support.desktop import DesktopPlanner, reserve_port, running_desktop, stage_desktop
from examples.support.light_agent import FINISHED, NativeLightAgent, read_prompt, running_native


DECISION = "/v1/capabilities/retry-eligibility"
OVERVIEW = "/v1/evolution/overview"
LOCKED_FILE = "checklist.txt"
CONTENTS = "发布验收清单：备份完成，检查通过，可以发布。"
EXPECTED_QUERY = {"category": "tool", "idempotency_verified": True, "prior_retries": 0}


class Position(ctypes.Structure):
    _fields_ = [("internal", ctypes.c_size_t), ("internal_high", ctypes.c_size_t),
                ("offset", wintypes.DWORD), ("offset_high", wintypes.DWORD), ("event", wintypes.HANDLE)]


class ByteLock:
    """A real Windows byte-range lock. Other handles can open the file but cannot read it."""

    def __init__(self, path):
        api = ctypes.WinDLL("kernel32", use_last_error=True)
        signatures = {
            "CreateFileW": (wintypes.HANDLE, (wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, wintypes.LPVOID,
                                                wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)),
            "LockFileEx": (wintypes.BOOL, (wintypes.HANDLE, wintypes.DWORD, wintypes.DWORD, wintypes.DWORD,
                                            wintypes.DWORD, ctypes.POINTER(Position))),
            "UnlockFileEx": (wintypes.BOOL, (wintypes.HANDLE, wintypes.DWORD, wintypes.DWORD, wintypes.DWORD,
                                              ctypes.POINTER(Position))),
            "CloseHandle": (wintypes.BOOL, (wintypes.HANDLE,)),
        }
        for name, (result, args) in signatures.items():
            function = getattr(api, name)
            function.restype, function.argtypes = result, args
        self.api = api
        self.path = path
        self.locked = False

    def __enter__(self):
        read_write, share_read_write, open_existing = 0xC0000000, 3, 3
        self.handle = self.api.CreateFileW(str(self.path), read_write, share_read_write, None, open_existing, 0, None)
        if self.handle in (None, ctypes.c_void_p(-1).value):
            raise ctypes.WinError(ctypes.get_last_error())
        if not self.api.LockFileEx(self.handle, 3, 0, 64, 0, ctypes.byref(Position())):
            error = ctypes.WinError(ctypes.get_last_error())
            self.api.CloseHandle(self.handle)
            raise error
        self.locked = True
        return self

    def unlock(self):
        if not self.locked or not self.api.UnlockFileEx(self.handle, 0, 64, 0, ctypes.byref(Position())):
            raise ctypes.WinError(ctypes.get_last_error())
        self.locked = False

    def __exit__(self, *_):
        self.api.CloseHandle(self.handle)


class DecisionRelay:
    def __init__(self, decide):
        self.decide = decide
        self.guard = Lock()
        self.file = None
        self.decisions = []

    @contextmanager
    def intercept(self, file):
        with self.guard:
            control.require(self.file is None, "A replay already owns the lock fixture.")
            self.file = file
            self.decisions = []
        try:
            yield self.decisions
        finally:
            with self.guard:
                self.file = None

    @contextmanager
    def serve(self, live=False):
        relay = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def reply(self, body):
                data = json.dumps(body).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                if not live or self.path != OVERVIEW:
                    self.send_error(404)
                    return
                try:
                    self.reply(control.fetch("GET", OVERVIEW))
                except (OSError, RuntimeError):
                    self.send_error(502)

            def do_POST(self):
                if self.path != DECISION:
                    self.send_error(404)
                    return
                try:
                    size = int(self.headers["Content-Length"])
                    if not 0 < size <= 512:
                        raise ValueError("invalid retry request size")
                    body = json.loads(self.rfile.read(size))
                    if body != EXPECTED_QUERY:
                        raise ValueError("unexpected retry decision input")
                    with relay.guard:
                        decision = relay.decide(body)
                        if relay.file is not None:
                            if decision.get("retry_allowed") is True and relay.file.locked:
                                relay.file.unlock()
                            relay.decisions.append(decision)
                    self.reply(decision)
                except (KeyError, TypeError, ValueError):
                    self.send_error(400)
                except (OSError, RuntimeError):
                    self.send_error(502)

        with ThreadingHTTPServer((control.ADDRESS, 0), Handler) as server:
            thread = Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                yield f"http://{control.ADDRESS}:{server.server_port}"
            finally:
                server.shutdown()
                thread.join()


def native_recovery(light, task, expected):
    evidence = {"file_read_recovered": True} if expected else None
    control.require(task.get("evolution") == evidence, f"Unexpected live recovery receipt for task #{task['id']}.")
    query = urlencode({"session": task["session_id"]})
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        history = light.request("/v1/chat/history?" + query)["runs"]
        for entry in history:
            if entry["id"] == task["id"]:
                control.require(entry.get("evolution") == evidence, "Durable chat receipt differs from the live task.")
                return
        time.sleep(0.10)
    raise RuntimeError(f"No persisted chat history for task #{task['id']}.")


def read_pair(light, relay, calibration, path):
    for enabled in (False, True):
        calibration["retry_allowed"] = enabled
        with ByteLock(path) as locked, relay.intercept(locked) as decisions:
            result = light.read_file(path.name)
            task = light.request(f"/v1/tasks/{result['id']}")
            control.require(result["tool_ok"] is enabled and len(decisions) == 1 and locked.locked is not enabled,
                            "Real baseline/treatment readings did not differ after the one retry decision.")
            native_recovery(light, task, enabled)


def measure(args, work, workspace, settings):
    # This disposable candidate evaluator is separate from the real Evolver release channel.
    calibration = {"retry_allowed": False, "release_id": secrets.token_hex(32)}
    relay = DecisionRelay(lambda _: calibration.copy())
    keys = [*daily.replay_ids("win-file-read-retry-baseline", 2, "training"),
            *daily.replay_ids("win-file-read-retry-holdout", 4, "holdout")]
    with relay.serve() as origin, patch.dict(os.environ, {"LIGHT_AGENT_EVOLVER_RETRY_URL": origin}):
        with running_native(args.light_agent, workspace, work / "evaluation-state", settings, None) as light:
            for key in keys:
                path = workspace / f"{key}.txt"
                path.write_text(CONTENTS + "\n", encoding="utf-8")
                read_pair(light, relay, calibration, path)
                daily.say("REPLAY", f"{key}: locked attempt failed; authorized same-handle retry recovered.")
    return keys


def wait_for_chat(light, excluded, limit):
    deadline = time.monotonic() + limit
    while time.monotonic() < deadline:
        for entry in light.request("/v1/tasks/journal?limit=100"):
            if (entry.get("input") == read_prompt(LOCKED_FILE) and entry.get("status") in FINISHED
                    and entry["id"] not in excluded):
                return light.request(f"/v1/tasks/{entry['id']}")
        time.sleep(0.15)
    raise RuntimeError(f"No completed desktop chat using {LOCKED_FILE} within {limit} seconds.")


def desktop_attempt(light, relay, workspace, *, recovered, interactive, excluded, deadline):
    with ByteLock(workspace / LOCKED_FILE) as locked, relay.intercept(locked) as decisions:
        stage = "AFTER" if recovered else "BEFORE"
        daily.say(stage, read_prompt(LOCKED_FILE))
        if interactive:
            task = wait_for_chat(light, excluded, deadline)
        else:
            result = light.read_file(LOCKED_FILE)
            task = light.request(f"/v1/tasks/{result['id']}")
        native_recovery(light, task, recovered)
        file_steps = [step for step in task["steps"] if step["tool"] == "file_read"]
        control.require(len(file_steps) == len(decisions) == 1 and bool(file_steps[0]["ok"]) is recovered
                        and decisions[0]["retry_allowed"] is recovered and locked.locked is not recovered,
                        "The desktop task did not observe the expected native lock and real retry decision.")
        control.require((CONTENTS in task.get("output", "")) is recovered, "Incorrect workspace file answer.")
        return {"task_id": task["id"], "file_read_ok": recovered, "retry_decision": decisions[0]}


def scheduled_config(seconds):
    local = dt.timezone(dt.timedelta(hours=8))
    now = dt.datetime.now(local)
    when = (now + dt.timedelta(seconds=seconds + 59)).replace(second=0, microsecond=0)
    if when.date() == now.date():
        return "Asia/Shanghai", when, local
    return "UTC", when.astimezone(dt.timezone.utc), local


def start(args, work, dsn):
    workspace = work / "workspace"
    workspace.mkdir()
    (workspace / LOCKED_FILE).write_text(CONTENTS + "\n", encoding="utf-8")
    with reserve_port() as desktop_port:
        light = NativeLightAgent(desktop_port.getsockname()[1], planner=None)
        binary = stage_desktop(args, work, desktop_port.getsockname()[1])
        with reserve_port() as evolution_port:
            control.PORT = evolution_port.getsockname()[1]
    token, operator = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    clean = {key: value for key, value in os.environ.items() if not key.upper().startswith(
        ("EVOLVER_", "EVOLUTION_", "LIGHT_AGENT_", "WEBVIEW2_", "PG", "COA_", "OPENAI_", "ANTHROPIC_", "LLM_"))
        and key.upper() != "DATABASE_URL"}
    with DesktopPlanner().serve() as settings:
        keys = measure(args, work, workspace, settings)
        zone, when, local = scheduled_config(95 if args.interactive else 25)
        go_env = {
            **clean, "DATABASE_URL": dsn, "EVOLVER_LISTEN": f"{control.ADDRESS}:{control.PORT}",
            "EVOLUTION_TZ": zone, "EVOLUTION_DAILY_AT": when.strftime("%H:%M"),
            "LIGHT_AGENT_URL": light.base_url, "LIGHT_AGENT_SOURCE": "desktop-retry-demo",
            "EVOLVER_AUTO_LOCAL_RETRY": "1", "EVOLVER_RELEASE_TOKEN": operator, "EVOLVER_EVIDENCE_TOKEN": token,
            "EVOLVER_RELEASE_SEED": base64.b64encode(secrets.token_bytes(32)).decode("ascii"),
        }
        if args.archive_dir:
            go_env["EVOLVER_DAILY_RECORD_DIR"] = str(args.archive_dir)
        live_relay = DecisionRelay(lambda query: control.fetch("POST", DECISION, body=query))
        with control.running_daemon(args.evolver, work, go_env), live_relay.serve(live=True) as origin:
            headers = {"Authorization": f"Bearer {token}"}
            control.fetch("POST", "/v1/evidence/traces", body={}, headers=headers, expected=400)
            for key in keys:
                body = {"id": key, "category": "tool", "operation": "file_read_retry",
                        "succeeded": False, "retry_succeeded": True}
                control.require(control.fetch("POST", "/v1/evidence/traces", body=body, headers=headers)["id"] == key,
                                "A measured file-lock pair did not receive a trusted evidence receipt.")
            env = {**clean, "LIGHT_AGENT_EVOLVER_STATUS_URL": origin, "LIGHT_AGENT_EVOLVER_RETRY_URL": origin}
            with running_desktop(binary, light, work, workspace, work / "profile", settings, env):
                daily.say("SCHEDULE", f"Daily timer at {when.astimezone(local):%H:%M} Beijing time.")
                initial = light.request(OVERVIEW)
                control.require(not initial["runtime_retry"]["active"], "Desktop started with a preloaded retry capability.")
                before_limit = max(1, int((when - dt.datetime.now(when.tzinfo)).total_seconds()) - 5)
                before = desktop_attempt(light, live_relay, workspace, recovered=False, interactive=args.interactive,
                                         excluded=set(), deadline=before_limit)
                run = daily.wait_daily(f"daily:{when.date().isoformat()}", operator)
                overview, release = wait_release(light, run, operator)
                daily.say("RELEASE", f"Verified signed release {release['id'][:12]} from daily run #{run['id']}.")
                after = desktop_attempt(light, live_relay, workspace, recovered=True, interactive=args.interactive,
                                        excluded={before["task_id"]}, deadline=120)
                control.require(after["retry_decision"]["release_id"] == release["id"], "Recovery used a different release.")
                report = {"status": "passed", "trigger": run["trigger"], "baseline": before, "recovered": after,
                          "signed_release": release, "rollout": overview["runtime_retry"]["rollout"]}
                if args.archive_dir:
                    report["daily_archive"] = daily.wait_archive(args.archive_dir, run)
                if args.report:
                    with args.report.open("x", encoding="utf-8") as output:
                        json.dump(report, output, ensure_ascii=False, indent=2)
                        output.write("\n")
                daily.say("PASS", "One signed real retry decision restored the native desktop read and its chat receipt.")
                time.sleep(args.show_seconds)


def wait_release(light, run, operator):
    deadline = time.monotonic() + 35
    while time.monotonic() < deadline:
        overview = light.request(OVERVIEW)
        runtime = overview["runtime_retry"]
        if runtime["active"]:
            rollout = runtime["rollout"]
            control.require(rollout["source"] == "automatic_daily" and rollout["run_id"] == run["id"]
                            and rollout["observed"] == rollout["recovered"] == 4,
                            "The running policy is missing its real automatic provenance or holdout result.")
            # This read validates the stored content address and Ed25519 signature in the registry.
            release = control.fetch("GET", "/v1/releases/active")
            events = control.fetch("GET", "/v1/releases/events", headers={"Authorization": f"Bearer {operator}"})
            control.require(release["manifest"]["run_id"] == run["id"] and release["manifest"]["max_retries"] == 1
                            and release["signature"] and events[0]["source"] == "automatic_daily"
                            and events[0]["next_release"] == release["id"], "Signed active release failed verification.")
            return overview, release
        time.sleep(0.2)
    raise RuntimeError("No automatic local conduct after the daily run.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--desktop-source", type=Path, required=True, help="Light Agent backend source directory")
    parser.add_argument("--light-agent", type=Path, required=True, help="built native Light Agent Windows CLI")
    parser.add_argument("--evolver", type=Path, required=True, help="built Evolver Windows control plane")
    parser.add_argument("--zig", default="zig")
    parser.add_argument("--psql", default="psql")
    parser.add_argument("--interactive", action="store_true", help="send the printed prompts in the isolated desktop UI")
    parser.add_argument("--show-seconds", type=int, default=15, help="how long to keep the completed desktop on screen")
    parser.add_argument("--archive-dir", type=Path, help="new directory for automatic daily timeline files")
    parser.add_argument("--report", type=Path, help="create a new JSON evidence report")
    args = parser.parse_args()
    control.require(os.name == "nt" and 1 <= args.show_seconds <= 180, "Use interactive Windows with WebView2.")
    for key in ("desktop_source", "light_agent", "evolver"):
        setattr(args, key, getattr(args, key).resolve(strict=True))
    if args.report:
        control.require(not args.report.exists(), "Choose a new path for the desktop report.")
    namespace = "evolver_desktop_retry_" + secrets.token_hex(6)
    dsn, sql_env = control.database(os.environ.get("EVOLVER_TEST_DATABASE_URL", ""), namespace)
    sql_env["PGCLIENTENCODING"] = "UTF8"
    if args.archive_dir:
        args.archive_dir = args.archive_dir.resolve()
        args.archive_dir.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(prefix="evolver-desktop-retry-", ignore_cleanup_errors=True) as directory:
        control.schema_command(args.psql, sql_env, f"CREATE SCHEMA {namespace}")
        try:
            start(args, Path(directory).resolve(), dsn)
        finally:
            control.schema_command(args.psql, sql_env, f"DROP SCHEMA {namespace} CASCADE")


if __name__ == "__main__":
    main()
