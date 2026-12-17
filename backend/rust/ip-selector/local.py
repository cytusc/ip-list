import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

import yaml

sys.path.insert(0, '/usr/local/lib/home-guard')
import guard

BASE = Path('/var/lib/bowel/core')
SOURCE = BASE.parent / 'providers/d3c9d9.txt'
LOCAL = BASE / 'local-selector.yaml'
POOL = BASE / 'selector-pool.json'
CONFIRMATIONS = BASE / 'selector-confirmations.json'
PUBLISHED = BASE / 'selector-active.json'
MAIN = BASE / 'mihomo.sock'
CHECK = 'https://www.gstatic.com/generate_204'
PROVIDER = 'providers/proxies/p-d3c9d9'


def save(path, data):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(data)
    os.replace(f.name, path)


def entries(data):
    nodes = yaml.safe_load(data)['proxies']
    result = {n['name']: n for n in nodes}
    if len(nodes) != len(result):
        raise ValueError('duplicate node')
    return result


def key(node):
    if node['type'] in ('vless', 'vmess') and node['name'].endswith('-联通'):
        country = node['servername'].split('.')[0].removeprefix('tunnel-').upper()
        if country in ('HK', 'JP', 'SG', 'GB', 'US'):
            return node['type'] + '-' + country


def config():
    data = yaml.safe_load((BASE / 'config.yaml').read_bytes())
    provider = data['proxy-providers']['p-d3c9d9']
    if provider['type'] != 'file' or Path(provider['path']) != SOURCE:
        raise ValueError('unexpected Bowel provider')
    provider['path'] = str(LOCAL)
    provider['health-check']['url'] = CHECK
    return data, provider['override']['additional-suffix']


def reload_config(sock, data):
    subprocess.run(['curl', '-q', '-fsS', '--unix-socket', str(sock), '--max-time', '45',
                    '-X', 'PUT', '--data-binary', '@-', 'http://localhost/configs?force=true'],
                   input=json.dumps(data).encode(), stdout=subprocess.DEVNULL, check=True)


def refresh(sock, payload=None):
    if payload is None:
        guard.api(PROVIDER, 'PUT', sock=str(sock))
    else:
        selections = {name: group['now'] for name, group in guard.api('proxies', sock=str(sock))['proxies'].items()
                      if group['type'] == 'Selector'}
        reload_config(sock, {'payload': json.dumps(payload, ensure_ascii=False)})
        live = guard.api('proxies', sock=str(sock))['proxies']
        for name, target in selections.items():
            if name in live and target in live[name]['all'] and live[name]['now'] != target:
                guard.api('proxies/' + quote(name, safe=''), 'PUT', {'name': target}, sock=str(sock))


def readback(sock, names, suffix):
    provider = guard.api(PROVIDER, sock=str(sock))
    if provider['testUrl'] != CHECK or {n['name'] for n in provider['proxies']} != {n+suffix for n in names}:
        raise RuntimeError('unexpected live provider')
    return provider


def healthy(sock, name):
    target = 'https://www.google.com/generate_204?ip_list_publish=1'
    query = urlencode(dict(url=target, timeout=3000, expected=204))
    path = PROVIDER + '/' + quote(name, safe='')
    try:
        previous = guard.api(path, sock=str(sock)).get('extra', {}).get(target, {}).get('history') or []
        delay = guard.api(path + '/healthcheck?' + query, sock=str(sock)).get('delay', 0)
        state = guard.api(path, sock=str(sock))['extra'][target]
        latest = state['history'][-1]
        # Mihomo can return a numeric delay on unexpected HTTP status.
        return (delay > 0 and state['alive'] is True and latest['delay'] == delay
                and (not previous or latest['time'] != previous[-1]['time']))
    except (OSError, KeyError, IndexError, TypeError):
        return False


def sync_guard():
    subprocess.run(['python3', '/usr/local/lib/home-guard/prepare.py'], check=True, timeout=8)
    guard.api('configs?force=true', 'PUT', {'path': '/run/home-guard/config.yaml'}, sock=guard.RESCUE)


class EntryVerificationFailed(RuntimeError):
    pass


