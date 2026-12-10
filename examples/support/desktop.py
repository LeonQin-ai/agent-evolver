"""Stage and run the Windows WebView2 shell in an isolated profile."""

from contextlib import contextmanager
import json
import re
import secrets
import shutil
import socket
import subprocess
import time

from examples.support import control_plane as control
from examples.support.daily import say
from examples.support.light_agent import ScriptedPlanner, workspace_file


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
        say("DESKTOP", f"Native Windows window PID {process.pid}; local runtime {light.base_url}.")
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
