"""Receipt/target checks only. These tests never connect to a database or start a container."""
import importlib.util
import json
import os
from pathlib import Path
import unittest
from unittest.mock import patch

p = Path(__file__).resolve().parents[1] / "ci" / "check-postgres-release-gates.py"
spec = importlib.util.spec_from_file_location("release_gate",p)
gate = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gate)


class GateTests(unittest.TestCase):
    def events(self, names=gate.SNAPSHOTS, action="pass"):
        return "\n".join(json.dumps({"Test":n,"Action":a}) for n in names for a in ("run",action))

    def test_six_unique_executed_go_cases_and_no_skipped_child(self):
        self.assertEqual(len(gate.SNAPSHOTS),6)
        gate.check_go_receipt(self.events())
        for raw in ("", self.events(gate.SNAPSHOTS[:-1]), self.events(action="skip"),
                    self.events()+"\n"+self.events(gate.SNAPSHOTS[:1]),
                    self.events()+"\n"+json.dumps({"Test":gate.SNAPSHOTS[0]+"/child","Action":"skip"})):
            with self.assertRaises(ValueError): gate.check_go_receipt(raw)

    def test_rust_receipt_must_name_the_executed_case(self):
        line="test "+gate.BLACKLIST+" ... ok\n"
        gate.check_rust_receipt(line+"test result: ok. 1 passed; 0 failed; 0 ignored;")
        for raw in (line, "test result: ok. 1 passed; 0 failed; 0 ignored;",
                    line+"test result: ok. 0 passed; 0 failed; 1 ignored;"):
            with self.assertRaises(ValueError): gate.check_rust_receipt(raw)

    def test_missing_or_wrong_ci_target_does_not_launch_commands(self):
        for env in ({}, {"GITHUB_ACTIONS":"true","TEST_DATABASE_URL":"not-a-test-target"},
                    {"GITHUB_ACTIONS":"true","TEST_DATABASE_URL":gate.TEST_DSN}):
            with patch.dict(os.environ,env,clear=True), patch.object(gate,"run") as run, self.assertRaises(ValueError):
                gate.main()
            run.assert_not_called()

    def test_cluster_mismatch_blocks_tests(self):
        env={"GITHUB_ACTIONS":"true","TEST_DATABASE_URL":gate.TEST_DSN,"CI_POSTGRES_SERVICE_ID":"f"*64}
        with patch.dict(os.environ,env,clear=True), patch.object(gate,"run",side_effect=[
            "ipguard_test|postgres|t|111","ipguard_test|postgres|t|222"]) as run, self.assertRaises(ValueError):
            gate.main()
        self.assertEqual(run.call_count,2)