class PublicationRollbackFailed(RuntimeError):
    pass


def publish(path, sock, payload, suffix, nodes, changed, attach):
    previous = path.read_bytes()
    output = json.dumps(dict(proxies=list(nodes.values())), ensure_ascii=False).encode()
    if not attach and entries(previous) == nodes:
        return
    save(path, output)
    try:
        refresh(sock, payload if attach else None)
        readback(sock, nodes, suffix)
        for name in changed:
            if not any(healthy(sock, name + suffix) for _ in range(2)):
                raise EntryVerificationFailed('entry verification failed: ' + name)
        if sock == MAIN:
            sync_guard()
        print('verified local provider', len(nodes), 'changed', changed, flush=True)
    except Exception:
        try:
            save(path, previous)
            if attach:
                reload_config(sock, {'path': str(BASE / 'config.yaml')})
            else:
                refresh(sock)
                readback(sock, entries(previous), suffix)
            if sock == MAIN:
                sync_guard()
        except Exception as rollback_error:
            raise PublicationRollbackFailed('local selector rollback not verified') from rollback_error
        raise


def reserve_choices(pool, current):
    """An old pool has no per-address freshness: it is only a set of candidates."""
    if not isinstance(pool, list):
        return []
    choices = []
    for value in pool[:3]:
        if not isinstance(value, str):
            continue
        try:
            ip = ipaddress.IPv4Address(value)
        except ValueError:
            continue
        if ip.is_global and not ip.is_multicast and value != current and value not in choices:
            choices.append(value)
    return choices


def failover(nodes, name, pool, install):
    node = nodes[name]
    current = node['server']
    if node.get('skip-cert-verify'):
        return None
    rejected = set()
    for candidate in reserve_choices(pool, current):
        node['server'] = candidate
        try:
            install(nodes, [name])
        except EntryVerificationFailed:
            # publish has already restored and verified the previous provider.
            rejected.add(candidate)
            node['server'] = current
            continue
        except Exception:
            node['server'] = current
            raise
        # A disallowed or failed current is never added back to the reserve list.
        return [candidate, *(ip for ip in reserve_choices(pool, current)
                             if ip != candidate and ip not in rejected)]
    return None


def confirm_change(pending, group, node, current, candidate, timestamp):
    if current == candidate:
        pending.pop(group, None)
        return True
    template = {k: v for k, v in node.items() if k != 'server'}
    digest = hashlib.sha256(json.dumps(template, sort_keys=True).encode()).hexdigest()
    identity = [current, candidate, digest]
    previous = pending.get(group, {})
    if (previous.get('identity') == identity
            and 0 < timestamp - previous.get('timestamp', timestamp) <= 6 * 3600):
        pending.pop(group, None)
        return True
    pending[group] = dict(identity=identity, timestamp=timestamp)
    return False


