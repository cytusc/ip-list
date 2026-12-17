import hashlib
import ipaddress
import json
import os
import socket
import statistics
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

import yaml

# systemd invokes Python with -I; load only this installed sibling.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from central_speed import load_trials, reuse_trial


COUNTRIES = ('HK', 'JP', 'SG', 'GB', 'US')
FULL_DOWNLOAD_BYTES = 4 * 1024 * 1024
COMPARE_SOURCE = 'cloudflare-4mib-v1'
COMPARE_FRESH = 6 * 3600


def public_ip(value):
    ip = ipaddress.IPv4Address(value)
    if not ip.is_global or ip.is_multicast:
        raise ValueError('invalid entry')
    return str(ip)


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def read_candidates():
    url = os.environ.get('IP_SELECTOR_CANDIDATE_URL', '')
    token = os.environ.get('IP_SELECTOR_CANDIDATE_TOKEN', '')
    if not url and not token:
        return {}
    try:
        parsed = urlsplit(url)
        if (parsed.scheme != 'https' or not parsed.hostname or parsed.username is not None
                or parsed.query or parsed.fragment or parsed.path != '/api/home-selector/candidates'
                or len(token) < 32 or not all(33 <= ord(c) <= 126 for c in token)):
            raise ValueError('invalid home candidate source')
        request = Request(url, headers={'Authorization': 'Bearer ' + token})
        with build_opener(ProxyHandler({}), NoRedirect).open(request, timeout=5) as response:
            payload = json.loads(response.read(4096))
        if not 0 <= time.time() - payload['generated_at'] <= 120:
            raise ValueError('expired home candidates')
        candidates = payload['countries']
        if not isinstance(candidates, dict) or not candidates.keys() <= set(COUNTRIES):
            raise ValueError('invalid home candidate groups')
        result = {}
        for country, ips in candidates.items():
            if not isinstance(ips, list) or len(ips) > 2:
                raise ValueError('too many home candidates')
            result[country] = list(dict.fromkeys(public_ip(ip) for ip in ips))
        return result
    except (OSError, ValueError, TypeError, KeyError, OverflowError):
        print('approved candidate source unavailable; no additional entries', file=sys.stderr, flush=True)
        return {}


def probe(*args):
    return subprocess.check_output([Path(__file__).with_name('probe'), *map(str, args)], text=True).strip()


def groups(nodes, previous, active, candidates, external, region='all'):
    for protocol, network, prefix in [('vless', 'grpc', ''), ('vmess', 'ws', 'tunnel-')]:
        for country in COUNTRIES if region == 'all' else (region,):
            host = prefix + country.lower() + '.062101.xyz'
            pair = [n for n in nodes if n['type'] == protocol and n.get('servername') == host
                    and n.get('network') == network and n.get('tls') and n['port'] == 443]
            unicom = [n for n in pair if n['name'].endswith('-联通')]
            if not unicom:
                continue
            template, = unicom
            key = protocol + '-' + country
            hosts = {country.lower() + '.062101.xyz', 'tunnel-' + country.lower() + '.062101.xyz'}
            existing = [n['server'] for n in nodes if n.get('servername') in hosts
                    and n['type'] in ('vless', 'vmess') and n['port'] == 443] + previous.get(key, [])
            current = active.get(template['name'], template['server'])
            approved = [] if template.get('skip-cert-verify') else candidates.get(country, [])
            imported = set(external.get(key, ())) | (set(approved) - {current, *existing})
            for ip in dict.fromkeys([current, *existing, *approved]):
                is_imported = ip in imported
                if is_imported and ip not in approved:
                    continue
                yield dict(key=key, ip=public_ip(ip), current=current, imported=is_imported,
                           node=dict(template, server=ip))


def handshake(row):
    row['tcp'] = float(probe(row['ip'], 'tls', row['node']['servername']))


def measure(row):
    result = probe(row['port'], 'test', row['tcp'])
    points, _, detail = result.partition(' ')
    samples, _, exit_code = detail.partition(']')
    paired = json.loads(samples + ']')
    row.update(samples=paired, success_rate=len(paired) / 5, exit=exit_code.strip(), score=float(points),
               p50_ms=statistics.median(paired) if paired else None, worst_ms=max(paired) if paired else None)


