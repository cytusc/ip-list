import argparse
import base64
import hashlib
import ipaddress
import json
import os
import sys
from collections.abc import Set
from contextlib import suppress
from datetime import UTC, datetime
from pathlib import Path
from tempfile import NamedTemporaryFile
from urllib.error import HTTPError
from urllib.parse import parse_qs, quote, unquote, urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

REGIONS = {"HK": "香港", "GB": "英国", "SG": "新加坡", "JP": "日本", "US": "美国"}
LINES = {"telecom": "电信", "unicom": "联通"}
# The home Unicom probe has been retired; keep parsing both legacy carrier
# suffixes so existing subscriptions can be rewritten, but only emit the
# locally maintained Telecom entries.
MAINTAINED_LINES = ("telecom",)
PROTOCOLS = ("vless", "vmess")
PREFERRED_API = "http://127.0.0.1:3000/api/available-ips/preferred"


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def fetch(url, headers=None, patch=None):
    check(urlsplit(url).scheme in {"http", "https"}, "invalid request scheme")
    request = Request(url, headers={"User-Agent": "Mozilla/5.0", **(headers or {})})  # noqa: S310 - restricted to HTTP(S) above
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


def templates(rows, code):
    for protocol in PROTOCOLS:
        indices = [index for index, row in enumerate(rows) if row.startswith(protocol + "://")]
        check(len(indices) in (1, 2), "unexpected template count")
        previous = {}
        original = None
        for index in indices:
            name, server, template = decode(rows[index], code)
            if protocol == "vless":
                template = template, urlsplit(rows[index]).port
            base, _, suffix = name.rpartition("-")
            if suffix in LINES.values():
                check(suffix not in previous, "unexpected carrier pair")
                previous[suffix] = address(server)
            else:
                check(len(indices) == 1, "unexpected carrier pair")
                base = name
            if original is None:
                original = base, template
            check((base, template) == original, "carrier templates differ")
        if original is None:
            raise ValueError("missing template")
        yield protocol, indices, *original, previous


def choices(countries, code, key):
    ranked = countries.get(code, {}).get(key, [])
    check(isinstance(ranked, list) and len(ranked) <= 1, "invalid ranking")
    return [address(ip) for ip in ranked]


class PolicyHold(ValueError):
    pass


class SyncIncomplete(ValueError):
    pass


def confirm_candidate(pending, lane, identity, stamp, now):
    try:
        observed = datetime.fromisoformat(stamp)
        if observed.tzinfo is None:
            raise ValueError("quality timestamp has no timezone")
        received = observed.timestamp()
    except (TypeError, ValueError, OverflowError):
        pending.pop(lane, None)
        return False
    if not 0 <= now - received <= 24 * 3600:
        pending.pop(lane, None)
        return False
    old = pending.get(lane, {})
    if old.get("identity") == identity:
        before = old["observed"]
        if 0 < received - before <= 36 * 3600:
            return True
        if received <= before:
            return False
    pending[lane] = {"identity": identity, "observed": received}
    return False


def rewrite(content, code, rankings, blocked: Set[str] = frozenset(), confirmations=None, now=None):
    rows = content.splitlines()
    replacements = {}
    entries = {}
    for protocol, indices, base, template, previous in templates(rows, code):
        countries = rankings[protocol]
        entries[protocol] = {}
        for index in indices:
            replacements[index] = []
        for key, label in LINES.items():
            if key not in MAINTAINED_LINES:
                continue
            ranked = [ip for ip in choices(countries, code, key) if ip not in blocked]
            fallback = [ip for ip in choices(countries, "HK", key) if ip not in blocked]
            incumbent = previous.get(label)
            home = key == "unicom" and countries.get(code, {}).get("home_managed")
            if ranked:
                ip, source = ranked[0], code
                if confirmations is not None and not home:
                    lane = "/".join((protocol, code, key))
                    if incumbent and incumbent not in blocked and ip != incumbent:
                        stamp = countries[code].get(key + "_measured_at")
                        digest = hashlib.sha256(repr(template).encode()).hexdigest()
                        if not confirm_candidate(confirmations, lane, [incumbent, ip, digest], stamp, now):
                            ip, source = incumbent, "pending_confirmation"
                    else:
                        confirmations.pop(lane, None)
            elif incumbent and incumbent not in blocked:
                if confirmations is not None:
                    confirmations.pop("/".join((protocol, code, key)), None)
                ip, source = incumbent, "keep"
            elif fallback and (not home or incumbent in blocked):
                ip, source = fallback[0], "HK"
            elif incumbent in blocked or previous:
                # Do not include a denied address in a new payload. A surviving
                # carrier retains the template so this lane can be restored later.
                continue
            else:
                raise PolicyHold("no initial carrier IP")
            entries[protocol][key] = ip, source
            replacements[indices[0]].append(encode(template, base + "-" + label, ip))
        if not entries[protocol]:
            raise PolicyHold("no allowed carrier left; keeping template untouched")
    result = "\n".join(line for index, row in enumerate(rows) for line in replacements.get(index, [row]))
    return result, entries


def preferred_query(query):
    token = os.environ.get("PREFERRED_IP_TOKEN", "")
    check(len(token) >= 32 and all(33 <= ord(c) <= 126 for c in token), "missing preferred token")
    return json.loads(fetch(PREFERRED_API + "?" + urlencode(query, doseq=True),
                            {"Authorization": "Bearer " + token}))


