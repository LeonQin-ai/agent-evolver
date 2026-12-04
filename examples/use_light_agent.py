"""Submit real file-reading chat tasks to a temporary native Light Agent."""

import argparse
import json
import os
from pathlib import Path, PurePosixPath
import secrets
import socket
import subprocess
import tempfile
import threading
import time
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlencode
from urllib.request import ProxyHandler, Request, build_opener


FINISHED = {"DONE", "FAILED", "CANCELLED", "TIMEOUT", "INTERRUPTED"}
MODEL_KEYS = {"llm.provider", "llm.model", "llm.api_key", "llm.base_url", "llm.timeout_ms"}


def workspace_file(name):
    p = PurePosixPath(name)
    if (not name or p.is_absolute() or ".." in p.parts or not p.parts or
            any(ord(c) < 32 or c in "\\:" for c in name)):
        raise ValueError("file must be an ordinary relative workspace path")
    return p.as_posix()


def read_prompt(relative_path):
    name = workspace_file(relative_path)
    return (f"Read the workspace file {json.dumps(name, ensure_ascii=False)} with file_read. "
            "Return its contents or report the read failure.")


class ScriptedPlanner:
    """Exercise the OpenAI-compatible tool protocol without a remote model."""

    def __init__(self):
        self.path = None
        self.calls = 0
        self.token = secrets.token_urlsafe(32)
        self.lock = threading.Lock()

    def prepare(self, path):
        with self.lock:
            self.path = path
            self.calls = 0

    def observation(self, messages):
        for message in reversed(messages):
            prompt = message.get("content")
            if message.get("role") != "user" or not isinstance(prompt, str):
                continue
            context, marker, state = prompt.rpartition("\n## Current execution state\n")
            if not marker or not state.splitlines():
                continue
            attempt = json.loads(state.splitlines()[0]).get("last_attempt") or {}
            if attempt.get("tool") != "file_read" or attempt.get("ok") != 1:
                return None
            # Recent C runtime versions include the actual tool output in
            # the continuation prompt. The marker follows the success receipt.
            _, found, content = context.partition("\n[file_read] ok\n[file_read] ")
            if found:
                before, _, _ = content.partition("\n\nContinue this SAME request from the observed tool results.")
                return before.rstrip("\r\n")
        return None

    def complete(self, messages):
        with self.lock:
            if self.path is None:
                raise ValueError("no local read task was prepared")
            self.calls += 1
            call_id = f"workspace-read-{self.calls}"
            if self.calls == 1:
                step, args = "file_read", {"path": self.path}
            else:
                result = self.observation(messages)
                step = "complete_task"
                args = {
                    "status": "blocked" if result is None else "complete",
                    "requires_tools": False,
                    "answer": (
                        f"I could not report {self.path}. The native task provided no successful file read receipt."
                        if result is None else f"File {self.path}:\n{result}"
                    ),
                }
        return {"choices": [{
            "message": {"role": "assistant", "content": "", "tool_calls": [{
                "id": call_id, "type": "function",
                "function": {"name": step, "arguments": json.dumps(args, ensure_ascii=False)},
            }]},
            "finish_reason": "tool_calls",
        }]}

    @contextmanager
    def serve(self):
        planner = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_args):
                pass

            def do_POST(self):
                if not self.path.endswith("/chat/completions"):
                    self.send_error(404)
                    return
                if self.headers.get("Authorization") != "Bearer " + planner.token:
                    self.send_error(401)
                    return
                try:
                    length = int(self.headers["Content-Length"])
                    if not 0 < length <= 2 * 1024 * 1024:
                        raise ValueError("invalid planner request size")
                    body = json.loads(self.rfile.read(length))
                    data = json.dumps(planner.complete(body["messages"]),
                                      ensure_ascii=False).encode("utf-8")
                except (KeyError, TypeError, ValueError):
                    self.send_error(400)
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield {
                "llm.provider": "openai", "llm.model": "local-read-planner",
                "llm.api_key": self.token, "llm.base_url": f"http://127.0.0.1:{server.server_port}",
                "llm.timeout_ms": 10000,
            }
        finally:
            server.shutdown()
            server.server_close()
            worker.join()


