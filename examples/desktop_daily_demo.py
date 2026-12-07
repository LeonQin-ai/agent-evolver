#!/usr/bin/env python3
"""Run the real Windows Light Agent desktop through one scheduled evolution."""

import argparse
from contextlib import contextmanager
import datetime as dt
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import socket
import subprocess
import tempfile
import time

import daily_usage_demo as daily
import strategy_demo as control
from use_light_agent import NativeLightAgent, ScriptedPlanner, read_prompt, workspace_file


REQUEST = re.compile(r'^Read the workspace file ("(?:[^"\\]|\\.)+") with file_read\. '
                     r'Return its contents or report the read failure\.$', re.MULTILINE)


class DesktopPlanner(ScriptedPlanner):
    """Interpret one test prompt shape from each real desktop or API request."""

    def complete(self, messages):
        prompt = next((message.get("content") for message in reversed(messages)
                       if message.get("role") == "user" and isinstance(message.get("content"), str)), "")
        current = prompt.rsplit("## Current request\n", 1)[-1]
        match = REQUEST.search(current)
        if match is None:
            return {"choices": [{"message": {"role": "assistant", "content": "Workspace file demo"},
                                 "finish_reason": "stop"}]}
        relative_path = workspace_file(json.loads(match[1]))
        if "\n## Current execution state\n" not in current:
            tool, args = "file_read", {"path": relative_path}
        else:
            contents = self.observation(messages)
            tool, args = "complete_task", {
                "requires_tools": False,
                "status": "blocked" if contents is None else "complete",
                "answer": f"File {relative_path} is not available." if contents is None else contents,
            }
        return {"choices": [{"message": {"role": "assistant", "content": "", "tool_calls": [{
            "id": secrets.token_hex(10), "type": "function",
            "function": {"name": tool, "arguments": json.dumps(args, ensure_ascii=False)},
        }]}, "finish_reason": "tool_calls"}]}


@contextmanager
def reserve_port():
    with socket.socket() as listener:
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
        listener.bind((control.ADDRESS, 0))
        yield listener


def stage_desktop(args, work, port):
    """Stage the normal shell with a distinct port/title and a private binary pair."""
    backend = args.desktop_source
    source = (backend / "tools" / "desktop.cc").read_text(encoding="utf-8")
    default_port = "static const int kPort = 18300;"
    window_title = 'CreateWindowA("light-agent", "light-agent",'
    control.require(source.count(default_port) == source.count(window_title) == 1,
                    "The desktop source changed; review how it binds its port and title before recording.")
    source = source.replace(default_port, f"static const int kPort = {port};").replace(
        window_title, 'CreateWindowA("light-agent", "Light Agent - Evolution Demo",')
    source_file = work / "desktop.cc"
    source_file.write_text(source, encoding="utf-8")
    binary = work / "light-agent-evolution-demo.exe"
    subprocess.run([
        args.zig, "c++", "-std=c++17", "-O1", "-Wno-nullability-completeness",
        "-I", str(backend / "third_party" / "webview"), "-o", str(binary), str(source_file),
        "-Wl,--subsystem=windows", "-lole32", "-loleaut32", "-luuid", "-lshlwapi", "-luser32",
        "-lgdi32", "-lws2_32", "-lshell32", "-lversion", "-ladvapi32", "-lwindowscodecs",
    ], check=True, timeout=180, creationflags=control.CREATION_FLAGS)
    shutil.copyfile(args.light_agent, work / "light-agent.exe")
    for name in ("light-agent-logo.ico", "light-agent-pet.png", "light-agent-pet-thinking.png"):
        for folder in (backend, backend / "assets", backend / "tools"):
            asset = folder / name
            if asset.is_file():
                shutil.copyfile(asset, work / name)
                break
    return binary


