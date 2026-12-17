import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from scripts.tests.test_home_selector_latency import measure

NOW = 100000
IPS = ['8.8.8.8', '1.1.1.1']


def row(index, ms=100):
    return dict(key='vless-HK', ip=IPS[index], current=IPS[0], exit='HK',
                node={'name': 'test', 'server': IPS[index], 'servername': 'test.example', 'tls': True},
                score=80-index, samples=[ms]*5, port=28000+index)


def sample(ms):
    return dict(status=200, bytes=4194304, duration_ms=ms, outcome='complete')


def trial():
    from central_speed import template_id
    return dict(at=NOW-60, group='vless-HK', template=template_id(row(0)['node']),
                pair=IPS, samples=[sample(x) for x in (4000, 2000, 2200, 3900)])


class CentralSpeedTests(unittest.TestCase):
    def load(self, evidence, **changes):
        payload = dict(version=1, carrier='unicom', source='cloudflare-4mib-v1', trials=[evidence])
        payload.update(changes)
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / 'speed.json'
            path.write_text(json.dumps(payload), encoding='utf-8')
            return measure.load_trials(path, NOW)

    def reuse(self, evidence, second=100):
        rows = [row(0), row(1, second)]
        return measure.reuse_trial(IPS, {r['ip']: r for r in rows}, self.load(evidence)), rows

    def test_valid_central_evidence_breaks_local_tie(self):
        ranked, rows = self.reuse(trial())
        self.assertEqual(ranked, IPS[::-1])
        self.assertEqual(rows[0]['central_bytes_per_second'], 1048576)
        self.assertGreater(rows[1]['central_bytes_per_second'], 1800000)
        self.assertNotIn('bytes_per_second', rows[1])

    def test_bad_evidence_or_local_health_stays_latency_only(self):
        for changes in (dict(at=NOW+1), dict(at=NOW-21600), dict(template='a'*64),
                        dict(group='vmess-HK'), dict(pair=[IPS[0],'9.9.9.9']),
                        dict(samples=[sample(2100),sample(1950),
                                      dict(sample(1950), bytes=380),sample(2100)])):
            self.assertEqual(self.reuse(dict(trial(), **changes))[0], IPS)
        self.assertEqual(self.reuse(trial(), second=300)[0], IPS)
        self.assertEqual(self.load(trial(), carrier='telecom'), {})
        self.assertEqual(self.load(trial(), source='legacy-speed'), {})
        self.assertEqual(measure.reuse_trial(IPS[:1], {IPS[0]: row(0)}, self.load(trial())), IPS[:1])

    def test_external_reference_is_labeled_and_requires_larger_margin(self):
        rows = [row(0), row(1)]
        verified = {r['ip']: r for r in rows}
        close = dict(trial(), samples=[sample(x) for x in (4000, 2800, 3000, 4000)])
        data = self.load(close, carrier='external_reference')
        self.assertEqual(measure.reuse_trial(IPS, verified, data), IPS)
        self.assertEqual(rows[0]['central_speed_carrier'], 'external_reference')
        self.assertEqual(measure.reuse_trial(IPS, verified, self.load(trial(), carrier='external_reference')), IPS[::-1])

    def test_https_feed_no_redirect_or_proxy_and_bad_url_falls_back(self):
        from central_speed import read_feed, NoRedirect
        with patch('central_speed.build_opener') as opener:
            opener.return_value.open.return_value.__enter__.return_value.read.return_value = b'{}'
            self.assertEqual(read_feed(None, 'https://example.org/api/home-selector/speed', 'a'*32), b'{}')
            proxy, redirect = opener.call_args.args
            self.assertEqual(proxy.proxies, {})
            self.assertIs(redirect, NoRedirect)
            req = opener.return_value.open.call_args.args[0]
            self.assertEqual(req.get_header('Authorization'), 'Bearer ' + 'a'*32)
            for url in ('http://example.org/api/home-selector/speed',
                        'https://example.org/api/home-selector/speed?oops=1',
                        'https://example.org/unrelated'):
                self.assertEqual(measure.load_trials(None, NOW, url=url, token='a'*32), {})
            self.assertEqual(opener.call_count, 1)

    def test_duration_below_floor_does_not_promote(self):
        evidence = dict(trial(), samples=[sample(x) for x in (7000, 4500, 5500, 7000)])
        self.assertEqual(self.reuse(evidence)[0], IPS)

    def test_local_rank_only_checks_never_downloads(self):
        rows = [row(0), row(1)]
        with patch.object(measure, 'probe', return_value='true') as probe:
            ranked = measure.rank(rows, 'HK', latency_only=True)
        self.assertEqual(probe.call_count, 2)
        self.assertTrue(all(call.args[1:] == ('check',) for call in probe.call_args_list))
        self.assertEqual(measure.reuse_trial(ranked, {r['ip']: r for r in rows}, self.load(trial())), IPS[::-1])
        self.assertTrue(all(r['bytes_per_second'] is None for r in rows))
