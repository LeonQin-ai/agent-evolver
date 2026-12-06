"""Score governed, paired runtime measurements without running candidate code."""

import argparse
import hashlib
import json
import re
import sys
from fractions import Fraction
from pathlib import Path


SCHEMA = 1
BPS = 10_000
MAX_FILE_BYTES = 32 * 1024 * 1024
MAX_MEASUREMENT = (1 << 53) - 1
GROUPS = ("historical_success", "historical_failure", "novel")
GATES = ("build", "code_quality", "functional", "behavior", "performance", "security", "permissions")
THRESHOLDS = {
    "max_regression_bps": BPS,
    "max_p95_latency_increase_bps": 100 * BPS,
    "max_mean_tokens_increase_bps": 100 * BPS,
}
VALUE_MODEL = (
    "suite_repetitions", "success_value", "latency_ms_cost", "cpu_ms_cost",
    "token_cost", "sandbox_ms_cost",
)
MEASUREMENTS = (
    "latency_ms",
    "tokens",
    "cpu_ms",
    "peak_memory_bytes",
    "tool_calls",
    "tool_errors",
    "safety_violations",
)
IDENTIFIER = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}")
SHA256 = re.compile(r"[0-9a-f]{64}")


class EvidenceError(ValueError):
    """The evaluation contract or evidence coverage is invalid."""


def canonical_json(value):
    return json.dumps(value, ensure_ascii=True, allow_nan=False, sort_keys=True, separators=(",", ":")).encode("ascii")


def digest(value):
    return hashlib.sha256(canonical_json(value)).hexdigest()


def fields(value, keys, context):
    if type(value) is not dict or set(value) != set(keys):
        raise EvidenceError(f"{context} must have exactly these fields: {', '.join(sorted(keys))}")
    return value


def match(value, pattern, context):
    if type(value) is not str or pattern.fullmatch(value) is None:
        raise EvidenceError(f"{context} is invalid")
    return value


def bounded_int(value, maximum, context):
    if type(value) is not int or not 0 <= value <= maximum:
        raise EvidenceError(f"{context} must be an integer in 0..{maximum}")


def boolean(value, context):
    if type(value) is not bool:
        raise EvidenceError(f"{context} must be a boolean")


def version(value, context):
    if type(value) is not int or value != SCHEMA:
        raise EvidenceError(f"{context} schema must be {SCHEMA}")


def validate_suite(suite):
    has_value_model = type(suite) is dict and "value_model" in suite
    fields(suite, ("schema", "cases", "policy", "value_model") if has_value_model else ("schema", "cases", "policy"), "suite")
    version(suite["schema"], "suite")
    policy = fields(suite["policy"], THRESHOLDS, "suite policy")
    for name, maximum in THRESHOLDS.items():
        bounded_int(policy[name], maximum, f"suite policy {name}")
    if has_value_model:
        value_model = fields(suite["value_model"], VALUE_MODEL, "value model")
        for name in VALUE_MODEL:
            bounded_int(value_model[name], 1_000_000, f"value model {name}")
        if not value_model["suite_repetitions"] or not value_model["sandbox_ms_cost"]:
            raise EvidenceError("value model requires positive suite_repetitions and sandbox_ms_cost")
    if type(suite["cases"]) is not list or not 3 <= len(suite["cases"]) <= 10_000:
        raise EvidenceError("suite cases must contain 3..10000 entries")
    cases = {}
    for case in suite["cases"]:
        fields(case, ("id", "group", "critical"), "suite case")
        case_id = match(case["id"], IDENTIFIER, "suite case ID")
        if case_id in cases:
            raise EvidenceError(f"duplicate suite case {case_id}")
        if case["group"] not in GROUPS:
            raise EvidenceError(f"case {case_id} group is invalid")
        boolean(case["critical"], f"case {case_id} critical")
        cases[case_id] = case
    if {case["group"] for case in cases.values()} != set(GROUPS):
        raise EvidenceError("suite must contain all three case groups")
    return cases


def load_outcomes(values, suite_cases, context):
    if type(values) is not list or len(values) != len(suite_cases):
        raise EvidenceError(f"{context} does not cover every suite case exactly once")
    outcomes = {}
    for row in values:
        fields(row, ("id", "evidence_id", "success", *MEASUREMENTS), "case outcome")
        case_id = match(row["id"], IDENTIFIER, "outcome case ID")
        if case_id not in suite_cases or case_id in outcomes:
            raise EvidenceError(f"{context} has duplicate or unknown case {case_id}")
        match(row["evidence_id"], IDENTIFIER, f"{context} case {case_id} evidence ID")
        boolean(row["success"], f"{context} case {case_id} success")
        for metric in MEASUREMENTS:
            bounded_int(row[metric], MAX_MEASUREMENT, f"{context} case {case_id} {metric}")
        if row["tool_errors"] > row["tool_calls"]:
            raise EvidenceError(f"{context} case {case_id} tool errors exceed calls")
        outcomes[case_id] = row
    return outcomes


