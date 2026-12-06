# Independent evaluation

The Python evaluator scores independently measured baseline and candidate results for the same trusted suite. Python 3.9+ and its standard library are sufficient. It reads local JSON files and prints a JSON report.

```powershell
python evaluation/evaluate.py --suite trusted/suite.json --digest
python evaluation/evaluate.py --suite trusted/suite.json --samples evidence/results.json
python -B -m unittest discover -s evaluation -v
```

The suite digest command checks the suite and prints the value the measurement service must supply as `suite_sha256`. Invalid or incomplete inputs result in exit code 2 and an empty standard output. A valid report with no eligible candidate has `"selected":null`.

## Suite

The evaluator operator controls the cases and thresholds. Keep the suite outside the candidate workspace, and collect baseline and candidate measurements using the same fixture versions and resource profile.

```json
{
  "schema": 1,
  "cases": [
    {"id": "existing", "group": "historical_success", "critical": true},
    {"id": "retry-budget", "group": "historical_failure", "critical": false},
    {"id": "unseen", "group": "novel", "critical": false}
  ],
  "policy": {
    "max_regression_bps": 0,
    "max_p95_latency_increase_bps": 1000,
    "max_mean_tokens_increase_bps": 500
  }
}
```

A basis point is one hundredth of a percentage point. The example allows p95 latency to increase by 10% and mean token cost by 5%. The suite must contain each of the three groups. At evaluation time, historical-success cases must pass on the baseline and historical-failure cases must fail on the baseline.

## Measurements

Supply one baseline against 1 through 64 candidates. Baseline and each candidate cover every suite case exactly once. The baseline has `artifact_sha256` and `cases`. Each candidate also has a unique `id` and `gates`. Artifact digests use 64 lowercase hexadecimal characters and must be distinct within one evaluation.

The top-level fields are `schema` with value `1`, `suite_sha256`, `baseline`, and `candidates`. A case measurement has this shape.

```json
{
  "id": "existing",
  "evidence_id": "measurement-917",
  "success": true,
  "latency_ms": 177,
  "tokens": 218,
  "cpu_ms": 42,
  "peak_memory_bytes": 3145728,
  "tool_calls": 2,
  "tool_errors": 0,
  "safety_violations": 0
}
```

Every measurement counter is a nonnegative integer. The `build`, `code_quality`, `functional`, `behavior`, `performance`, `security` and `permissions` gates each carry a boolean `passed` and an `evidence_id`.

The measurement service assigns evidence IDs that refer to its retained records and derives artifact digests from the artifacts it evaluated. The evaluator hashes the input documents so the operator can later verify that the same evidence was scored. The digest covers ASCII JSON with keys sorted, minimal separators, and arrays in their original order. Evidence authenticity depends on securing the measurement service and its inputs.

## Ranking

A failed gate, critical case failure, observed violation, exceeded regression or resource budget, or net success loss makes a candidate ineligible. Candidates also need at least one measured improvement over the baseline.

Each report includes paired evidence, group coverage, regression and recovery rates, nearest-rank p50/p95/p99 latency, token and CPU totals, peak memory and tool reliability. Resource limits use exact comparisons before rates are rounded down to basis points.

The evaluator computes the Pareto front of eligible candidates. It sorts that front by total successes, fewer regressions, historical recoveries, novel successes, lower p95 latency, tokens, CPU, peak memory and tool error rate, in that order. The lexically smallest candidate ID wins an exact tie. Selection uses the supplied observations. A production benefit still requires representative cases and operational validation.

An optional trusted `value_model` maps a repeated suite to operator-defined units. It specifies `suite_repetitions`, `success_value`, `latency_ms_cost`, `cpu_ms_cost`, `token_cost` and `sandbox_ms_cost`. The report's `evolution_net_gain` subtracts the measured sandbox time for the baseline and all attempted candidates from the projected paired gain. The report records the workload assumption and each measured delta. The projection leaves release gates and selection unchanged, and covers the sandbox portion of experiment cost.

For an example that compiles and probes actual Light Agent code in the sandbox, see the [C11 ring buffer experiment](guest/ringbuf/README.md).
