import argparse
import base64
import ipaddress
import json
import os
import sys
from datetime import datetime, timezone
from pathlib import Path
from tempfile import NamedTemporaryFile
from urllib.error import HTTPError
from urllib.parse import parse_qs, quote, unquote, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


REGIONS = {"HK": "香港", "GB": "英国", "SG": "新加坡", "JP": "日本", "US": "美国"}
LINES = {"telecom": "电信", "unicom": "联通"}


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def fetch(url, headers=None, patch=None):
    request = Request(url, headers={"User-Agent": "Mozilla/5.0", **(headers or {})})
    if patch is not None:
        request.method = "PATCH"
        request.add_header("Content-Type", "application/json")
        request.data = json.dumps(patch).encode()
    with build_opener(NoRedirect).open(request, timeout=15) as response:
        return response.read().decode()


def check(condition, message):
    if not condition:
        raise ValueError(message)


def address(value):
    ip = ipaddress.IPv4Address(value)
    check(ip.is_global and not ip.is_multicast, "invalid entry IP")
    return str(ip)


def decode(row, code):
    sni = code.lower() + "."
    if row.startswith("vmess://"):
        node = json.loads(base64.b64decode(row[8:] + "==="))
        check(node["net"] == "ws" and node["tls"] == "tls" and node["host"].startswith("tunnel-" + sni)
              and node.get("sni", node["host"]) == node["host"], "unexpected VMess template")
        name, server = node.pop("ps"), node.pop("add")
        return name, server, node
    uri = urlsplit(row)
    params = parse_qs(uri.query)
    check(uri.scheme == "vless" and uri.username and uri.port and params.get("type") == ["grpc"]
          and params.get("security") == ["tls"] and params["sni"][0].startswith(sni), "unexpected VLESS template")
    return unquote(uri.fragment), uri.hostname, uri._replace(netloc=uri.netloc.rsplit("@", 1)[0] + "@", fragment="")


def encode(template, name, ip):
    if isinstance(template, dict):
        data = json.dumps(dict(template, ps=name, add=ip), ensure_ascii=False, separators=(",", ":"))
        return "vmess://" + base64.b64encode(data.encode()).decode()
    uri, port = template
    return uri._replace(netloc=uri.netloc + ip + ":" + str(port), fragment=quote(name, safe="")).geturl()


def rewrite(content, code, rankings):
    rows = content.splitlines()
    replacements = {}
    entries = {}
    for protocol in ("vless", "vmess"):
        countries = rankings[protocol]
        entries[protocol] = {}
        indices = [index for index, row in enumerate(rows) if row.startswith(protocol + "://")]
        check(len(indices) in (1, 2), "unexpected template count")
        previous = {}
        for index in indices:
            name, server, template = decode(rows[index], code)
            if protocol == "vless":
                template = template, urlsplit(rows[index]).port
            base, _, suffix = name.rpartition("-")
            if len(indices) == 1:
                check(suffix not in LINES.values(), "incomplete carrier pair")
                base = name
            else:
                check(suffix in LINES.values() and suffix not in previous, "unexpected carrier pair")
                previous[suffix] = address(server)
            if index == indices[0]:
                original = base, template
            check((base, template) == original, "carrier templates differ")
        for index in indices:
            replacements[index] = []
        for key, label in LINES.items():
            ranked = countries[code][key]
            fallback = countries["HK"][key]
            check(isinstance(ranked, list) and isinstance(fallback, list), "invalid ranking")
            if ranked:
                ip, source = address(ranked[0]), code
            elif label in previous:
                ip, source = previous[label], "keep"
            else:
                check(key != "unicom" or not countries[code].get("home_managed"), "missing home entry")
                check(fallback, "no initial carrier IP")
                ip, source = address(fallback[0]), "HK"
            entries[protocol][key] = ip, source
            replacements[indices[0]].append(encode(template, base + "-" + label, ip))
    result = "\n".join(line for index, row in enumerate(rows) for line in replacements.get(index, [row]))
    return result, entries


def preferred():
    token = os.environ["PREFERRED_IP_TOKEN"]
    check(len(token) >= 32, "missing preferred token")
    rankings = {}
    for protocol in ("vless", "vmess"):
        data = json.loads(fetch("http://127.0.0.1:3000/api/available-ips/preferred?protocol=" + protocol,
                                {"Authorization": "Bearer " + token}))
        check(data.get("protocol") == protocol, "unexpected ranking protocol")
        rankings[protocol] = data["countries"]
    return rankings


def sync(rankings, apply, snapshot=None):
    base = os.environ["SUB_STORE_API"].rstrip("/")
    check(urlsplit(base).scheme == "https" and urlsplit(base).hostname == "sub.bycn.de", "invalid store")

    def sub(name, patch=None):
        response = json.loads(fetch(base + "/api/sub/" + quote(name, safe=""), patch=patch))
        check(response["status"] == "success", "Sub-Store rejected request")
        return response.get("data")

    pending = {}
    published = {"vless": {}, "vmess": {}}
    for code, region in REGIONS.items():
        name = region + "优选"
        item = sub(name)
        check(item["source"] == "local" and item["name"] == name, "unexpected subscription")
        content, entries = rewrite(item["content"], code, rankings)
        for protocol, lines in entries.items():
            published[protocol][code] = {line: ip for line, (ip, _) in lines.items()}
        if content != item["content"]:
            pending[name] = item, content
        print(code, entries, "update" if name in pending else "unchanged", flush=True)
    if not apply:
        return
    for name, (item, content) in pending.items():
        check(sub(name) == item, "subscription changed during sync")
        try:
            sub(name, {"name": name, "content": content})
        except (OSError, ValueError):
            if sub(name)["content"] != content:
                raise
        check(sub(name)["content"] == content, "subscription verification failed")
    if snapshot:
        with NamedTemporaryFile(mode="w", dir=snapshot.parent, delete=False) as output:
            json.dump(dict(verified_at=datetime.now(timezone.utc).isoformat(), nodes=published), output)
        temp = Path(output.name)
        temp.chmod(0o644)
        temp.replace(snapshot)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--apply", action="store_true")
    parser.add_argument("--stdin", action="store_true")
    parser.add_argument("--snapshot", type=Path)
    args = parser.parse_args()
    try:
        sync(json.load(sys.stdin) if args.stdin else preferred(), args.apply, args.snapshot)
    except Exception as error:
        detail = error.code if isinstance(error, HTTPError) else type(error).__name__
        sys.exit(f"preferred sync failed: {detail}")
