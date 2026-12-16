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
        self.assertEqual(entries["vless"]["unicom"], ("8.8.8.8", "HK"))
        self.assertEqual(entries["vmess"]["unicom"], ("8.8.4.4", "HK"))
        self.assertEqual(sync.decode(first.splitlines()[4], "JP")[1], "1.0.0.1")
        self.assertEqual(len(first.splitlines()), 6)
        self.assertEqual(first.splitlines()[::3], ["ss://other", "hysteria2://other"])
        self.assertIn("uuid@1.1.1.1:443", first)
        self.assertIn("serviceName=jp", first)
        self.countries["vless"]["HK"]["unicom"] = []
        self.assertEqual(sync.rewrite(first, "JP", self.countries)[0], first)
        self.countries["vless"]["JP"]["unicom"] = ["9.9.9.9"]
        second, _ = sync.rewrite(first, "JP", self.countries)
        for index in (2, 5):
            name, ip, template = sync.decode(second.splitlines()[index], "JP")
            self.assertEqual(ip, "9.9.9.9" if index == 2 else "8.8.4.4")
            self.assertTrue(name.endswith("-联通"))
            self.assertEqual(template, sync.decode(first.splitlines()[index], "JP")[2])

    def test_fail_closed(self):
        for value in ([], ["127.0.0.1"], ["bad"]):
            self.countries["vmess"]["HK"]["unicom"] = value
            with self.assertRaises(ValueError):
                sync.rewrite(self.content, "JP", self.countries)

    def test_snapshot_after_verification_only(self):
        item = dict(name="日本优选", source="local", content=self.content)
        content, _ = sync.rewrite(self.content, "JP", self.countries)
        before = json.dumps(dict(status="success", data=item))
        after = json.dumps(dict(status="success", data=dict(item, content=content)))
        with TemporaryDirectory() as directory, patch.object(sync, "REGIONS", {"JP": "日本"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "fetch", side_effect=[before, before, after, after, before, before, after, before]):
            path = Path(directory) / "nodes.json"
            sync.sync(self.countries, True, path)
            saved = path.read_bytes()
            self.assertNotIn(b"uuid", saved)
            self.assertEqual(json.loads(saved)["nodes"]["vmess"]["JP"]["unicom"], "8.8.4.4")
            with self.assertRaisesRegex(ValueError, "verification failed"):
                sync.sync(self.countries, True, path)
            self.assertEqual(path.read_bytes(), saved)

    def test_home_controls_unicom_only(self):
        content, _ = sync.rewrite(self.content, "JP", self.countries)
        self.countries["vmess"]["JP"]["unicom"] = ["9.9.9.9"]
        active = {"vmess-JP": dict(ip="1.1.1.1", timestamp=20000)}
        with patch.object(reader, "read_local", side_effect=lambda p: self.countries[p]), \
                patch.object(reader, "home_rankings", return_value=active), patch.object(reader.time, "time", return_value=34000):
            _, entries = sync.rewrite(content, "JP", reader.rankings(True))
            active["vmess-JP"]["timestamp"] = 0
            self.assertEqual(sync.rewrite(content, "JP", reader.rankings(True))[0], content)
            with patch.object(reader, "home_rankings", side_effect=TimeoutError):
                self.assertEqual(sync.rewrite(content, "JP", reader.rankings(True))[0], content)
        self.assertEqual(entries["vmess"]["unicom"], ("1.1.1.1", "JP"))
        self.assertEqual(entries["vmess"]["telecom"], ("1.0.0.1", "JP"))

    def test_concurrent_edit(self):
        original = dict(name="日本优选", source="local", content=self.content)
        with patch.object(sync, "REGIONS", {"JP": "日本"}), \
                patch.dict(sync.os.environ, SUB_STORE_API="https://sub.bycn.de/test"), \
                patch.object(sync, "fetch", side_effect=[
                    json.dumps(dict(status="success", data=item))
                    for item in (original, dict(original, content="edited"))
                ]) as fetch:
            with self.assertRaisesRegex(ValueError, "changed"):
                sync.sync(self.countries, True)
            self.assertEqual(fetch.call_count, 2)