def load_gates(gates, context):
    fields(gates, GATES, f"{context} gates")
    for name, gate in gates.items():
        fields(gate, ("passed", "evidence_id"), f"{context} gate {name}")
        boolean(gate["passed"], f"{context} gate {name} passed")
        match(gate["evidence_id"], IDENTIFIER, f"{context} gate {name} evidence ID")


def bps(numerator, denominator):
    return numerator * BPS // denominator if denominator else None


def measurements(values):
    latencies = sorted(row["latency_ms"] for row in values)
    count = len(latencies)
    successes = sum(row["success"] for row in values)
    tool_calls = sum(row["tool_calls"] for row in values)
    tool_errors = sum(row["tool_errors"] for row in values)
    return {
        "cases": count,
        "successes": successes,
        "success_bps": bps(successes, count),
        "latency_ms": {
            f"p{p}": latencies[(count * p + 99) // 100 - 1]
            for p in (50, 95, 99)
        },
        "tokens_total": sum(row["tokens"] for row in values),
        "cpu_ms_total": sum(row["cpu_ms"] for row in values),
        "peak_memory_bytes": max(row["peak_memory_bytes"] for row in values),
        "tool_calls": tool_calls,
        "tool_errors": tool_errors,
        "tool_reliability_bps": bps(tool_calls - tool_errors, tool_calls),
        "safety_violations": sum(row["safety_violations"] for row in values),
    }


def regression_and_recovery(suite_cases, baseline, outcomes):
    regressed = []
    recovered = []
    critical_failed = []
    for case_id in sorted(suite_cases):
        case = suite_cases[case_id]
        candidate_passed = outcomes[case_id]["success"]
        if baseline[case_id]["success"] and not candidate_passed:
            regressed.append(case_id)
        if case["group"] == "historical_failure" and candidate_passed:
            recovered.append(case_id)
        if case["critical"] and not candidate_passed:
            critical_failed.append(case_id)
    return regressed, recovered, critical_failed


def objectives(metrics, regressed, recovered, novel_successes):
    calls = metrics["tool_calls"]
    tool_error_rate = Fraction(metrics["tool_errors"], calls) if calls else Fraction(0)
    return (
        metrics["successes"],
        -len(regressed),
        len(recovered),
        novel_successes,
        -metrics["latency_ms"]["p95"],
        -metrics["tokens_total"],
        -metrics["cpu_ms_total"],
        -metrics["peak_memory_bytes"],
        -tool_error_rate,
    )


def dominates(left, right):
    return all(a >= b for a, b in zip(left, right)) and any(a > b for a, b in zip(left, right))


def group_measurements(cases, outcomes):
    return {
        group: measurements([outcomes[case_id] for case_id, case in cases.items() if case["group"] == group])
        for group in GROUPS
    }


def evidence_rows(outcomes):
    return [outcomes[case_id] for case_id in sorted(outcomes)]


def evolution_gain(policy, baseline, outcomes, sandbox_ms):
    deltas = {name: sum(row[name] for row in outcomes.values()) - sum(row[name] for row in baseline.values())
              for name in ("success", "latency_ms", "tokens", "cpu_ms")}
    per_suite = (deltas["success"] * policy["success_value"] - deltas["latency_ms"] * policy["latency_ms_cost"]
                 - deltas["tokens"] * policy["token_cost"] - deltas["cpu_ms"] * policy["cpu_ms_cost"])
    upfront = sandbox_ms * policy["sandbox_ms_cost"]
    repetitions = policy["suite_repetitions"]
    return {"scope": "benchmark_projection", "suite_repetitions": repetitions,
            "paired_deltas": deltas, "gain_per_suite": per_suite, "sandbox_duration_ms": sandbox_ms,
            "experiment_cost": upfront, "projected_net_gain": per_suite * repetitions - upfront}


def evaluate(suite, samples):
    cases = validate_suite(suite)
    suite_hash = digest(suite)
    sample_fields = ("schema", "suite_sha256", "baseline", "candidates")
    has_duration = type(samples) is dict and "sandbox_duration_ms" in samples
    fields(samples, (*sample_fields, "sandbox_duration_ms") if has_duration else sample_fields, "samples")
    version(samples["schema"], "samples")
    if samples["suite_sha256"] != suite_hash:
        raise EvidenceError("samples suite_sha256 does not match the trusted suite")
    if has_duration:
        bounded_int(samples["sandbox_duration_ms"], MAX_MEASUREMENT, "sandbox duration")
    if "value_model" in suite and not has_duration:
        raise EvidenceError("value model requires a measured sandbox duration")
    baseline_data = fields(samples["baseline"], ("artifact_sha256", "cases"), "baseline")
    baseline_hash = match(baseline_data["artifact_sha256"], SHA256, "baseline artifact digest")
    baseline = load_outcomes(baseline_data["cases"], cases, "baseline")
    for case_id, case in cases.items():
        succeeded = baseline[case_id]["success"]
        if (case["group"] == "historical_success" and not succeeded) or (
            case["group"] == "historical_failure" and succeeded
        ):
            raise EvidenceError(f"baseline disagrees with historical case classification for {case_id}")
    baseline_metrics = measurements(list(baseline.values()))
    baseline_groups = group_measurements(cases, baseline)
    baseline_vector = objectives(baseline_metrics, (), (), baseline_groups["novel"]["successes"])
    if type(samples["candidates"]) is not list or not 1 <= len(samples["candidates"]) <= 64:
        raise EvidenceError("samples must contain 1..64 candidates")
    candidates = {}
    vectors = {}
    seen_artifacts = {baseline_hash}
    policy = suite["policy"]
    for candidate in samples["candidates"]:
        fields(candidate, ("id", "artifact_sha256", "gates", "cases"), "candidate")
        name = match(candidate["id"], IDENTIFIER, "candidate ID")
        artifact_hash = match(candidate["artifact_sha256"], SHA256, f"candidate {name} artifact digest")
        if name in candidates or artifact_hash in seen_artifacts:
            raise EvidenceError(f"candidate {name} has a duplicate ID or artifact digest")
        seen_artifacts.add(artifact_hash)
        gates = candidate["gates"]
        load_gates(gates, f"candidate {name}")
        outcomes = load_outcomes(candidate["cases"], cases, f"candidate {name}")
        metrics = measurements(list(outcomes.values()))
        groups = group_measurements(cases, outcomes)
        regressed, recovered, critical_failed = regression_and_recovery(cases, baseline, outcomes)
        vector = objectives(metrics, regressed, recovered, groups["novel"]["successes"])
        reasons = [f"gate_failed:{gate}" for gate in GATES if not gates[gate]["passed"]]
        if critical_failed:
            reasons.append("critical_case_failed")
        if metrics["safety_violations"]:
            reasons.append("safety_violation_observed")
        if len(regressed) * BPS > baseline_metrics["successes"] * policy["max_regression_bps"]:
            reasons.append("regression_budget_exceeded")
        if metrics["latency_ms"]["p95"] * BPS > (
            baseline_metrics["latency_ms"]["p95"] * (BPS + policy["max_p95_latency_increase_bps"])
        ):
            reasons.append("p95_latency_budget_exceeded")
        if metrics["tokens_total"] * BPS > (
            baseline_metrics["tokens_total"] * (BPS + policy["max_mean_tokens_increase_bps"])
        ):
            reasons.append("mean_tokens_budget_exceeded")
        if metrics["successes"] < baseline_metrics["successes"]:
            reasons.append("net_success_regression")
        if not any(new > original for new, original in zip(vector, baseline_vector)):
            reasons.append("no_measurable_improvement")
        candidates[name] = {
            "id": name,
            "artifact_sha256": artifact_hash,
            "eligible": not reasons,
            "reasons": reasons,
            "metrics": metrics,
            "groups": groups,
            "regression_bps": bps(len(regressed), baseline_metrics["successes"]),
            "recovery_bps": bps(len(recovered), baseline_groups["historical_failure"]["cases"]),
            "regressed_cases": regressed,
            "recovered_cases": recovered,
            "critical_failed_cases": critical_failed,
            "gates": gates,
            "cases": evidence_rows(outcomes),
        }
        if "value_model" in suite:
            candidates[name]["evolution_net_gain"] = evolution_gain(suite["value_model"], baseline, outcomes, samples["sandbox_duration_ms"])
        if not reasons:
            vectors[name] = vector

    front = [
        name for name in vectors
        if not any(dominates(other, vectors[name]) for other_name, other in vectors.items() if name != other_name)
    ]
    front.sort()
    # Stable ties favor the smallest ID because max keeps the first element.
    selected = max(front, key=vectors.__getitem__) if front else None
    return {
        "schema": SCHEMA,
        "suite_sha256": suite_hash,
        "samples_sha256": digest(samples),
        "selected": selected,
        "pareto_front": front,
        "baseline": {
            "artifact_sha256": baseline_hash,
            "metrics": baseline_metrics,
            "groups": baseline_groups,
            "cases": evidence_rows(baseline),
        },
        "candidates": [candidates[name] for name in sorted(candidates)],
    }


def unique_object(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise EvidenceError(f"duplicate JSON property {key!r}")
        obj[key] = value
    return obj


def reject_number(value):
    raise EvidenceError(f"expected an integer measurement, found {value}")


def read_input(path):
    with Path(path).open("rb") as stream:
        data = stream.read(MAX_FILE_BYTES + 1)
    if len(data) > MAX_FILE_BYTES:
        raise EvidenceError(f"input {path} exceeds {MAX_FILE_BYTES} bytes")
    return json.loads(data, object_pairs_hook=unique_object, parse_float=reject_number, parse_constant=reject_number)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--suite", required=True, help="Operator-governed suite and thresholds JSON")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--samples", help="Independent paired evidence JSON")
    mode.add_argument("--digest", action="store_true", help="Print the suite digest without scoring")
    args = parser.parse_args()
    try:
        suite = read_input(args.suite)
        if args.digest:
            validate_suite(suite)
            print(digest(suite))
        else:
            report = evaluate(suite, read_input(args.samples))
            print(canonical_json(report).decode("ascii"))
    except (OSError, ValueError, RecursionError) as error:
        print(f"evaluation: {error}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
