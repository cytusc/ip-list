import ipaddress
import json
import os
import socket
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import yaml


def probe(*args):
    return subprocess.check_output([Path(__file__).with_name('probe'), *map(str, args)], text=True).strip()


def groups(nodes, previous, active):
    for protocol, network, prefix in [('vless', 'grpc', ''), ('vmess', 'ws', 'tunnel-')]:
        for country in ('HK', 'JP', 'SG', 'GB', 'US'):
            host = prefix + country.lower() + '.062101.xyz'
            pair = [n for n in nodes if n['type'] == protocol and n.get('servername') == host
                    and n.get('network') == network and n.get('tls') and n['port'] == 443]
            template, = [n for n in pair if n['name'].endswith('-联通')]
            key = protocol + '-' + country
            hosts = {country.lower() + '.062101.xyz', 'tunnel-' + country.lower() + '.062101.xyz'}
            pool = [n['server'] for n in nodes if n.get('servername') in hosts
                    and n['type'] in ('vless', 'vmess') and n['port'] == 443] + previous.get(key, [])
            current = active.get(template['name'], template['server'])
            for ip in dict.fromkeys([current, *pool]):
                addr = ipaddress.IPv4Address(ip)
                if not addr.is_global or addr.is_multicast:
                    raise ValueError('invalid entry')
                yield dict(key=key, ip=ip, current=current, node=dict(template, server=ip))


def handshake(row):
    row['tcp'] = float(probe(row['ip'], 'tls', row['node']['servername']))


def measure(row):
    result = probe(row['port'], 'test', row['tcp'])
    points, _, detail = result.partition(' ')
    samples, _, exit_code = detail.partition(']')
    row.update(samples=json.loads(samples + ']'), exit=exit_code.strip(), score=float(points))


def rank(rows, country):
    valid = [r for r in rows if r.get('score') and r['exit'] == country]
    valid.sort(key=lambda r: -r['score'])
    for row in valid:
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


def run(rows):
    with ThreadPoolExecutor(6) as pool:
        list(pool.map(handshake, rows))
    config = {'interface-name': 'eth0', 'ipv6': False, 'log-level': 'error',
              'proxies': [], 'listeners': [], 'rules': ['MATCH,REJECT']}
    ready = [r for r in rows if r['tcp'] > 0 or r['required']]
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
        rankings = {'vless': {}, 'vmess': {}}
        for key in dict.fromkeys(r['key'] for r in rows):
            protocol, country = key.split('-')
            chosen = rank([r for r in rows if r['key'] == key], country)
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
    state = Path(os.environ['STATE_DIRECTORY']) / 'result.json'
    prior = json.loads(state.read_text())['pool'] if state.exists() else {}
    local = provider.with_name('local')
    active = {n['name']: n['server'] for n in yaml.safe_load(local.read_text())['proxies']} if local.exists() else {}
    rows = list(groups(yaml.safe_load(provider.read_text())['proxies'], prior, active))
    if region != 'all':
        rows = [r for r in rows if r['key'].split('-')[1] == region]
        if not rows:
            raise ValueError('unknown region')
        state = Path('regional.json')
    for row in rows:
        row['required'] = row['ip'] == row['current'] or row['ip'] in prior.get(row['key'], [])
    rankings = run(rows)
    retained = {}
    for protocol, countries in rankings.items():
        for country, entries in countries.items():
            key = protocol + '-' + country
            retained[key] = entries['unicom'] or prior.get(key, [])
    for row in rows:
        del row['node']
    result = dict(timestamp=int(time.time()), rankings=rankings, pool=retained, measurements=rows)
    tmp = state.with_suffix('.tmp')
    tmp.write_text(json.dumps(result))
    tmp.replace(state)
