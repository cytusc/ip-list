import argparse
import ipaddress
import json
import socket
import sys
import time
from http.client import HTTPConnection, HTTPException
from pathlib import Path


def attach_quality(data):
    # Confirm changes on independent server checks. Older APIs only expose the probe time.
    countries = data["countries"]
    quality = data.get("quality") or {}
    if not isinstance(quality, dict):
        return countries
    for group in countries.values():
        if not isinstance(group, dict):
            continue
        for carrier in ("telecom", "unicom"):
            ranked = group.get(carrier, [])
            if not isinstance(ranked, list) or len(ranked) != 1 or not isinstance(ranked[0], str):
                continue
            by_carrier = quality.get(ranked[0])
            profile = by_carrier.get(carrier, {}) if isinstance(by_carrier, dict) else {}
            if isinstance(profile, dict) and all(profile.get(key) is True for key in ("online", "fresh", "http_204_verified")):
                group[carrier + "_measured_at"] = profile.get("server_checked_at", profile.get("measured_at"))
    return countries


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
    if data.get("protocol") != protocol or not isinstance(data.get("countries"), dict):
        raise ValueError("unexpected ranking protocol")
    return attach_quality(data)


def home_rankings():
    with socket.create_connection(("100.64.0.2", 28199), timeout=5) as connection, connection.makefile("rb") as stream:
        try:
            result = json.loads(stream.read(65536))
        except json.JSONDecodeError as error:
            raise ValueError("invalid home snapshot") from error
    if not isinstance(result, dict):
        raise ValueError("invalid home snapshot")
    return result


def rankings(home):
    try:
        measured = home_rankings() if home else {}
    except (OSError, ValueError):
        print("home measurement unavailable, retaining Unicom entries", file=sys.stderr)
        measured = {}
    result = {}
    for protocol in ("vless", "vmess"):
        try:
            countries = read_local(protocol)
        except (OSError, HTTPException, RuntimeError, ValueError, KeyError):
            if not home:
                raise
            print("local ranking unavailable, checking existing Telecom entries", file=sys.stderr)
            countries = {}
        if home:
            for code in ("HK", "JP", "SG", "GB", "US"):
                group = protocol + "-" + code
                entries = countries.setdefault(code, {"telecom": []})
                entries["unicom"] = []
                entries["home_managed"] = True
                try:
                    row = measured[group]
                    ip = ipaddress.IPv4Address(row["ip"])
                    # Four hours between daytime runs, plus one hour for scheduling delays.
                    if ip.is_global and not ip.is_multicast and 0 <= time.time() - row["timestamp"] <= 18000:
                        entries["unicom"] = [str(ip)]
                except (KeyError, TypeError, ValueError, OverflowError):
                    continue
        result[protocol] = countries
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--home", action="store_true")
    json.dump(rankings(parser.parse_args().home), sys.stdout)
