"""Disposable loopback control-plane and PostgreSQL helpers."""

import http.client
import json
import os
import subprocess
import sys
import time
from contextlib import contextmanager
from urllib.parse import parse_qs, unquote, urlencode, urlsplit, urlunsplit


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
