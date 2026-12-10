"""Shared native evidence fixtures and daily run checks."""

from concurrent.futures import ThreadPoolExecutor
import datetime as dt
import hashlib
import json
import time

from examples.support import control_plane as control
from examples.support.light_agent import read_prompt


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