def rank(rows, country, *, latency_only=False):
    valid = [r for r in rows if r.get('score') and r['exit'] == country]
    valid.sort(key=lambda r: -r['score'])
    for row in valid:
        if latency_only:
            # No download was attempted; do not report zero throughput.
            row['bytes_per_second'] = None
        else:
            row['bytes_per_second'] = float(probe(row['port'], 'download', 524288 // len(valid)))
            row['score'] += 5 * min(1, row['bytes_per_second'] / 1048576)
        row['verified'] = probe(row['port'], 'check') == 'true'
    live = sorted((r for r in valid if r['verified']), key=lambda r: -r['score'])
    for r in live:
        if r['ip'] == r['current'] and live[0]['score'] < 1.2 * r['score']:
            live.remove(r)
            live.insert(0, r)
            break
    return [r['ip'] for r in live[:3]]


def rank_for_comparison(rows, country):
    # Preserve the baseline rank when comparisons are off. Once enabled,
    # never let a sub-MiB transfer buy its way into a candidate ranking.
    candidates = [r for r in rows if r.get('score', 0) > 0 and r['exit'] == country]
    for row in candidates:
        row['verified'] = probe(row['port'], 'check') == 'true'
    live = sorted((r for r in candidates if r['verified']),
                  key=lambda r: (-len(r['samples']), -r['score'], r['ip']))
    if not live:
        return []
    current = next((r for r in live if r['ip'] == r['current']), None)
    if current and live[0] is not current and len(live[0]['samples']) == len(current['samples']):
        if live[0]['score'] < 1.2 * current['score']:
            live.remove(current)
            live.insert(0, current)
    return [r['ip'] for r in live[:3]]


def download_sample(row):
    try:
        status, size, millis, outcome = probe(row['port'], 'download-full').split()
        status, size, millis = int(status), int(size), int(millis)
        if not (status == 0 or 100 <= status <= 599) or not 0 <= size <= FULL_DOWNLOAD_BYTES or not 0 <= millis <= 15000:
            raise ValueError('invalid full download')
        if outcome not in {'complete', 'short', 'timeout', 'rate_limited', 'target', 'transport', 'probe'}:
            raise ValueError('unknown download outcome')
        if outcome == 'complete' and (size != FULL_DOWNLOAD_BYTES or status != 200 or millis <= 0):
            outcome = 'short'
        return dict(status=status, bytes=size, duration_ms=millis, outcome=outcome)
    except (OSError, subprocess.CalledProcessError, ValueError):
        return dict(status=0, bytes=0, duration_ms=0, outcome='probe')


def download_evidence(trials):
    outcomes = {item['outcome'] for item in trials}
    if len(trials) != 2 or not outcomes <= {'complete', 'short', 'timeout'}:
        return 'unconfirmed'
    if outcomes != {'complete'}:
        return 'incomplete'
    return 'passed' if max(item['duration_ms'] for item in trials) <= 4000 else 'below_floor'


def compare_ranked(rows, ranking, state_path, now):
    if not state_path or len(ranking) < 2:
        return ranking
    live = {r['ip']: r for r in rows if r.get('verified')}
    current = live.get(rows[0]['current'])
    if not current:
        return ranking
    challenger = next((live[ip] for ip in ranking if ip in live and ip != current['ip']), None)
    if not challenger or abs(challenger['p50_ms'] - current['p50_ms']) > max(40, .2 * current['p50_ms']):
        return ranking
    template = {k: v for k, v in current['node'].items() if k != 'server'}
    template_hash = hashlib.sha256(json.dumps(template, sort_keys=True).encode()).hexdigest()
    pair = [current['ip'], challenger['ip']]
    group = current['key']
    try:
        state = json.loads(state_path.read_bytes()) if state_path.exists() else {}
        day = now // 86400
        if now < state.get('cooldown_until', 0):
            return ranking
        if state.get('day') != day:
            state = dict(day=day, trials={}, last=state.get('last', {}))
        trials = state['trials']
        trial = trials.get(group)
        if trial and (trial.get('pair') != pair or trial.get('template') != template_hash
                      or not 0 <= now - trial.get('at', 0) < COMPARE_FRESH):
            return ranking
        protocol = group.split('-', 1)[0] + '-'
        if not trial and (len(trials) >= 2 or any(key.startswith(protocol) for key in trials)):
            return ranking
    except (OSError, ValueError, TypeError, KeyError, AttributeError):
        print('comparison state unavailable; using latency ranking', file=sys.stderr, flush=True)
        return ranking

    def persist():
        tmp = state_path.with_suffix('.tmp')
        try:
            tmp.write_text(json.dumps(state), encoding='utf-8')
            tmp.replace(state_path)
            return True
        except OSError:
            print('cannot reserve or record comparison; using latency ranking', file=sys.stderr, flush=True)
            return False

    if not trial:
        trial = dict(pair=pair, template=template_hash, at=now, source=COMPARE_SOURCE, samples=[[], []])
        trials[group] = trial
        state.setdefault('last', {})[group] = now
        # Reserve the daily byte budget before the first request.
        if not persist():
            return ranking
        for index in (0, 1, 1, 0):
            item = download_sample((current, challenger)[index])
            trial['samples'][index].append(item)
            if item['outcome'] == 'rate_limited':
                state['cooldown_until'] = now + 30 * 60
                break
        if not persist():
            return ranking
    for row, samples in zip((current, challenger), trial['samples']):
        row['full_download'] = dict(measured_at=trial['at'], source=trial['source'], samples=samples,
                                    evidence=download_evidence(samples))

    pick = live[ranking[0]]
    other = challenger if pick is current else current
    if (other.get('full_download', {}).get('evidence') == 'passed'
            and pick.get('full_download', {}).get('evidence') in {'below_floor', 'incomplete'}
            and len(other['samples']) >= len(pick['samples'])
            and other['p50_ms'] <= pick['p50_ms'] + max(15, .15 * pick['p50_ms'])
            and other['worst_ms'] <= pick['worst_ms'] + max(30, .15 * pick['worst_ms'])):
        other['selection_reason'] = 'verified_full_download'
        return [other['ip'], *(ip for ip in ranking if ip != other['ip'])][:3]
    return ranking


def comparison_order(groups, path):
    if not path or not path.exists():
        return groups
    try:
        last = json.loads(path.read_bytes()).get('last', {})
        return sorted(groups, key=lambda group: (last.get(group, 0), group))
    except (OSError, ValueError, TypeError, AttributeError):
        return groups


def run(rows, comparison_state=None):
    latency_only = os.environ.get('IP_SELECTOR_LATENCY_ONLY') == '1'
    central_trials = {}
    if latency_only:
        central_trials = load_trials(os.environ.get('IP_SELECTOR_SPEED_FEED'), int(time.time()),
                                     url=os.environ.get('IP_SELECTOR_SPEED_URL', ''),
                                     token=os.environ.get('IP_SELECTOR_SPEED_TOKEN', ''))
    if latency_only:
        # Do not start AB/BA downloads even if comparison was requested.
        comparison_state = None
    rankings = {'vless': {}, 'vmess': {}}
    for row in rows:
        protocol, country = row['key'].split('-')
        rankings[protocol][country] = dict(unicom=[], telecom=[])
    with ThreadPoolExecutor(6) as pool:
        list(pool.map(handshake, rows))
    config = {'interface-name': 'eth0', 'ipv6': False, 'log-level': 'error',
              'proxies': [], 'listeners': [], 'rules': ['MATCH,REJECT']}
    ready = [r for r in rows if r['tcp'] > 0 or r['required']]
    if not ready:
        return rankings
    for port, row in enumerate(ready, 28100):
        name = f'entry-{port}'
        row['port'] = port
        config['proxies'].append(dict(row['node'], name=name))
        config['listeners'].append(dict(name=name, type='socks', listen='127.0.0.1', port=port, proxy=name))
    Path('config.yaml').write_text(json.dumps(config))
    core = subprocess.Popen(['/opt/bowel/bin/mihomo', '-d', os.getcwd()])
    try:
        for _ in range(100):
            if core.poll() is not None:
                raise RuntimeError('measurement core failed')
            try:
                with socket.create_connection(('127.0.0.1', ready[-1]['port']), timeout=.1):
                    break
            except OSError:
                time.sleep(.05)
        else:
            raise TimeoutError('measurement core startup')
        with ThreadPoolExecutor(4) as pool:
            list(pool.map(measure, ready))
        for key in comparison_order(list(dict.fromkeys(r['key'] for r in rows)), comparison_state):
            protocol, country = key.split('-')
            group = [r for r in rows if r['key'] == key]
            if comparison_state:
                chosen = rank_for_comparison(group, country)
                chosen = compare_ranked(group, chosen, comparison_state, int(time.time()))
            else:
                chosen = rank(group, country, latency_only=latency_only)
                chosen = reuse_trial(chosen, {r['ip']: r for r in group if r.get('verified')}, central_trials)
            rankings[protocol][country] = dict(unicom=chosen, telecom=[])
            print(key, chosen, [(r['ip'], len(r.get('samples', [])), r.get('exit'),
                                 round(r.get('score', 0), 1)) for r in rows if r['key'] == key], flush=True)
        if core.poll() is not None:
            raise RuntimeError('measurement core exited')
        return rankings
    finally:
        if core.poll() is None:
            core.terminate()
        core.wait(timeout=5)


if __name__ == '__main__':
    provider = Path(os.environ['CREDENTIALS_DIRECTORY']) / 'provider'
    region = sys.argv[1]
    if region not in ('all', *COUNTRIES):
        raise ValueError('unknown region')
    state = Path(os.environ['STATE_DIRECTORY']) / 'result.json'
    previous = json.loads(state.read_text()) if state.exists() else {}
    prior = previous.get('pool', {})
    approved_state = state.with_name('external.json')
    previous_external = json.loads(approved_state.read_text()) if approved_state.exists() else {}
    local = provider.with_name('local')
    active = {n['name']: n['server'] for n in yaml.safe_load(local.read_text())['proxies']} if local.exists() else {}
    nodes = yaml.safe_load(provider.read_text())['proxies']
    rows = list(groups(nodes, prior, active, read_candidates(), previous_external, region))
    if region != 'all':
        state = Path('regional.json')
    for row in rows:
        row['required'] = row['ip'] == row['current'] or row['ip'] in prior.get(row['key'], [])
    comparison_state = approved_state.with_name('download-comparisons.json') if os.environ.get('IP_SELECTOR_COMPARE_V2') == '1' else None
    rankings = run(rows, comparison_state)
    retained = {}
    external = {}
    for protocol, countries in rankings.items():
        for country, entries in countries.items():
            key = protocol + '-' + country
            imported = {r['ip'] for r in rows if r['key'] == key and r['imported']}
            retained[key] = [ip for ip in (entries['unicom'] or prior.get(key, [])) if ip not in imported]
            if entries['unicom'] and entries['unicom'][0] in imported:
                external[key] = [entries['unicom'][0]]
    # Preserve provenance of installed entries across authorization outages and
    # regional runs, without turning imported backups into permanent candidates.
    current = {n['servername']: active.get(n['name'], n['server']) for n in nodes if n['name'].endswith('-联通')}
    for key, ips in previous_external.items():
        protocol, country = key.split('-')
        host = ('tunnel-' if protocol == 'vmess' else '') + country.lower() + '.062101.xyz'
        address = current.get(host)
        if address in ips and address not in external.get(key, ()):
            external.setdefault(key, []).append(address)
    for row in rows:
        del row['node']
    result = dict(timestamp=int(time.time()), rankings=rankings, pool=retained, measurements=rows)
    staged = approved_state.with_suffix('.tmp')
    staged.write_text(json.dumps(external))
    staged.replace(approved_state)
    tmp = state.with_suffix('.tmp')
    tmp.write_text(json.dumps(result))
    tmp.replace(state)
