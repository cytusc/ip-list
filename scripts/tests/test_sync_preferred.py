import base64
import json
import sys
import unittest
from tempfile import TemporaryDirectory
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import sync_preferred as sync
import read_preferred_local as reader


class PreferredTest(unittest.TestCase):
    def setUp(self):
        vmess = dict(ps="JP-WS", add="example.org", net="ws", tls="tls",
                     host="tunnel-jp.example.org", path="/test", id="uuid", port=443)
        self.content = "\n".join([
            "ss://other",
            "vless://uuid@example.org:443?type=grpc&security=tls&sni=jp.example.org&serviceName=jp#JP-gRPC",
            "hysteria2://other",
            "vmess://" + base64.b64encode(json.dumps(vmess).encode()).decode(),
        ])
        self.countries = {"vless": {"JP": {"telecom": ["1.1.1.1"], "unicom": []},
                                    "HK": {"telecom": [], "unicom": ["8.8.8.8"]}},
                          "vmess": {"JP": {"telecom": ["1.0.0.1"], "unicom": []},
                                    "HK": {"telecom": [], "unicom": ["8.8.4.4"]}}}

    def test_replace_keep_and_refresh(self):
        first, entries = sync.rewrite(self.content, "JP", self.countries)
        self.assertEqual(entries["vless"], {"telecom": ("1.1.1.1", "JP")})
        self.assertEqual(entries["vmess"], {"telecom": ("1.0.0.1", "JP")})
        lines = first.splitlines()
        self.assertEqual(len(lines), 4)
        self.assertEqual((lines[0], lines[2]), ("ss://other", "hysteria2://other"))
        self.assertIn("uuid@1.1.1.1:443", lines[1])
        self.assertIn("serviceName=jp", lines[1])
        name, ip, _ = sync.decode(lines[3], "JP")
        self.assertTrue(name.endswith("-电信"))
        self.assertEqual(ip, "1.0.0.1")
        # Retired unicom rankings must neither change nor resurrect the line.
        self.assertEqual(sync.rewrite(first, "JP", self.countries)[0], first)
        self.countries["vless"]["JP"]["unicom"] = ["9.9.9.9"]
        self.countries["vmess"]["JP"]["unicom"] = ["8.8.4.4"]
        self.assertEqual(sync.rewrite(first, "JP", self.countries)[0], first)
        self.countries["vless"]["JP"]["telecom"] = ["9.9.9.9"]
        second, _ = sync.rewrite(first, "JP", self.countries)
        name, ip, template = sync.decode(second.splitlines()[1], "JP")
        self.assertEqual(ip, "9.9.9.9")
        self.assertTrue(name.endswith("-电信"))
        self.assertEqual(template, sync.decode(first.splitlines()[1], "JP")[2])
        self.assertNotIn("-联通", second)

    def test_center_confirmation_requires_new_measurement_and_never_preserves_blacklist(self):
        first, _ = sync.rewrite(self.content, "JP", self.countries)
        lane = self.countries["vless"]["JP"]
        lane["telecom"] = ["9.9.9.9"]
        lane["telecom_measured_at"] = "1970-01-01T00:16:40+00:00"
        staged = {}
        for now in (1000, 1001):
            body, entries = sync.rewrite(first, "JP", self.countries, confirmations=staged, now=now)
            self.assertEqual(body, first)
            self.assertEqual(entries["vless"]["telecom"], ("1.1.1.1", "pending_confirmation"))
        lane["telecom_measured_at"] = "1970-01-01T00:17:40+00:00"
        _, entries = sync.rewrite(first, "JP", self.countries, confirmations=staged, now=1060)
        self.assertEqual(entries["vless"]["telecom"], ("9.9.9.9", "JP"))
        _, entries = sync.rewrite(first, "JP", self.countries, {"1.1.1.1"}, {}, 1060)
        self.assertEqual(entries["vless"]["telecom"], ("9.9.9.9", "JP"))

    def test_old_profile_uses_the_server_check_for_confirmation(self):
        for consumer in (reader, sync):
            profile = {"online": True, "fresh": True, "http_204_verified": True,
                       "measured_at": "2026-10-01T00:00:00Z", "server_checked_at": "2026-12-17T00:00:00Z"}
            data = {"countries": {"JP": {"telecom": ["1.1.1.1"]}}, "quality": {"1.1.1.1": {"telecom": profile}}}
            self.assertEqual(consumer.attach_quality(data)["JP"]["telecom_measured_at"], profile["server_checked_at"])

    def test_legacy_or_unconfirmed_profiles_have_no_confirmation_timestamp(self):
        for consumer in (reader, sync):
            result = consumer.attach_quality({"countries": {"JP": {"telecom": ["1.1.1.1"]}},
                                              "quality": {"1.1.1.1": {"telecom": {
                                                  "online": True, "fresh": True, "http_204_verified": False,
                                                  "measured_at": "2026-12-17T00:00:00Z"}}}})
            self.assertNotIn("telecom_measured_at", result["JP"])

    def test_fail_closed(self):
        for value in ([], ["127.0.0.1"], ["bad"], ["1.1.1.1", "2.2.2.2"]):
            self.countries["vmess"]["JP"]["telecom"] = value
            with self.assertRaises(ValueError):
                sync.rewrite(self.content, "JP", self.countries)

    def test_snapshot_after_verification_only(self):
        item = dict(name="日本优选", source="local", content=self.content)
        content, _ = sync.rewrite(self.content, "JP", self.countries)
        before = json.dumps(dict(status="success", data=item))
        after = json.dumps(dict(status="success", data=dict(item, content=content)))
        with TemporaryDirectory() as directory, patch.object(sync, "REGIONS", {"JP": "日本"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "blocked_addresses", return_value=set()), \
                patch.object(sync, "fetch", side_effect=[before, before, after, after, before, before, after, before]):
            path = Path(directory) / "nodes.json"
            sync.sync(self.countries, True, path)
            saved = path.read_bytes()
            self.assertNotIn(b"uuid", saved)
            self.assertEqual(json.loads(saved)["nodes"]["vmess"]["JP"], {"telecom": "1.0.0.1"})
            with self.assertRaises(sync.SyncIncomplete):
                sync.sync(self.countries, True, path)
            reconciled = json.loads(path.read_bytes())
            self.assertEqual(reconciled["nodes"]["vmess"], {})
            self.assertEqual(reconciled["unconfirmed_regions"], {"JP": "write_unconfirmed"})

    def test_retired_unicom_and_telecom_hk_fallback(self):
        self.countries["vless"]["HK"]["telecom"] = ["8.8.8.8"]
        self.countries["vmess"]["HK"]["telecom"] = ["8.8.4.4"]
        self.countries["vless"]["JP"]["telecom"] = []
        self.countries["vmess"]["JP"]["telecom"] = []
        self.countries["vmess"]["JP"].update(unicom=["9.9.9.9"], home_managed=True)
        content, entries = sync.rewrite(self.content, "JP", self.countries)
        self.assertEqual(entries["vless"], {"telecom": ("8.8.8.8", "HK")})
        self.assertEqual(entries["vmess"], {"telecom": ("8.8.4.4", "HK")})
        self.assertNotIn("-联通", content)
        lines = content.splitlines()
        self.assertEqual(len(lines), 4)
        self.assertTrue(all(sync.decode(lines[i], "JP")[0].endswith("-电信") for i in (1, 3)))
        self.assertTrue(all("联通" not in sync.decode(lines[i], "JP")[0] for i in (1, 3)))

    def test_concurrent_edit(self):
        original = dict(name="日本优选", source="local", content=self.content)
        with patch.object(sync, "REGIONS", {"JP": "日本"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "blocked_addresses", return_value=set()), \
                patch.object(sync, "fetch", side_effect=[
                    json.dumps(dict(status="success", data=item))
                    for item in (original, dict(original, content="edited"))
                ]) as fetch:
            with self.assertRaisesRegex(sync.SyncIncomplete, "could not be verified"):
                sync.sync(self.countries, True)
            self.assertEqual(fetch.call_count, 2)

    def test_source_failure_never_reuses_denied_incumbent(self):
        current, _ = sync.rewrite(self.content, "JP", self.countries)
        with patch.object(reader, "read_local", side_effect=OSError), \
                patch.object(reader, "home_rankings", side_effect=TimeoutError):
            unavailable = reader.rankings(True)
        result, plan = sync.rewrite(current, "JP", unavailable)
        self.assertEqual(plan["vless"], {"telecom": ("1.1.1.1", "keep")})
        self.assertEqual(plan["vmess"], {"telecom": ("1.0.0.1", "keep")})
        self.assertEqual(sync.rewrite(result, "JP", unavailable)[0], result)
        with self.assertRaises(sync.PolicyHold):
            sync.rewrite(current, "JP", unavailable, {"1.0.0.1"})
        restored, next_plan = sync.rewrite(current, "JP", self.countries)
        self.assertEqual(restored, current)
        self.assertEqual(next_plan["vmess"]["telecom"], ("1.0.0.1", "JP"))

    def two_regions(self):
        initial = json.dumps(dict(status="success", data=dict(name="日本优选", source="local", content=self.content)))
        hk_content = self.content.replace("jp.example.org", "hk.example.org")
        rows = hk_content.splitlines()
        vmess = json.loads(base64.b64decode(rows[-1][8:]))
        vmess["host"] = "tunnel-hk.example.org"
        rows[-1] = "vmess://" + base64.b64encode(json.dumps(vmess).encode()).decode()
        hk_content = "\n".join(rows)
        for protocol, telecom in (("vmess", "1.0.0.1"), ("vless", "1.1.1.1")):
            self.countries[protocol]["HK"]["telecom"] = [telecom]
        accepted, _ = sync.rewrite(hk_content, "HK", self.countries)
        item = dict(name="香港优选", source="local", content=hk_content)
        hk = json.dumps(dict(status="success", data=item))
        after = json.dumps(dict(status="success", data=dict(item, content=accepted)))
        return initial, hk, after

    def test_actual_write_set_is_rechecked_and_other_region_continues(self):
        initial, hk, after = self.two_regions()
        with TemporaryDirectory() as directory, patch.object(sync, "REGIONS", {"JP": "日本", "HK": "香港"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "blocked_addresses", side_effect=[set(), {"8.8.8.8"}, set()]) as check, \
                patch.object(sync, "fetch", side_effect=[initial, hk, initial, hk, after, after]) as fetch:
            path = Path(directory) / "nodes.json"
            sync.sync(self.countries, True, path)
            self.assertEqual(check.call_count, 3)
            self.assertEqual(sum(bool(call.kwargs.get("patch")) for call in fetch.call_args_list), 1)
            self.assertEqual(set(json.loads(path.read_bytes())["nodes"]["vmess"]), {"HK"})

    def test_partial_write_publishes_only_successfully_read_back_region(self):
        initial, hk, after = self.two_regions()
        with TemporaryDirectory() as directory, patch.object(sync, "REGIONS", {"HK": "香港", "JP": "日本"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "blocked_addresses", return_value=set()), \
                patch.object(sync, "fetch", side_effect=[hk, initial, hk, after, after, initial, OSError(), initial]):
            path = Path(directory) / "nodes.json"
            with self.assertRaises(sync.SyncIncomplete):
                sync.sync(self.countries, True, path)
            snapshot = json.loads(path.read_bytes())
            self.assertEqual(set(snapshot["nodes"]["vmess"]), {"HK"})
            self.assertEqual(snapshot["unconfirmed_regions"], {"JP": "write_unconfirmed"})

    def test_incomplete_blacklist_reply_cannot_write(self):
        with patch.object(sync, "preferred_query", return_value={"checked": [], "blocked": []}):
            with self.assertRaisesRegex(ValueError, "incomplete blacklist"):
                sync.blocked_addresses({"1.1.1.1"})