@contextmanager
def running_desktop(binary, light, work, workspace, profile, settings, env, preserve_model=False):
    state = work / "state"
    state.mkdir()
    # A random model name identifies the runtime that owns the port.
    model = settings["llm.model"] if preserve_model else f"local-desktop-read-{secrets.token_hex(8)}"
    config = {**settings, "llm.model": model, "http.bind": control.ADDRESS, "workspace": str(workspace),
              "reasoning.max_rounds": 8}
    (state / "light-agent.json").write_text(json.dumps(config), encoding="utf-8")
    profile.mkdir()
    private_home = {key: str(profile) for key in ("APPDATA", "LOCALAPPDATA", "HOME", "USERPROFILE")}
    process = subprocess.Popen([str(binary)], cwd=work,
                               env={**env, **private_home, "COA_TOOL_PROTOCOL": "native"})
    try:
        deadline = time.monotonic() + 35
        while process.poll() is None and time.monotonic() < deadline:
            try:
                routes = light.request("/v1/routes")
            except (OSError, ValueError):
                time.sleep(0.15)
                continue
            control.require(model in json.dumps(routes), "The desktop port belongs to another Light Agent.")
            break
        else:
            raise RuntimeError("The isolated Windows desktop runtime did not become available.")
        daily.say("DESKTOP", f"Native Windows window PID {process.pid}; local runtime {light.base_url}.")
        yield process
    finally:
        # Let the real shell close its owned server and WebView2 cleanly.
        if process.poll() is None:
            subprocess.run(["taskkill", "/pid", str(process.pid)], check=False,
                           capture_output=True, timeout=10, creationflags=control.CREATION_FLAGS)
            try:
                process.wait(timeout=8)
            except subprocess.TimeoutExpired:
                subprocess.run(["taskkill", "/pid", str(process.pid), "/t", "/f"], check=True,
                               capture_output=True, timeout=10, creationflags=control.CREATION_FLAGS)
                process.wait(timeout=8)


