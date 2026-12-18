"""Compare two lifecycle.py result directories without touching a live node."""

import argparse
import json
import math
from pathlib import Path


def read(directory, filename):
    return json.loads((directory / filename).read_text(encoding="utf-8"))


def load_run(directory):
    meta = read(directory, "metadata.json")
    if any(read(directory, "remaining.json").values()):
        raise ValueError(f"{directory} has leftover resources")
    groups = {}
    for item in read(directory, "summary.json"):
        key = (item["mode"], item["lane"], item["concurrency"])
        if key in groups:
            raise ValueError(f"duplicate group {key}")
        groups[key] = item
    if not groups:
        raise ValueError(f"no measurements in {directory}")
    return meta, groups


def compare(left, right, budget=None):
    baseline, a = load_run(left)
    candidate, b = load_run(right)
    if a.keys() != b.keys():
        raise ValueError("different operation, NIC or concurrency groups")
    for field in ("cpu_model", "logical_cpus", "memory_kib", "data_filesystem"):
        if baseline["host"].get(field) != candidate["host"].get(field):
            raise ValueError(f"host mismatch: {field}")
    if baseline["image"]["manifest_digest"] != candidate["image"]["manifest_digest"]:
        raise ValueError("image digest mismatch")
    if baseline.get("golden_id") != candidate.get("golden_id"):
        raise ValueError("golden snapshot mismatch")
    for field in ("cpus", "storage", "memory", "network_backend", "dirty_mib",
                  "samples", "warmups", "batches", "verify_capture", "poll_interval"):
        if baseline["parameters"].get(field) != candidate["parameters"].get(field):
            raise ValueError(f"workload mismatch: {field}")

    results = []
    for key in sorted(a):
        mode, lane, concurrency = key
        first, second = a[key], b[key]
        metric = "operation_ms" if mode in ("save", "hibernate") else "ready_ms"
        row = {"mode": mode, "lane": lane, "concurrency": concurrency,
               "metric": metric, "issues": []}
        for name, item in (("baseline", first), ("candidate", second)):
            row[name] = {k: item.get(k) for k in (
                metric, "attempts", "successes", "setup_failures", "failure_rate",
                "throughput_per_second", "snapshot_bytes")}
            if not item["attempts"] or item["setup_failures"] or item["attempts"] != item["successes"]:
                row["issues"].append(name + " has failed or missing samples")
        if first["attempts"] != second["attempts"]:
            row["issues"].append("different sample counts")
        for percentile in ("p50", "p95", "p99"):
            x, y = (item.get(metric, {}).get(percentile) for item in (first, second))
            delta = (y / x - 1) * 100 if x and y is not None else None
            row[percentile + "_change_pct"] = delta
            if percentile == "p95" and budget is not None:
                if delta is None:
                    row["issues"].append("insufficient samples for p95")
                elif delta > budget + 1e-9:
                    row["issues"].append("p95 exceeds regression budget")
        results.append(row)
    return {"labels": [m["parameters"].get("label") for m in (baseline, candidate)],
            "groups": results}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path)
    parser.add_argument("--max-p95-regression-pct", type=float, default=None)
    args = parser.parse_args()
    budget = args.max_p95_regression_pct
    if budget is not None and (not math.isfinite(budget) or budget < 0):
        parser.error("the regression budget must be finite and nonnegative")
    try:
        report = compare(args.baseline, args.candidate, budget)
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))
    print(json.dumps(report, indent=2, allow_nan=False))
    if any(row["issues"] for row in report["groups"]):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
