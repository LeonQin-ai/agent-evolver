import copy
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from evaluate import EvidenceError, GATES, digest, evaluate


def outcome(case_id, success, *, latency=100, tokens=10):
    return {
        "id": case_id,
        "evidence_id": f"measure-{case_id}",
        "success": success,
        "latency_ms": latency,
        "tokens": tokens,
        "cpu_ms": 5,
        "peak_memory_bytes": 100,
        "tool_calls": 2,
        "tool_errors": 0,
        "safety_violations": 0,
    }


def candidate(name, hash_char, rows):
    return {
        "id": name,
        "artifact_sha256": hash_char * 64,
        "gates": {
            gate: {"passed": True, "evidence_id": f"{name}-{gate}"}
            for gate in GATES
        },
        "cases": rows,
    }


class EvaluationTest(unittest.TestCase):
    def setUp(self):
        self.suite = {
            "schema": 1,
            "cases": [
                {"id": "existing", "group": "historical_success", "critical": True},
                {"id": "timeout", "group": "historical_failure", "critical": False},
                {"id": "unseen", "group": "novel", "critical": False},
            ],
            "policy": {
                "max_regression_bps": 0,
                "max_p95_latency_increase_bps": 0,
                "max_mean_tokens_increase_bps": 0,
            },
        }
        self.samples = {
            "schema": 1,
            "suite_sha256": digest(self.suite),
            "baseline": {
                "artifact_sha256": "0" * 64,
                "cases": [outcome("existing", True), outcome("timeout", False), outcome("unseen", False)],
            },
            "candidates": [
                candidate("recovery", "1", [outcome("existing", True), outcome("timeout", True), outcome("unseen", False)])
            ],
        }

    def test_eligibility_and_evidence(self):
        report = evaluate(self.suite, self.samples)
        result = report["candidates"][0]
        self.assertEqual(report["selected"], "recovery")
        self.assertEqual(report["samples_sha256"], digest(self.samples))
        self.assertEqual(result["metrics"]["success_bps"], 6666)
        self.assertEqual(result["metrics"]["latency_ms"], {"p50": 100, "p95": 100, "p99": 100})
        self.assertEqual(result["recovery_bps"], 10000)
        self.assertEqual(result["recovered_cases"], ["timeout"])
        self.assertEqual(result["cases"][1]["evidence_id"], "measure-timeout")

    def test_pareto_front_and_stable_ties(self):
        fast = [outcome("existing", True, latency=40), outcome("timeout", False, latency=90),
                outcome("unseen", False, latency=30)]
        recovery = self.samples["candidates"][0]["cases"]
        better = copy.deepcopy(recovery)
        better[0]["tokens"] -= 1
        self.samples["candidates"].extend([
            candidate("fast", "2", fast),
            candidate("efficient-b", "3", better),
            candidate("efficient-a", "4", better),
        ])
        report = evaluate(self.suite, self.samples)
        self.assertEqual(report["pareto_front"], ["efficient-a", "efficient-b", "fast"])
        self.assertEqual(report["selected"], "efficient-a")

    def test_failed_gate_regression_and_budgets_block_selection(self):
        change = self.samples["candidates"][0]
        change["gates"]["security"]["passed"] = False
        change["cases"][0].update(success=False, safety_violations=1, tokens=11, latency_ms=101)
        report = evaluate(self.suite, self.samples)
        self.assertIsNone(report["selected"])
        self.assertEqual(set(report["candidates"][0]["reasons"]), {
            "gate_failed:security",
            "critical_case_failed",
            "safety_violation_observed",
            "regression_budget_exceeded",
            "p95_latency_budget_exceeded",
            "mean_tokens_budget_exceeded",
        })

    def test_candidate_needs_positive_improvement(self):
        self.samples["candidates"][0]["cases"] = self.samples["baseline"]["cases"]
        report = evaluate(self.suite, self.samples)
        self.assertIsNone(report["selected"])
        self.assertIn("no_measurable_improvement", report["candidates"][0]["reasons"])

    def test_net_gain_reports_assumptions_and_measured_experiment_cost(self):
        self.suite["value_model"] = dict(suite_repetitions=10, success_value=30, latency_ms_cost=0,
                                         cpu_ms_cost=1, token_cost=2, sandbox_ms_cost=1)
        self.samples["suite_sha256"] = digest(self.suite)
        with self.assertRaisesRegex(EvidenceError, "measured sandbox duration"):
            evaluate(self.suite, self.samples)
        self.samples["sandbox_duration_ms"] = 40
        self.samples["candidates"][0]["cases"][0]["tokens"] -= 1
        gain = evaluate(self.suite, self.samples)["candidates"][0]["evolution_net_gain"]
        self.assertEqual(gain["paired_deltas"], dict(success=1, latency_ms=0, tokens=-1, cpu_ms=0))
        self.assertEqual(gain["projected_net_gain"], 280)

    def test_invalid_or_mismatched_evidence_fails_closed(self):
        mutations = {
            "digest": lambda value: value.update(suite_sha256="0" * 64),
            "missing case": lambda value: value["candidates"][0]["cases"].pop(),
            "duplicate case": lambda value: value["candidates"][0]["cases"][0].update(id="timeout"),
            "missing gate": lambda value: value["candidates"][0]["gates"].pop("build"),
            "integer instead of bool": lambda value: value["baseline"]["cases"][0].update(success=1),
            "baseline classification": lambda value: value["baseline"]["cases"][0].update(success=False),
            "negative metric": lambda value: value["baseline"]["cases"][0].update(tokens=-1),
            "duplicate artifact": lambda value: value["candidates"][0].update(artifact_sha256="0" * 64),
            "impossible tool counts": lambda value: value["baseline"]["cases"][0].update(tool_errors=5),
        }
        for name, mutate in mutations.items():
            with self.subTest(case=name):
                changed = copy.deepcopy(self.samples)
                mutate(changed)
                with self.assertRaises(EvidenceError):
                    evaluate(self.suite, changed)

    def test_cli_hash_and_fail_closed(self):
        script = Path(__file__).with_name("evaluate.py")
        with tempfile.TemporaryDirectory() as temp:
            suite_path = Path(temp, "trusted suite.json")
            samples_path = Path(temp, "independent evidence.json")
            suite_path.write_text(json.dumps(self.suite), encoding="utf-8")
            samples_path.write_text(json.dumps(self.samples), encoding="utf-8")
            base = [sys.executable, str(script), "--suite", str(suite_path)]
            hash_result = subprocess.check_output([*base, "--digest"], text=True)
            self.assertEqual(hash_result.strip(), self.samples["suite_sha256"])
            report = subprocess.check_output([*base, "--samples", str(samples_path)], text=True)
            self.assertEqual(json.loads(report)["selected"], "recovery")
            samples_path.write_text('{"schema":1,"schema":1}', encoding="utf-8")
            failed = subprocess.run([*base, "--samples", str(samples_path)], text=True, capture_output=True)
            self.assertEqual(failed.returncode, 2)
            self.assertEqual(failed.stdout, "")
            self.assertIn("duplicate JSON property", failed.stderr)


if __name__ == "__main__":
    unittest.main()
