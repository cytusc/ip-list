import importlib.util
import json
import os
import unittest
from copy import deepcopy
from pathlib import Path
from unittest.mock import patch


PATH = Path(os.environ.get("IP_SELECTOR_TEST_MEASURE_MODULE", "")) if os.environ.get(
    "IP_SELECTOR_TEST_MEASURE_MODULE"
) else Path(__file__).resolve().parents[2] / "backend" / "rust" / "ip-selector" / "measure.py"
SPEC = importlib.util.spec_from_file_location("selector_latency_measure", PATH)
measure = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(measure)


def row(n, points=70, samples=(90, 95, 100, 108, 110), country="HK"):
    return dict(key="vless-HK", ip=f"192.0.2.{n}", current="192.0.2.1", exit=country,
                score=points, samples=list(samples), port=28000+n)


class LatencyOnlyTest(unittest.TestCase):
    def test_default_runs_download_and_keeps_original_score(self):
        a, b = row(1), row(2, 69)
        with patch.object(measure, "probe", side_effect=["1048576", "true", "524288", "true"]) as mock:
            self.assertEqual(measure.rank([a, b], "HK"), [a["ip"], b["ip"]])
        self.assertEqual([args.args[1:] for args in mock.call_args_list],
                         [("download", 262144), ("check",), ("download", 262144), ("check",)])
        self.assertEqual([a["score"], b["score"]], [75, 71.5])

    def test_only_check_and_unknown_speed_with_same_row_shape(self):
        a, b = row(1, 70), row(2, 80)
        with patch.object(measure, "probe", return_value="true") as mock:
            self.assertEqual(measure.rank([a, b], "HK", latency_only=True), [a["ip"], b["ip"]])
        self.assertEqual([args.args for args in mock.call_args_list], [(b["port"],"check"), (a["port"],"check")])
        self.assertEqual([a["score"], b["score"]], [70, 80])
        self.assertIsNone(json.loads(json.dumps(a))["bytes_per_second"])
        self.assertTrue(a["verified"])
        check = deepcopy(a)
        with patch.object(measure, "probe", side_effect=["1048576", "true"]):
            measure.rank([check], "HK")
        self.assertEqual(a.keys(), check.keys())

    def test_empty_wrong_region_and_fewer_than_four_204_passes(self):
        with patch.object(measure, "probe") as mock:
            self.assertEqual(measure.rank([], "HK", latency_only=True), [])
            self.assertEqual(measure.rank([row(1, 0, (5, 6, 7)), row(2, country="JP")],
                                          "HK", latency_only=True), [])
            mock.assert_not_called()

    def test_failed_recheck_and_verified_fallback(self):
        a, b = row(1), row(2, 68)
        with patch.object(measure, "probe", side_effect=["false", "true"]):
            self.assertEqual(measure.rank([a,b], "HK", latency_only=True), [b["ip"]])
        with patch.object(measure, "probe", return_value="false"):
            self.assertEqual(measure.rank([a,b], "HK", latency_only=True), [])
        with patch.object(measure, "probe", return_value="true"):
            self.assertEqual(measure.rank([b], "HK", latency_only=True), [b["ip"]])

    def test_stronger_challenger_and_top_three_preserved(self):
        a, b, c, d = row(1, 60), row(2, 85), row(3, 70), row(4, 64)
        with patch.object(measure, "probe", return_value="true"):
            self.assertEqual(measure.rank([a,b,c,d], "HK", latency_only=True),
                             [b["ip"], c["ip"], d["ip"]])

    def test_run_explicit_flag_and_legacy_default(self):
        for flag, light in ((None,False), ("0",False), ("yes",False), ("1",True)):
            with self.subTest(flag=flag):
                a = row(1)
                a.update(required=True, node={"servername":"hk.example"})
                modes = []
                def fake_probe(_entry, mode, *_):
                    modes.append(mode)
                    return {"tls":"28", "test":"70.0 [90, 95, 100, 108, 110] HK",
                            "download":"1048576", "check":"true"}[mode]
                env={"IP_SELECTOR_LATENCY_ONLY":flag} if flag is not None else {}
                with patch.dict(measure.os.environ, env, clear=True), patch.object(measure, "probe", fake_probe),                      patch.object(measure.Path, "write_text"), patch.object(measure.subprocess, "Popen") as popen,                      patch.object(measure.socket, "create_connection"):
                    popen.return_value.poll.return_value = None
                    wanted = ["tls","test","check"] if light else ["tls","test","download","check"]
                    if hasattr(measure,"compare_ranked") and light:
                        with patch.object(measure,"compare_ranked",side_effect=AssertionError("AB/BA must not run")):
                            result = measure.run([a], comparison_state=Path("must-not-be-used.json"))
                    else:
                        result = measure.run([a])
                    self.assertEqual(result["vless"]["HK"], {"unicom":[a["ip"]], "telecom":[]})
                    self.assertEqual(modes,wanted)
                    popen.return_value.terminate.assert_called_once()


class LiveSnapshotReplay(unittest.TestCase):
    @unittest.skipUnless(os.environ.get("IP_SELECTOR_TEST_SNAPSHOT"), "no private snapshot provided")
    def test_replay_same_10_leaders(self):
        data = json.loads(Path(os.environ["IP_SELECTOR_TEST_SNAPSHOT"]).read_text(encoding="utf-8"))
        self.assertEqual(set(data), {"timestamp","rankings","pool","measurements"})
        groups = 0
        downloaded = 0
        for protocol, countries in data["rankings"].items():
            for country, carrier in countries.items():
                raw = []
                for sample in data["measurements"]:
                    if sample.get("key") != f"{protocol}-{country}":
                        continue
                    r = deepcopy(sample)
                    if r.get("bytes_per_second") is not None:
                        r["score"] = round(r["score"] - 5 * min(1, r["bytes_per_second"] / 1048576), 2)
                    raw.append(r)
                by_port={r["port"]:r for r in raw if "port" in r}
                def fake_probe(port, mode, *_):
                    nonlocal downloaded
                    record=by_port[port]
                    if mode == "download":
                        downloaded += 1
                        return str(record["bytes_per_second"])
                    if mode == "check":
                        return "true" if record.get("verified") else "false"
                    raise AssertionError(mode)
                with patch.object(measure,"probe",fake_probe):
                    old=measure.rank(deepcopy(raw), country)
                    self.assertEqual(old, carrier["unicom"])
                    counter=downloaded
                    light=measure.rank(deepcopy(raw), country, latency_only=True)
                    self.assertEqual(light, old)
                    self.assertEqual(downloaded,counter)
                groups += 1
        self.assertEqual(groups,10)
        self.assertGreater(downloaded, 0)


if __name__ == "__main__":
    unittest.main()