class NativeLightAgent:
    def __init__(self, port, planner):
        self.base_url = f"http://127.0.0.1:{port}"
        self.planner = planner
        self.opener = build_opener(ProxyHandler({}))
        self.task_lock = threading.Lock()

    def request(self, path, body=None):
        req = Request(self.base_url + path,
                      data=None if body is None else json.dumps(body, ensure_ascii=False).encode("utf-8"),
                      headers={"Content-Type": "application/json"})
        with self.opener.open(req, timeout=5) as response:
            return json.load(response)

    def read_file(self, relative_path, timeout=45):
        name = workspace_file(relative_path)
        with self.task_lock:
            if self.planner:
                self.planner.prepare(name)
            session = "native-read-" + secrets.token_hex(10)
            submitted = self.request("/v1/chat", {
                "session": session,
                "message": read_prompt(name),
                "stream": False,
                "permission_mode": "auto",
            })
            task_id = submitted["id"]
            deadline = time.monotonic() + timeout
            while time.monotonic() < deadline:
                task = self.request(f"/v1/tasks/{task_id}")
                if task["status"] in FINISHED:
                    break
                time.sleep(0.08)
            else:
                raise TimeoutError(f"native Light Agent task {task_id} did not finish")
            steps = task.get("steps", [])
            reads = [step for step in steps if step.get("tool") == "file_read"]
            if not reads or any(
                type(step.get("ok")) not in (bool, int) or step["ok"] not in (0, 1) for step in reads
            ):
                raise RuntimeError(f"native task {task_id} did not report a file_read outcome")
            query = urlencode({"task_id": task_id})
            while True:
                history = self.request("/v1/trace/history?" + query)
                if history:
                    break
                if time.monotonic() >= deadline:
                    raise TimeoutError(f"native Light Agent task {task_id} has no persisted trace")
                time.sleep(0.08)
            return {
                "id": task_id, "status": task["status"], "session": session, "path": name,
                "tool_ok": any(step["ok"] for step in reads), "steps": steps, "trace_history": history,
                "output": task.get("output"), "planner": "scripted-local" if self.planner else "configured-model",
            }


@contextmanager
def running_native(binary, workspace, state, settings, planner):
    state.mkdir(parents=True, exist_ok=True)
    config = state / "light-agent.json"
    descriptor = os.open(config, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as fd:
            json.dump({**settings, "http.bind": "127.0.0.1", "reasoning.max_rounds": 8}, fd)
        with socket.socket() as reservation:
            reservation.bind(("127.0.0.1", 0))
            port = reservation.getsockname()[1]
        client = NativeLightAgent(port, planner)
        # Keep unrelated provider credentials out of the native fixture.
        inherited = {k: v for k, v in os.environ.items()
                     if not k.upper().startswith(("COA_", "OPENAI_", "ANTHROPIC_", "LLM_"))}
        with (state / "runtime.log").open("wb") as log:
            process = subprocess.Popen(
                [str(binary), "--state", str(state), "--workspace", str(workspace), "serve", str(port)],
                cwd=workspace, stdout=log, stderr=log, env={**inherited, "COA_TOOL_PROTOCOL": "native"},
                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
            )
        try:
            deadline = time.monotonic() + 15
            while time.monotonic() < deadline and process.poll() is None:
                try:
                    client.request("/v1/scheduler")
                except (OSError, ValueError):
                    time.sleep(0.08)
                else:
                    break
            else:
                raise RuntimeError(f"native Light Agent did not start; inspect {state / 'runtime.log'}")
            yield client
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)
    finally:
        config.unlink(missing_ok=True)


@contextmanager
def native_agent(binary, workspace, state, model_config=None):
    """Start the real CLI server against a local planner or explicit model config."""
    binary = Path(binary).resolve(strict=True)
    workspace = Path(workspace).resolve(strict=True)
    state = Path(state).resolve()
    if not binary.is_file() or not workspace.is_dir() or state == workspace:
        raise ValueError("provide a native executable, workspace, and separate state directory")
    if model_config is None:
        planner = ScriptedPlanner()
        with planner.serve() as settings:
            with running_native(binary, workspace, state, settings, planner) as client:
                yield client
    else:
        settings = json.loads(Path(model_config).read_text(encoding="utf-8-sig"))
        if not isinstance(settings, dict) or not settings.get("llm.provider") or not settings.get("llm.model"):
            raise ValueError("explicit model config must declare llm.provider and llm.model")
        with running_native(binary, workspace, state, {k: settings[k] for k in MODEL_KEYS if k in settings},
                            None) as client:
            yield client


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path, help="built native Light Agent CLI")
    parser.add_argument("--workspace", required=True, type=Path, help="workspace to read from")
    parser.add_argument("--file", required=True, help="relative path in the workspace")
    parser.add_argument("--model-config", type=Path, help="optional user-selected Light Agent model configuration")
    options = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="light-agent-native-demo-") as state:
        with native_agent(options.binary, options.workspace, state, options.model_config) as client:
            print(json.dumps(client.read_file(options.file), ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
