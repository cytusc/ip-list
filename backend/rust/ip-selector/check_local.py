import json
import subprocess
import tempfile
import time
from pathlib import Path

import local


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    sock = root / 'controller.sock'
    path = root / 'provider.yaml'
    source = local.SOURCE.read_bytes()
    path.write_bytes(source)
    data, suffix = local.config()
    provider = data['proxy-providers']['p-d3c9d9']
    provider['path'] = str(path)
    config = {'external-controller-unix': str(sock), 'interface-name': 'eth0',
              'proxy-providers': {'p-d3c9d9': provider}, 'rules': ['MATCH,REJECT'],
              'proxy-groups': [{'name': 'test', 'type': 'select', 'use': ['p-d3c9d9']}]}
    (root / 'config.yaml').write_text(json.dumps(config))
    core = subprocess.Popen(['/opt/bowel/bin/mihomo', '-d', directory])
    try:
        for _ in range(100):
            if sock.exists():
                break
            time.sleep(.05)
        nodes = local.entries(source)
        local.refresh(sock, config)
        local.readback(sock, nodes, suffix)
        name = next(n for n in nodes if local.key(nodes[n]) == 'vmess-HK')
        nodes[name]['server'] = next(n['server'] for n in nodes.values() if local.key(n) == 'vless-HK')
        local.publish(path, sock, config, suffix, nodes, [name], False)
        good = path.read_bytes()
        nodes[name]['server'] = '127.0.0.1'
        nodes[name]['port'] = 1
        try:
            local.publish(path, sock, config, suffix, nodes, [name], False)
        except RuntimeError as error:
            assert 'entry verification failed' in str(error)
        else:
            raise AssertionError('failed to reject broken entry')
        assert path.read_bytes() == good and local.healthy(sock, name + suffix)
        print('isolated provider refresh and rollback OK')
    finally:
        core.terminate()
        core.wait(timeout=5)
