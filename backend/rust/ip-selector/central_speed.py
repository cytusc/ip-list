"""Reuse vetted ip_list transfer evidence; never issue a download request."""
import hashlib
import ipaddress
import json
import statistics
from pathlib import Path
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

SOURCE = 'cloudflare-4mib-v1'
FRESH_SECONDS = 6 * 3600
BYTES = 4 * 1024 * 1024
MAX_PAYLOAD = 64 * 1024


def template_id(node):
    # The feed publisher must match this exact local template independently.
    options = {key: value for key, value in node.items() if key not in ('name', 'server')}
    return hashlib.sha256(json.dumps(options, sort_keys=True, separators=(',', ':'),
                                     ensure_ascii=True).encode()).hexdigest()



class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def read_feed(path, url, token):
    if url:
        parsed = urlsplit(url)
        if (parsed.scheme != 'https' or not parsed.hostname or parsed.username is not None
                or parsed.query or parsed.fragment or parsed.path != '/api/home-selector/speed'
                or len(token) < 32 or not all(33 <= ord(c) <= 126 for c in token)):
            raise ValueError('invalid central speed source')
        request = Request(url, headers={'Authorization': 'Bearer ' + token})
        with build_opener(ProxyHandler({}), NoRedirect).open(request, timeout=4) as response:
            return response.read(MAX_PAYLOAD + 1)
    if path:
        with Path(path).open('rb') as source:
            return source.read(MAX_PAYLOAD + 1)
    return b''


def load_trials(path, now, *, url='', token=''):
    try:
        body = read_feed(path, url, token)
        if len(body) > MAX_PAYLOAD:
            return {}
        payload = json.loads(body)
        if (payload.get('version') != 1 or payload.get('carrier') not in ('unicom', 'external_reference')
                or payload.get('source') != SOURCE):
            return {}
        results = {}
        for trial in payload['trials']:
            at, group, template = trial['at'], trial['group'], trial['template']
            if (type(at) is not int or not 0 <= now - at < FRESH_SECONDS
                    or group not in {p + '-' + c for p in ('vless', 'vmess')
                                     for c in ('HK', 'JP', 'SG', 'GB', 'US')}
                    or len(template) != 64 or not all(c in '0123456789abcdef' for c in template)):
                continue
            pair = tuple(trial['pair'])
            if len(pair) != 2 or len(set(pair)) != 2:
                continue
            if not all(ipaddress.IPv4Address(ip).is_global
                       and not ipaddress.IPv4Address(ip).is_multicast for ip in pair):
                continue
            samples = trial['samples']  # chronological A, B, B, A
            if len(samples) != 4 or any(
                    s.get('outcome') != 'complete' or s.get('status') != 200
                    or s.get('bytes') != BYTES or type(s.get('duration_ms')) is not int
                    or not 0 < s['duration_ms'] <= 15000 for s in samples):
                continue
            rates = dict(zip(pair, (BYTES * 1000 / max(samples[i]['duration_ms'] for i in ids)
                                    for ids in ((0, 3), (1, 2)))))
            key = (group, template, frozenset(pair))
            old = results.get(key)
            if old is None or old[0] < at:
                results[key] = (at, rates, payload['carrier'])
        return results
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        return {}


def reuse_trial(ranking, verified, trials):
    # Strict local 204 and existing order first. Only use central throughput
    # to compare an incumbent and a near-latency challenger with equal success.
    if len(ranking) < 2 or not trials:
        return ranking
    first, second = (verified[ip] for ip in ranking[:2])
    if first['current'] not in ranking[:2]:
        return ranking
    a, b = first.get('samples', []), second.get('samples', [])
    if len(a) < 4 or len(a) != len(b):
        return ranking
    p50a, p50b = statistics.median(a), statistics.median(b)
    if abs(p50a - p50b) > max(40, .2 * min(p50a, p50b)):
        return ranking
    if abs(max(a) - max(b)) > max(80, .25 * min(max(a), max(b))):
        return ranking
    evidence = trials.get((first['key'], template_id(first['node']), frozenset(ranking[:2])))
    if not evidence:
        return ranking
    at, rates, carrier = evidence
    for row in (first, second):
        row.update(central_bytes_per_second=round(rates[row['ip']]),
                   central_speed_at=at, central_speed_source=SOURCE, central_speed_carrier=carrier)
    # An unrelated egress is deliberately a weaker signal than matching Unicom.
    threshold = 1.5 if carrier == 'external_reference' else 1.2
    if rates[second['ip']] >= max(1024 * 1024, threshold * rates[first['ip']]):
        return [ranking[1], ranking[0], *ranking[2:]]
    return ranking
