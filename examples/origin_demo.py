"""Smoke-test a staged, real Light Agent behind evolver-origin on loopback."""

import argparse
import hashlib
import json
import os
import signal
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path


def free_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


def wait_json(endpoint, process):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise RuntimeError(f"origin stopped with code {process.returncode}")
        try:
            with urllib.request.urlopen(endpoint, timeout=2) as response:
                return json.load(response)
        except (urllib.error.URLError, TimeoutError):
            time.sleep(0.15)
    raise RuntimeError(f"origin did not serve {endpoint}")


def stop(process):
    if process.poll() is not None:
        return
    try:
        process.send_signal(signal.CTRL_BREAK_EVENT if os.name == "nt" else signal.SIGTERM)
        process.wait(timeout=12)
    except (OSError, subprocess.TimeoutExpired):
        if os.name == "nt":
            subprocess.run(
                ["taskkill.exe", "/PID", str(process.pid), "/T", "/F"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=8, check=False,
            )
        else:
            os.killpg(process.pid, signal.SIGKILL)
        process.wait(timeout=8)


def smoke(origin, light_agent):
    front, backend = free_port(), free_port()
    while front == backend:
        backend = free_port()
    executable_sha = hashlib.sha256(light_agent.read_bytes()).hexdigest()
    fixture_source = hashlib.sha256(b"origin-smoke-fixture").hexdigest()
    with tempfile.TemporaryDirectory(prefix="evolver-origin-smoke-") as temporary:
        root = Path(temporary).resolve()
        config = root / "origin.json"
        config.write_text(json.dumps({
            "executable": str(light_agent),
            "executable_sha256": executable_sha,
            "source_artifact_sha256": fixture_source,
            "args": ["--state", str(root / "state"), "--workspace", str(root), "serve", str(backend)],
            "working_directory": str(root),
            "backend_url": f"http://127.0.0.1:{backend}",
            "backend_health_path": "/v1/routes",
            "listen": f"127.0.0.1:{front}",
        }), encoding="utf-8")
        env = os.environ.copy()
        for name in ("EVOLVER_ORIGIN_PROBE_TOKEN", "EVOLVER_ORIGIN_BACKEND_HEALTH_TOKEN"):
            env.pop(name, None)
        env["EVOLVER_ORIGIN_CONFIG"] = str(config)
        windows = os.name == "nt"
        process = subprocess.Popen(
            [str(origin)], env=env,
            creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if windows else 0,
            start_new_session=not windows,
        )
        try:
            url = f"http://127.0.0.1:{front}"
            readiness = wait_json(f"{url}/ready", process)
            if readiness != {
                "ready": True, "artifact_sha256": fixture_source, "executable_sha256": executable_sha,
            }:
                raise RuntimeError(f"unexpected readiness: {readiness!r}")
            routes = wait_json(f"{url}/v1/routes", process)
            if not isinstance(routes, list):
                raise RuntimeError(f"unexpected Light Agent routes: {routes!r}")
            print(json.dumps({"status": "passed", "ready": True, "proxied_light_agent_routes": True}))
        finally:
            stop(process)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--origin", required=True, type=Path)
    cli.add_argument("--light-agent", required=True, type=Path)
    args = cli.parse_args()
    smoke(args.origin.resolve(strict=True), args.light_agent.resolve(strict=True))


if __name__ == "__main__":
    main()