def apply(mode, region='all'):
    payload, suffix = config()
    raw = SOURCE.read_bytes()
    nodes = entries(raw)
    if not LOCAL.exists():
        save(LOCAL, raw)
    old = entries(LOCAL.read_bytes())
    pool = json.loads(POOL.read_bytes()) if POOL.exists() else {}
    attach = guard.api(PROVIDER)['testUrl'] != CHECK
    changed = []
    emergency = None
    attested = set()
    enforce_confirmations = mode == 'measured' and os.environ.get('IP_SELECTOR_CONFIRM_V2') == '1'
    confirmations = json.loads(CONFIRMATIONS.read_bytes()) if enforce_confirmations and CONFIRMATIONS.exists() else {}
    if mode == 'measured':
        credentials = Path(os.environ['CREDENTIALS_DIRECTORY'])
        if (credentials / 'provider').read_bytes() != raw:
            raise RuntimeError('subscription refreshed during measurement')
        path = Path('/var/lib/ip-selector/result.json') if region == 'all' else Path('regional.json')
        result = json.loads(path.read_bytes())
        if not 0 <= time.time() - result['timestamp'] < 120:
            raise RuntimeError('outdated measurements')
    for name, node in nodes.items():
        group = key(node)
        if not group or name not in old:
            continue
        current = old[name]['server']
        node['server'] = current
        if mode == 'measured':
            protocol, country = group.split('-')
            if region not in ('all', country):
                continue
            ranked = result['rankings'][protocol].get(country, {}).get('unicom', [])
            sampled = [r for r in result['measurements'] if r['key'] == group]
            if ranked and sampled and sampled[0]['current'] == current:
                allowed = {r['ip'] for r in sampled if r.get('verified') and r.get('exit') == country}
                if len(ranked) > 3 or not set(ranked) <= allowed:
                    raise ValueError('invalid ranking')
                pool[group] = [ip for ip in ranked if not any(r['ip'] == ip and r.get('imported') for r in sampled)]
                current_evidence = next((r for r in sampled if r['ip'] == current), None)
                # A missing current sample is not proof of failure. A measured
                # but invalid current is restored by the verified rescue lane.
                needs_confirmation = not current_evidence or current in allowed
                if not enforce_confirmations or not needs_confirmation or confirm_change(
                        confirmations, group, node, current, ranked[0], result['timestamp']):
                    node['server'] = ranked[0]
                    attested.add(name)
                else:
                    # Keep an independently verified incumbent publishable while
                    # the next independent round confirms the challenge.
                    if current in allowed:
                        attested.add(name)
                    print(group, 'keeping current pending second measurement', flush=True)
            elif enforce_confirmations:
                confirmations.pop(group, None)
        elif mode == group:
            if emergency is not None:
                raise ValueError('ambiguous failover group')
            emergency = name
        addr = ipaddress.IPv4Address(node['server'])
        if not addr.is_global or addr.is_multicast:
            raise ValueError('invalid local IP')
        if node != old[name]:
            changed.append(name)
    if SOURCE.read_bytes() != raw:
        raise RuntimeError('subscription changed')
    if mode == 'sync' and not attach and nodes == old and LOCAL.stat().st_mtime_ns > Path('/run/home-guard/config.yaml').stat().st_mtime_ns:
        sync_guard()
    def install(entries_to_publish, changed_names):
        if SOURCE.read_bytes() != raw:
            raise RuntimeError('subscription changed')
        publish(LOCAL, MAIN, payload, suffix, entries_to_publish, changed_names, attach)

    if emergency is not None:
        if attach:
            # This path only swaps entries on an already attached provider.
            # A separate normal reconciliation owns initial attachment.
            return
        # Each reserve is validated and rolled back independently. Do not write
        # active/pool markers when all candidates fail or rollback is uncertain.
        reserves = failover(nodes, emergency, pool.get(mode, []), install)
        if reserves is None:
            return
        pool[mode] = reserves
        changed.append(emergency)
    else:
        install(nodes, changed)
    save(POOL, json.dumps(pool).encode())
    if enforce_confirmations:
        save(CONFIRMATIONS, json.dumps(confirmations).encode())
    # Only advertise entries after the local publication and its rollback checks.
    active = json.loads(PUBLISHED.read_bytes()) if PUBLISHED.exists() else {}
    for name, node in nodes.items():
        group = key(node)
        if not group:
            continue
        ip = node['server']
        if mode == 'measured':
            protocol, country = group.split('-')
            if region not in ('all', country) or name not in old:
                continue
            if name not in attested:
                continue
        elif mode != group or name not in changed:
            continue
        active[group] = dict(ip=ip, timestamp=int(time.time()))
    current = {key(n): n['server'] for n in nodes.values() if key(n)}
    active = {g: row for g, row in active.items() if current.get(g) == row['ip']}
    save(PUBLISHED, json.dumps(active).encode())


if __name__ == '__main__':
    mode = sys.argv[1]
    try:
        with open('/run/ip-selector-publish.lock', 'w') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            apply(*sys.argv[1:])
    finally:
        if mode.startswith(('vmess-', 'vless-')):
            region = mode.split('-')[1]
            if region in ('HK', 'JP', 'SG', 'GB', 'US'):
                subprocess.run(['systemctl', 'start', '--no-block', f'ip-selector@{region}.service'], check=True)
