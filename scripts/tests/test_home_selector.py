import importlib.util
import io
import json
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch


SELECTOR = Path(__file__).resolve().parents[2] / "backend" / "rust" / "ip-selector"


def load(name):
    spec = importlib.util.spec_from_file_location(name, SELECTOR / (name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


measure = load("measure")
with patch.dict(sys.modules, guard=SimpleNamespace(api=None), fcntl=SimpleNamespace()), patch.object(sys, "path", sys.path.copy()):
    local = load("local")


class HomeSelectorTest(unittest.TestCase):
    def test_candidate_source_defaults_off_and_requires_fresh_bounded_public_ipv4(self):
        with patch.dict(measure.os.environ, {}, clear=True), patch.object(measure, "build_opener") as opener:
            self.assertEqual(measure.read_candidates(), {})
            opener.assert_not_called()
        valid = {"generated_at": 1000, "countries": {"JP": ["1.1.1.1", "8.8.8.8"]}}
        for payload, expected in [
            (valid, valid["countries"]),
            ({**valid, "generated_at": 999}, {}),
            ({**valid, "countries": {"JP": ["1.1.1.1", "8.8.8.8", "9.9.9.9"]}}, {}),
            ({**valid, "countries": {"JP": ["100.64.0.1"]}}, {}),
            ({**valid, "countries": {"XX": ["1.1.1.1"]}}, {}),
        ]:
            with patch.dict(measure.os.environ, IP_SELECTOR_CANDIDATE_URL="https://example.org/api/home-selector/candidates",
                            IP_SELECTOR_CANDIDATE_TOKEN="a" * 32), patch.object(measure.time, "time", return_value=1120), \
                    patch.object(measure, "build_opener") as opener:
                opener.return_value.open.return_value = io.BytesIO(json.dumps(payload).encode())
                self.assertEqual(measure.read_candidates(), expected)
                request = opener.return_value.open.call_args.args[0]
                self.assertEqual(request.headers["Authorization"], "Bearer " + "a" * 32)

    def test_extra_candidates_require_current_approval_and_strict_template(self):
        node = {"name": "JP-联通", "type": "vless", "servername": "jp.062101.xyz", "network": "grpc",
                "tls": True, "port": 443, "server": "1.1.1.1"}
        active, external = {node["name"]: "9.9.9.9"}, {"vless-JP": ["9.9.9.9"]}
        rows = list(measure.groups([node], {}, active, {"JP": ["8.8.8.8"]}, external, "JP"))
        self.assertEqual([(r["ip"], r["imported"]) for r in rows], [("1.1.1.1", False), ("8.8.8.8", True)])
        self.assertEqual(rows[-1]["node"]["servername"], node["servername"])
        insecure = {**node, "skip-cert-verify": True}
        self.assertEqual([r["ip"] for r in measure.groups([insecure], {}, active, {"JP": ["8.8.8.8"]}, external, "JP")],
                         ["1.1.1.1"])
        self.assertEqual(measure.run([]), {"vmess": {}, "vless": {}})

    def test_failed_samples_stay_in_success_rate_denominator(self):
        row = {"port": 28100, "tcp": 30}
        with patch.object(measure, "probe", return_value="0.00 [1201.0, 163.0, 167.0] JP"):
            measure.measure(row)
        self.assertEqual(row["success_rate"], 0.6)
        self.assertEqual(row["score"], 0)

    def test_numeric_health_delay_requires_new_expected_status_history(self):
        target = "https://www.google.com/generate_204?ip_list_publish=1"

        def state(time, delay, alive):
            return {"extra": {target: {"alive": alive, "history": [{"time": time, "delay": delay}]}}}

        for current, expected in [(state("new", 160, True), True), (state("new", 0, False), False),
                                  (state("old", 160, True), False), ({"extra": {}}, False)]:
            with patch.object(local.guard, "api", side_effect=[state("old", 160, True), {"delay": 160}, current]):
                self.assertEqual(local.healthy("unix.sock", "JP-联通"), expected)
