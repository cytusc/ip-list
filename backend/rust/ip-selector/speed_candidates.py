"""Serve active local entries and verified candidate pairs over the existing private socket."""
import ipaddress
import json
import os
import socket
import time
from pathlib import Path

GROUPS = {p + '-' + c for p in ('vless', 'vmess') for c in ('HK', 'JP', 'SG', 'GB', 'US')}


def candidate_pairs(active, measurement, now):
    stamp = measurement.get('timestamp')
    if type(stamp) is not int or not 0 <= now - stamp <= 5400:
        return {}
    seen = {}
    for row in measurement.get('measurements', []):
        key, ip = row.get('key'), row.get('ip')
        if (key not in GROUPS or row.get('verified') is not True or row.get('exit') != key[-2:]
                or len(row.get('samples', [])) < 4):
            continue
        addr = ipaddress.IPv4Address(ip)
        if addr.is_global and not addr.is_multicast:
            seen.setdefault(key, set()).add(ip)
    pairs = {}
    for key, addresses in seen.items():
        primary = active.get(key, {}).get('ip')
        protocol, country = key.split('-')
        ranked = measurement.get('rankings', {}).get(protocol, {}).get(country, {}).get('unicom', [])
        if primary not in addresses or primary not in ranked:
            continue
        challenger = next((ip for ip in ranked if ip != primary and ip in addresses), None)
        if challenger:
            pairs[key] = [primary, challenger]
    return {'at': stamp, 'pairs': pairs}


if __name__ == '__main__':
    if socket.socket(fileno=0).getpeername()[0] == '100.64.0.11':
        directory = Path(os.environ['CREDENTIALS_DIRECTORY'])
        active = json.loads((directory / 'result').read_bytes())
        try:
            measurement = json.loads((directory / 'measurement').read_bytes())
            extra = candidate_pairs(active, measurement, int(time.time()))
        except (OSError, ValueError, TypeError, AttributeError, KeyError):
            extra = {}
        print(json.dumps(dict(active, _speed_candidates=extra)))