def blocked_addresses(ips):
    if not ips:
        return set()
    data = preferred_query({"check_ip": sorted(ips)})
    checked, blocked = data["checked"], data["blocked"]
    check(isinstance(checked, list) and len(checked) == len(ips) and set(checked) == ips
          and isinstance(blocked, list) and set(blocked) <= ips, "incomplete blacklist check")
    return set(blocked)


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


def preferred():
    rankings = {}
    for protocol in PROTOCOLS:
        try:
            data = preferred_query({"protocol": protocol})
            check(data.get("protocol") == protocol and isinstance(data.get("countries"), dict), "unexpected ranking")
            rankings[protocol] = attach_quality(data)
        except (OSError, ValueError, KeyError):
            print(f"{protocol} ranking unavailable; checking existing entries", file=sys.stderr)
            rankings[protocol] = {}
    return rankings


def sync(rankings, apply, snapshot=None, confirmation_path=None):
    base = os.environ["SUB_STORE_API"].rstrip("/")
    check(urlsplit(base).scheme == "https" and urlsplit(base).hostname == "sub.bycn.de", "invalid store")

    def sub(name, patch=None):
        response = json.loads(fetch(base + "/api/sub/" + quote(name, safe=""), patch=patch))
        check(response["status"] == "success", "Sub-Store rejected request")
        return response.get("data")

    baseline = {}
    candidates = set()
    for code, region in REGIONS.items():
        name = region + "优选"
        item = sub(name)
        check(item["source"] == "local" and item["name"] == name, "unexpected subscription")
        baseline[code] = item
        for _, _, _, _, previous in templates(item["content"].splitlines(), code):
            candidates.update(previous.values())
        for protocol in PROTOCOLS:
            for line in MAINTAINED_LINES:
                candidates.update(choices(rankings[protocol], code, line))
                candidates.update(choices(rankings[protocol], "HK", line))
    blocked = blocked_addresses(candidates)
    confirmations = None
    if confirmation_path:
        confirmations = json.loads(confirmation_path.read_text(encoding="utf-8")) if confirmation_path.exists() else {}
        check(isinstance(confirmations, dict), "invalid confirmation state")
    observed_now = datetime.now(UTC).timestamp()
    decisions = {protocol: {} for protocol in PROTOCOLS}
    pending = {}
    unconfirmed = {}
    failures = []
    published = {protocol: {} for protocol in PROTOCOLS}

    def record(code, entries):
        for protocol, lines in entries.items():
            published[protocol][code] = {line: ip for line, (ip, _) in lines.items()}

    for code, item in baseline.items():
        try:
            content, entries = rewrite(item["content"], code, rankings, blocked, confirmations, observed_now)
        except PolicyHold as error:
            unconfirmed[code] = "policy_hold"
            print(code, "not written; upstream entries not revoked:", error, flush=True)
            continue
        for protocol, lines in entries.items():
            decisions[protocol][code] = {
                line: "kept_without_new_evidence" if reason == "keep" else reason
                for line, (_, reason) in lines.items()
            }
        if content != item["content"]:
            pending[code] = item, content, entries
        else:
            record(code, entries)
        print(code, entries, "update" if code in pending else "unchanged", flush=True)
    if not apply:
        return
    for code, (item, content, entries) in pending.items():
        name = item["name"]
        ips = {ip for lines in entries.values() for ip, _ in lines.values()}
        try:
            check(sub(name) == item, "subscription changed during sync")
            if blocked_addresses(ips):
                unconfirmed[code] = "blacklist_changed"
                print(code, "not written; blacklist changed before write", flush=True)
                continue
            # The request may have landed even when its response was lost.
            with suppress(OSError, ValueError):
                sub(name, {"name": name, "content": content})
            check(sub(name)["content"] == content, "subscription verification failed")
        except (OSError, ValueError, KeyError, TypeError) as error:
            unconfirmed[code] = "write_unconfirmed"
            failures.append(error)
            print(code, "write not verified:", type(error).__name__, file=sys.stderr, flush=True)
            continue
        record(code, entries)
    if confirmation_path:
        with NamedTemporaryFile(mode="w", encoding="utf-8", dir=confirmation_path.parent, delete=False) as output:
            json.dump(confirmations, output)
        Path(output.name).replace(confirmation_path)
    if snapshot:
        with NamedTemporaryFile(mode="w", dir=snapshot.parent, delete=False) as output:
            json.dump({"verified_at": datetime.now(UTC).isoformat(), "nodes": published,
                       "unconfirmed_regions": unconfirmed, "decisions": decisions}, output)
        temp = Path(output.name)
        temp.chmod(0o644)
        temp.replace(snapshot)
    if failures:
        raise SyncIncomplete("one or more regional updates could not be verified") from failures[0]


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--apply", action="store_true")
    parser.add_argument("--stdin", action="store_true")
    parser.add_argument("--snapshot", type=Path)
    parser.add_argument("--confirmations", type=Path)
    args = parser.parse_args()
    try:
        confirmation_path = args.confirmations if os.environ.get("PREFERRED_CONFIRM_V2") == "1" else None
        check(os.environ.get("PREFERRED_CONFIRM_V2") != "1" or confirmation_path, "missing confirmation state path")
        sync(json.load(sys.stdin) if args.stdin else preferred(), args.apply, args.snapshot, confirmation_path)
    except SyncIncomplete:
        print("preferred sync incomplete: consult regional results", file=sys.stderr)
        sys.exit(2 if args.snapshot else 1)
    except Exception as error:
        detail = error.code if isinstance(error, HTTPError) else type(error).__name__
        sys.exit(f"preferred sync failed: {detail}")