def start(args, work, database_url):
    workspace = work / "workspace"
    workspace.mkdir()
    (workspace / "before.txt").write_text("发布准备：核对工作区里的验收清单。\n", encoding="utf-8")
    (workspace / "after.txt").write_text("验收清单：桌面已连接，仍可读取当天工作区文件。\n", encoding="utf-8")
    with reserve_port() as desktop_port:
        light = NativeLightAgent(desktop_port.getsockname()[1], planner=None)
        binary = stage_desktop(args, work, desktop_port.getsockname()[1])
        with reserve_port() as evolution_port:
            control.PORT = evolution_port.getsockname()[1]
    token, operator = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
    env = {key: value for key, value in os.environ.items() if not key.upper().startswith(
        ("EVOLVER_", "EVOLUTION_", "LIGHT_AGENT_", "WEBVIEW2_", "PG", "COA_", "OPENAI_", "ANTHROPIC_", "LLM_"))
        and key.upper() != "DATABASE_URL"}
    evolver_url = f"http://{control.ADDRESS}:{control.PORT}"
    beijing = dt.timezone(dt.timedelta(hours=8))
    base = dt.datetime.now(beijing)
    schedule = (base + dt.timedelta(seconds=args.lead_seconds + 59)).replace(second=0, microsecond=0)
    zone = "Asia/Shanghai"
    if schedule.date() != base.date():
        # A next-day clock reading would already be overdue on the startup date.
        schedule = schedule.astimezone(dt.timezone.utc)
        zone = "UTC"
    date = f"daily:{schedule.date().isoformat()}"
    go_env = {
        **env, "DATABASE_URL": database_url, "EVOLVER_LISTEN": f"{control.ADDRESS}:{control.PORT}",
        "EVOLUTION_TZ": zone, "EVOLUTION_DAILY_AT": schedule.strftime("%H:%M"),
        "LIGHT_AGENT_URL": light.base_url, "LIGHT_AGENT_SOURCE": "desktop-daily-demo",
        "EVOLVER_RELEASE_TOKEN": operator, "EVOLVER_EVIDENCE_TOKEN": token,
    }
    if args.archive_dir:
        go_env["EVOLVER_DAILY_RECORD_DIR"] = str(args.archive_dir)
    desktop_env = {**env, "LIGHT_AGENT_EVOLVER_STATUS_URL": evolver_url}
    planner = DesktopPlanner()
    with planner.serve() as settings, control.running_daemon(args.evolver, work, go_env):
        control.fetch("POST", "/v1/evidence/traces", body={},
                      headers={"Authorization": f"Bearer {token}"}, expected=400)
        with running_desktop(binary, light, work, workspace, work / "profile", settings, desktop_env):
            daily.say("SCHEDULE", f"Daily timer at {schedule.astimezone(beijing):%H:%M} Beijing time.")
            daily.say("CHAT", f"Before: {read_prompt('before.txt')}")
            before = light.request("/v1/evolution/overview")
            control.require(before["connection"] == "connected" and before["strategy"]["revision"] == 0
                            and before["latest_daily"] is None, "Expected a fresh connected desktop strategy.")
            daily.collect_pairs(light, workspace, token)
            run = daily.wait_daily(date, operator)
            report = daily.show_results(run)
            after = light.request("/v1/evolution/overview")
            control.require(after["connection"] == "connected" and after["strategy"]["revision"] == run["id"]
                            and after["strategy"]["min_failures"] == report["min_failures"]
                            and after["latest_daily"]["id"] == run["id"] and after["latest_daily"]["outcome"] == "promoted"
                            and after["last_change"]["audit_samples"] == report["audited"],
                            "The native desktop overview did not report the verified daily promotion.")
            report["desktop_overview_before"], report["desktop_overview_after"] = before, after
            if args.archive_dir:
                report["daily_archive"] = daily.wait_archive(args.archive_dir, run)
            if args.report:
                with args.report.open("x", encoding="utf-8") as destination:
                    json.dump(report, destination, ensure_ascii=False, indent=2)
                    destination.write("\n")
            daily.say("CHAT", f"After: {read_prompt('after.txt')}")
            daily.say("PASS", "The actual desktop runtime exposed a new daily evolution result.")
            time.sleep(args.show_seconds)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--desktop-source", type=Path, required=True, help="Light Agent backend source directory")
    parser.add_argument("--light-agent", type=Path, required=True, help="built native Light Agent Windows CLI")
    parser.add_argument("--evolver", type=Path, required=True, help="built Evolver Windows control plane")
    parser.add_argument("--zig", default="zig")
    parser.add_argument("--psql", default="psql")
    parser.add_argument("--lead-seconds", type=int, default=65, help="minimum lead to the next daily time slot (30-90)")
    parser.add_argument("--show-seconds", type=int, default=50, help="seconds the desktop remains open after validation")
    parser.add_argument("--archive-dir", type=Path, help="new directory for automatic daily timeline files")
    parser.add_argument("--report", type=Path)
    args = parser.parse_args()
    control.require(os.name == "nt", "Use Windows with a WebView2 runtime and an interactive desktop.")
    control.require(30 <= args.lead_seconds <= 90 and 1 <= args.show_seconds <= 180, "Invalid timing arguments.")
    for key in ("desktop_source", "light_agent", "evolver"):
        setattr(args, key, getattr(args, key).resolve(strict=True))
    if args.report:
        control.require(not args.report.exists(), "Choose a new path for the desktop report.")
    namespace = "evolver_desktop_demo_" + secrets.token_hex(6)
    database_url, sql_env = control.database(os.environ.get("EVOLVER_TEST_DATABASE_URL", ""), namespace)
    sql_env["PGCLIENTENCODING"] = "UTF8"
    if args.archive_dir:
        args.archive_dir = args.archive_dir.resolve()
        args.archive_dir.mkdir(mode=0o700)
    # WebView2 may briefly hold profile file handles after its host closes.
    with tempfile.TemporaryDirectory(prefix="evolver-desktop-", ignore_cleanup_errors=True) as directory:
        control.schema_command(args.psql, sql_env, f"CREATE SCHEMA {namespace}")
        try:
            start(args, Path(directory).resolve(), database_url)
        finally:
            control.schema_command(args.psql, sql_env, f"DROP SCHEMA {namespace} CASCADE")


if __name__ == "__main__":
    main()
