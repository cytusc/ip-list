import json
import sys
from http.client import HTTPConnection
from pathlib import Path


def read_local(protocol):
    config = {}
    for row in Path("/etc/ip-list.env").read_text().splitlines():
        key, _, value = row.partition("=")
        if key in ("PREFERRED_IP_TOKEN", "CONTROL_INTERNAL_TOKEN"):
            config[key] = value.strip().strip("'\"")
    if config.get("PREFERRED_IP_TOKEN"):
        connection = HTTPConnection("127.0.0.1", 3000, timeout=15)
        connection.request("GET", "/api/available-ips/preferred?protocol=" + protocol,
                           headers={"Authorization": "Bearer " + config["PREFERRED_IP_TOKEN"]})
    else:
        connection = HTTPConnection("127.0.0.1", 8082, timeout=15)
        connection.request("GET", "/available-ips/preferred?protocol=" + protocol, headers={
            "X-Internal-Auth": config["CONTROL_INTERNAL_TOKEN"],
            "X-Internal-User-ID": "preferred-reader",
        })
    response = connection.getresponse()
    if response.status != 200:
        raise RuntimeError(f"preferred API status {response.status}")
    data = json.load(response)
    if data.get("protocol") != protocol:
        raise ValueError("unexpected ranking protocol")
    return data["countries"]


if __name__ == "__main__":
    json.dump({protocol: read_local(protocol) for protocol in ("vless", "vmess")}, sys.stdout)
