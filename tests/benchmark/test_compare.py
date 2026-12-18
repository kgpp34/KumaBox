import json
import tempfile
import unittest
from pathlib import Path

import compare


class CompareTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.a, self.b = (Path(tmp.name) / name for name in ("a", "b"))
        for directory in (self.a, self.b):
            directory.mkdir()
            info = {"parameters": {"label": directory.name}, "host": {},
                    "image": {"manifest_digest": "same"}, "golden_id": "same"}
            (directory / "metadata.json").write_text(json.dumps(info))
            (directory / "remaining.json").write_text("{}")
            self.record(directory, 100)

    def record(self, directory, p95, successes=20):
        row = {"mode": "save", "concurrency": 1, "lane": 1, "attempts": 20,
               "successes": successes, "setup_failures": 0, "operation_ms": {"p95": p95}}
        (directory / "summary.json").write_text(json.dumps([row]))

    def test_threshold_and_missing_samples(self):
        self.record(self.b, 80)
        row = compare.compare(self.a, self.b, 0)["groups"][0]
        self.assertAlmostEqual(row["p95_change_pct"], -20)
        self.assertIsNone(row["p99_change_pct"])
        self.assertFalse(row["issues"])
        for latency, successes in ((106, 20), (None, 20), (70, 19)):
            self.record(self.b, latency, successes)
            self.assertTrue(compare.compare(self.a, self.b, 5)["groups"][0]["issues"])

    def test_mismatched_golden_is_rejected(self):
        metadata = self.b / "metadata.json"
        value = json.loads(metadata.read_text())
        value["golden_id"] = "different"
        metadata.write_text(json.dumps(value))
        with self.assertRaisesRegex(ValueError, "golden"):
            compare.compare(self.a, self.b)
