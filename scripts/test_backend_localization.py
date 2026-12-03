#!/usr/bin/env python3
"""Regression checks for the reviewed source-literal catalog applier."""
import hashlib
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).resolve().with_name("apply-backend-english.py")

class BackendEnglishReplayTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = pathlib.Path(self.temp.name)
        self.path = self.root / "fixture.go"
        self.original = 'package example\nconst msg = "错误: %s"\n'.encode()
        self.path.write_bytes(self.original)
        old = '"错误: %s"'.encode()
        start = self.original.index(old)
        self.record = {
            "file": "fixture.go", "scope": "msg", "text": "错误: %s",
            "context": "constant", "start": start, "end": start + len(old),
            "file_sha256": hashlib.sha256(self.original).hexdigest(),
        }
        self.entry = {
            "file": "fixture.go", "scope": "msg", "source": "错误: %s",
            "english": "Error: %s", "count": 1, "contexts": ["constant"],
        }

    def invoke(self, apply=False):
        (self.root / "inventory.json").write_text(json.dumps({"records": [self.record]}))
        (self.root / "catalog.json").write_text(json.dumps([self.entry]))
        cmd = [
            sys.executable, str(SCRIPT), "--root", str(self.root),
            "--inventory", str(self.root / "inventory.json"),
            "--catalog", str(self.root / "catalog.json"),
            "--report", str(self.root / "report.json"), "--strict",
        ]
        if apply:
            cmd.append("--apply")
        return subprocess.run(cmd, capture_output=True, text=True)

    def test_exact_replay_and_dry_run(self):
        self.assertEqual(self.invoke().returncode, 0)
        self.assertEqual(self.path.read_bytes(), self.original)
        result = self.invoke(apply=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.path.read_text(), 'package example\nconst msg = "Error: %s"\n')

    def test_changed_source_is_rejected(self):
        self.path.write_bytes(self.original + b"\n// changed\n")
        result = self.invoke(apply=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("inventory source changed", result.stderr)
        self.assertTrue(self.path.read_bytes().endswith(b"// changed\n"))

    def test_placeholder_and_schema_drift_are_rejected(self):
        self.entry["english"] = "Error: %d"
        self.assertNotEqual(self.invoke(apply=True).returncode, 0)
        self.assertEqual(self.path.read_bytes(), self.original)
        self.entry["english"] = "Error: %s"
        self.entry["contexts"] = ["return"]
        self.assertNotEqual(self.invoke(apply=True).returncode, 0)
        self.assertEqual(self.path.read_bytes(), self.original)

if __name__ == "__main__":
    unittest.main()
