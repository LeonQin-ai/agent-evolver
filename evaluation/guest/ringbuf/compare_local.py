"""Compare a fixed API proposal on a trusted local checkout. Never run untrusted patches here."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


HERE = Path(__file__).resolve().parent


def build_and_test(cc, root, work, name, source, cases):
    src = work / (name + ".c")
    src.write_text(source, encoding="utf-8")
    exe = work / (name + (".exe" if os.name == "nt" else ""))
    subprocess.run([*cc, "-std=c11", "-O2", "-Wall", "-Wextra", "-Werror",
                    "-I", root / "backend/include", src, HERE / "probe.c", "-o", exe],
                   cwd=work, check=True, timeout=180)
    print(f"  {name:12} compiled and linked")
    results = {}
    for case in cases:
        run = subprocess.run([exe, case], cwd=work, capture_output=True, text=True, timeout=20)
        outcome = (run.returncode, run.stdout.strip())
        if outcome not in {(0, "ringbuf-probe:pass"), (1, "ringbuf-probe:fail")}:
            raise RuntimeError(f"Unexpected probe result for {name}/{case}: {outcome}")
        results[case] = run.returncode == 0
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", required=True, type=Path, help="trusted Light Agent checkout")
    parser.add_argument("--zig", type=Path, help="use zig cc instead of system cc")
    args = parser.parse_args()
    root = args.source.resolve()
    cc = [str(args.zig.resolve()), "cc"] if args.zig else [shutil.which("cc") or "cc"]
    path = Path("backend/src/infra/ringbuf.c")
    original = (root / path).read_text(encoding="utf-8")
    marker = "            return 0; /* empty */"
    if original.count(marker) != 1 or "*out = NULL;" in original:
        parser.error("expected the unmodified empty-pop branch in ringbuf.c")
    candidate = original.replace(marker, "            *out = NULL;\n" + marker)
    cases = [c["id"] for c in json.loads((HERE / "suite.json").read_text(encoding="utf-8"))["cases"]]
    print(f"Local API experiment  |  {path.as_posix()}")
    print("  ringbuf_pop() on an empty queue")
    print("+     *out = NULL;")
    print("      return 0; /* empty */")
    print(f"\nBuild  |  {Path(cc[0]).name} {' '.join(cc[1:])} -std=c11 -O2 -Wall -Wextra -Werror")
    with tempfile.TemporaryDirectory() as directory:
        work = Path(directory)
        before = build_and_test(cc, root, work, "baseline", original, cases)
        after = build_and_test(cc, root, work, "candidate", candidate, cases)
    print(f"\n{'Probe':32} {'Baseline':12} Candidate")
    for case in cases:
        print(f"{case:32} {('PASS' if before[case] else 'FAIL'):12} {'PASS' if after[case] else 'FAIL'}")
    print(f"{'Passed':32} {sum(before.values())}/{len(cases)}          {sum(after.values())}/{len(cases)}")
    print("\nLocal probes only. No release approval or deployment.")
    if {c for c in cases if not before[c]} != {"empty-pop-clears-output"} or not all(after.values()):
        raise SystemExit("Unexpected outcome for the API proposal")


if __name__ == "__main__":
    main()
