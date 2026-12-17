import importlib.util
import io
import json
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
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

    def comparison_row(self, n, score, samples):
        return {"key": "vless-JP", "ip": f"192.0.2.{n}", "current": "192.0.2.1",
                "score": score, "exit": "JP", "port": 28100+n, "samples": samples,
                "p50_ms": measure.statistics.median(samples), "worst_ms": max(samples)}

    def test_full_comparison_ranking_does_not_take_short_downloads(self):
        a = self.comparison_row(1, 65, [145, 149, 155, 194, 295])
        b = self.comparison_row(2, 63, [135, 141, 151, 196])
        with patch.object(measure, "probe", return_value="true") as probe:
            self.assertEqual(measure.rank_for_comparison([a, b], "JP"), [a["ip"], b["ip"]])
            self.assertTrue(all(call.args[1:] == ("check",) for call in probe.call_args_list))

    def test_pool_outside_incumbent_and_single_reserve(self):
        nodes = {"node": {"server": "9.9.9.9"}}
        attempted = []

        def install(rows, changed):
            attempted.append((rows["node"]["server"], changed))

        self.assertEqual(local.failover(nodes, "node", ["1.1.1.1"], install), ["1.1.1.1"])
        self.assertEqual(attempted, [("1.1.1.1", ["node"])])
        self.assertEqual(nodes["node"]["server"], "1.1.1.1")

    def test_failed_reserve_can_try_next_only_after_verified_rollback(self):
        nodes = {"node": {"server": "9.9.9.9"}}

        def install(rows, changed):
            if rows["node"]["server"] == "1.1.1.1":
                raise local.EntryVerificationFailed("restored")
        self.assertEqual(local.failover(nodes, "node", ["1.1.1.1", "8.8.8.8"], install), ["8.8.8.8"])
        self.assertEqual(nodes["node"]["server"], "8.8.8.8")
        nodes["node"]["server"] = "9.9.9.9"
        with patch.object(local, "publish", side_effect=local.PublicationRollbackFailed("unverified")) as publish:
            with self.assertRaises(local.PublicationRollbackFailed):
                local.failover(nodes, "node", ["1.1.1.1", "8.8.8.8"], publish)
            publish.assert_called_once()
        self.assertEqual(nodes["node"]["server"], "9.9.9.9")

    def test_failed_and_insecure_reserves_keep_incumbent(self):
        nodes = {"node": {"server": "9.9.9.9"}}
        with patch.object(local, "publish", side_effect=local.EntryVerificationFailed("restored")) as publish:
            self.assertIsNone(local.failover(nodes, "node", ["10.0.0.1", "1.1.1.1"], publish))
            self.assertEqual(nodes["node"]["server"], "9.9.9.9")
            publish.assert_called_once()
        nodes["node"]["skip-cert-verify"] = True
        with patch.object(local, "publish") as publish:
            self.assertIsNone(local.failover(nodes, "node", ["1.1.1.1"], publish))
            publish.assert_not_called()

    def test_normal_switch_requires_independent_matching_rounds(self):
        node = {"server": "9.9.9.9", "servername": "jp.example"}
        pending = {}
        confirm = lambda node, candidate, at: local.confirm_change(
            pending, "vless-JP", node, "9.9.9.9", candidate, at)
        self.assertFalse(confirm(node, "1.1.1.1", 1000))
        self.assertFalse(confirm(node, "1.1.1.1", 1000))
        self.assertFalse(confirm(node, "8.8.8.8", 1001))
        self.assertFalse(confirm({**node, "servername": "us.example"}, "8.8.8.8", 1002))
        self.assertFalse(confirm(node, "8.8.8.8", 1003))
        self.assertTrue(confirm(node, "8.8.8.8", 1020))
        self.assertFalse(confirm(node, "1.1.1.1", 1100))
        self.assertFalse(confirm(node, "1.1.1.1", 30000))
        self.assertTrue(confirm(node, node["server"], 30100))
        self.assertEqual(pending, {})

    def test_bounded_ab_ba_ignores_partial_and_reuses_fresh_pair(self):
        a = self.comparison_row(1, 65, [145, 149, 155, 194, 295])
        b = self.comparison_row(2, 63, [135, 141, 151, 196, 291])
        for row in (a, b):
            row.update(verified=True, key="vless-JP", node={"server": row["ip"], "servername": "jp.example"})
        with TemporaryDirectory() as directory:
            path = Path(directory) / "comparison.json"
            def fetch(port, mode):
                self.assertEqual(mode, "download-full")
                return ("200 3145728 1500 short" if port == a["port"]
                        else "200 4194304 2200 complete")
            with patch.object(measure, "probe", side_effect=fetch) as probe:
                for now in (1000, 1100):
                    self.assertEqual(measure.compare_ranked([a, b], [a["ip"], b["ip"]], path, now), [b["ip"], a["ip"]])
                self.assertEqual([c.args[0] for c in probe.call_args_list], [a["port"], b["port"], b["port"], a["port"]])
                self.assertEqual(a["full_download"]["evidence"], "incomplete")
                self.assertEqual(b["full_download"]["evidence"], "passed")
                self.assertEqual(b["full_download"]["measured_at"], 1000)
                self.assertEqual(measure.compare_ranked([a, b], [a["ip"], b["ip"]], path, 26000)[0], a["ip"])
                self.assertEqual(probe.call_count, 4)

    def test_rate_limited_comparison_aborts_and_rotates_groups(self):
        a = self.comparison_row(1, 65, [145, 149, 155, 194, 295])
        b = self.comparison_row(2, 63, [135, 141, 151, 196, 291])
        for row in (a, b):
            row.update(verified=True, key="vless-JP", node={"server": row["ip"], "servername": "jp.example"})
        with TemporaryDirectory() as directory, patch.object(measure, "probe", return_value="429 0 100 rate_limited") as probe:
            path = Path(directory) / "comparison.json"
            ranking = [a["ip"], b["ip"]]
            self.assertEqual(measure.compare_ranked([a, b], ranking, path, 1000), ranking)
            self.assertEqual(measure.compare_ranked([a, b], ranking, path, 1100), ranking)
            probe.assert_called_once()
            self.assertEqual(a["full_download"]["evidence"], "unconfirmed")
            self.assertEqual(measure.comparison_order(["vless-JP", "vless-US"], path), ["vless-US", "vless-JP"])

    def test_numeric_health_delay_requires_new_expected_status_history(self):
        target = "https://www.google.com/generate_204?ip_list_publish=1"

        def state(time, delay, alive):
            return {"extra": {target: {"alive": alive, "history": [{"time": time, "delay": delay}]}}}

        for current, expected in [(state("new", 160, True), True), (state("new", 0, False), False),
                                  (state("old", 160, True), False), ({"extra": {}}, False)]:
            with patch.object(local.guard, "api", side_effect=[state("old", 160, True), {"delay": 160}, current]):
                self.assertEqual(local.healthy("unix.sock", "JP-联通"), expected)
