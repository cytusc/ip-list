#!/usr/bin/env python3
"""Fail-closed capacity budgets for the IP List release, backup and maintenance writers (Linux)."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import stat
import subprocess
import sys
import tarfile
import time
from typing import NamedTuple, Optional
from urllib.parse import parse_qsl, unquote, urlsplit

MIB = 1024**2
LOCK_DIR = Path("/var/lib/ip-list-capacity")
CONFIG = Path("/etc/ip-list-capacity.conf")
FULL = ("node_ip_pool", "cf_ip_pool", "cf_results")
MINIMUMS = {  # setting: default, minimum, maximum
    "RESERVE_MIB": (2048, 64, 2**30), "RESERVE_PERCENT": (10, 1, 90),
    "RESERVE_INODES": (512, 16, 2**30), "DUMP_PERCENT": (150, 100, 10000),
    "REWRITE_PERCENT": (200, 100, 10000), "WAL_PERCENT": (200, 100, 10000),
}


class Refused(Exception):
    pass


def must(condition, reason):
    if not condition:
        raise Refused(reason)


def trusted(path):
    for p in (path, *path.parents):
        s = p.lstat()
        must(not stat.S_ISLNK(s.st_mode) and s.st_uid == 0 and not s.st_mode & 0o022,
             "untrusted policy or lock path: " + str(p))


def lock_dir():
    trusted(LOCK_DIR.parent)
    if os.geteuid() == 0 and not LOCK_DIR.exists():
        LOCK_DIR.mkdir(mode=0o755, exist_ok=True)
        # Called under both the root deployer's umask 027 and the uploader's umask.
        LOCK_DIR.chmod(0o755)
    trusted(LOCK_DIR)
    must(LOCK_DIR.is_dir(), "deployment/maintenance lock directory is missing")
    return LOCK_DIR


def policy():
    values = {key: bounds[0] for key, bounds in MINIMUMS.items()}
    if CONFIG.exists() or CONFIG.is_symlink():
        trusted(CONFIG)
        must(CONFIG.is_file(), "invalid guard policy")
        for line in CONFIG.read_text(encoding="ascii").splitlines():
            line = line.partition("#")[0].strip()
            if not line:
                continue
            key, sep, val = line.partition("=")
            must(sep and key in MINIMUMS and val.isdecimal(), "invalid capacity policy")
            lo, hi = MINIMUMS[key][1:]
            must(lo <= int(val) <= hi, "invalid guard setting: " + key)
            values[key] = int(val)
    return values


class Space(NamedTuple):
    dev: int
    total: int
    free: int
    inodes: Optional[int]
    block: int


def space(path):
    path = Path(path)
    must(path.is_absolute(), "capacity target is not absolute")
    while True:
        try:
            path.lstat()  # Only nonexistent future directories may fall back to their nearest existing parent.
            break
        except FileNotFoundError:
            must(path != path.parent, "missing mount target")
            path = path.parent
    p = path.resolve(strict=True)
    if not hasattr(os, "statvfs"):  # Offline --verify on Windows, never a production deployment.
        disk = shutil.disk_usage(p)
        must(disk.total > 0, "unknown verification volume")
        return Space(p.stat().st_dev, disk.total, disk.free, None, 65536)
    s = os.statvfs(p)
    block = s.f_frsize or s.f_bsize
    must(block > 0 and s.f_blocks > 0 and s.f_bavail >= 0, "unknown filesystem capacity: " + str(p))
    return Space(p.stat().st_dev, s.f_blocks * block, s.f_bavail * block,
                 s.f_favail if s.f_files else None, block)


def roundup(n, block):
    return (n + block - 1) // block * block


def scaled(size, pct):
    return (size * pct + 99) // 100


def check(charges, cfg, inspect=space, report=True):
    # Count additive operations on the SAME device together; aliases within one operation count only once.
    # Re-measure for every stage, using blocks available to ordinary processes, never reserved root blocks.
    totals = {}
    for role, paths, peak, entries in charges:
        must(peak >= 0 and entries >= 0 and paths, "empty resource estimate")
        devices = {}
        for path in paths:
            s = inspect(path)
            devices.setdefault(s.dev, []).append((path, s))
        for dev, samples in devices.items():
            points = [value for _, value in samples]
            inode_counts = [p.inodes for p in points if p.inodes is not None]
            s = Space(dev, max(p.total for p in points), min(p.free for p in points),
                      min(inode_counts) if inode_counts else None, max(p.block for p in points))
            reserve = max(cfg["RESERVE_MIB"] * MIB, scaled(s.total, cfg["RESERVE_PERCENT"]))
            record = totals.setdefault(dev, [s.free, s.inodes, reserve, 0, 0, [], []])
            record[6].append(str(samples[0][0]))
            record[0] = min(record[0], s.free)
            if s.inodes is not None:
                record[1] = s.inodes if record[1] is None else min(record[1], s.inodes)
            record[2] = max(record[2], reserve)
            record[3] += roundup(peak, s.block)
            record[4] += entries
            record[5].append(role)
    must(totals, "no filesystem identified")
    for dev, (free, inodes, reserve, peak, entries, roles, paths) in totals.items():
        msg = (f"fs={dev} roles={'+'.join(roles)} free={free} peak={peak} reserve={reserve} "
               f"remaining_after_peak={free - peak} available_inodes={inodes} expected_entries={entries} "
               f"path_sample={paths[0]!r}")
        if report:
            print("[capacity] " + msg, file=sys.stderr)
        must(free >= reserve + peak, "insufficient free space: " + msg)
        must(inodes is None or inodes >= cfg["RESERVE_INODES"] + entries, "insufficient free inodes: " + msg)
    return totals


def archive_charge(archive, target, inspect=space):
    count = total = payload = 0
    block = inspect(target).block
    with tarfile.open(archive, "r|gz") as tar:
        for member in tar:
            count += 1
            must(count <= 50000 and 0 <= member.size <= 512 * MIB and (member.isdir() or member.isfile()),
                 "Unexpected archive member or unknown release size")
            payload += member.size
            must(payload <= 2048 * MIB, "archive exceeds release budget")
            total += roundup(member.size, block) + block  # directory/metadata overhead even for tiny files
    must(count, "empty release archive")
    return ("release-extraction", [target], scaled(total, 115) + 16 * MIB, count + 16)


def package_charges(inputs, stage, dist, inspect=space):
    # The CI source list comes from the same array that is copied, not unrelated contents of bin/.
    block = inspect(stage).block
    count = logical = stage_blocks = tar_bytes = 0
    pending = list(inputs)
    while pending:
        path = Path(pending.pop())
        info = path.lstat()
        count += 1
        must(count <= 50000 and (stat.S_ISREG(info.st_mode) or stat.S_ISDIR(info.st_mode)),
             "unexpected package input type/count")
        if stat.S_ISDIR(info.st_mode):
            pending.extend(path.iterdir())
            size = 0
        else:
            size = info.st_size
        logical += size
        must(0 <= size <= 512 * MIB and logical <= 2048 * MIB, "package input exceeds release limits")
        stage_blocks += roundup(size, block) + block
        tar_bytes += roundup(size, 512) + 2048  # header, padding, PAX/long-name allowance
    must(logical > 0, "empty package input")
    return [("build-staging", [stage], scaled(stage_blocks, 115) + 16*MIB, count+32),
            ("build-archive", [dist], scaled(tar_bytes, 115) + 16*MIB, 4)]


def dump_peak(db_bytes, cfg):
    return scaled(db_bytes, cfg["DUMP_PERCENT"]) + 64 * MIB


def db_charges(meta, phase, backup, cfg):
    db, hist, rel = meta["db_bytes"], meta["history_bytes"], meta["rel_bytes"]
    must(all(isinstance(v, int) and v >= 0 for v in (db, hist, rel)) and db > 0, "missing PostgreSQL size estimate")
    ds, wal = meta["storage"], [meta["wal"]]
    size = hist if phase == "retention" else db if phase in ("deploy", "init") else rel
    must(size > 0 or phase == "retention", "missing candidate relation size")
    charges = [("PG-data/index/temp", ds, scaled(size, cfg["REWRITE_PERCENT"]) + 64 * MIB, 128),
               ("PG-WAL", wal, scaled(size, cfg["WAL_PERCENT"]) + 64 * MIB, 64)]
    if phase in ("deploy", "backup"):
        must(backup, "missing backup filesystem")
        charges.append(("backup/partial", [backup], dump_peak(db, cfg), 2))
    return charges


def local_socket(host):
    return host.startswith("/") and re.fullmatch(r"/[A-Za-z0-9_./+-]+", host) and ".." not in Path(host).parts


def endpoint(host):
    must(host in ("", "localhost", "127.0.0.1", "::1") or local_socket(host),
         "PostgreSQL target is remote or cannot be proven local; refusing database writes")


def base_env():
    keep = {"PATH", "HOME", "LANG", "TZ", "TMP", "TEMP", "SystemRoot"}
    return {k: v for k, v in os.environ.items() if k in keep or k.startswith("LC_")}


def app_environment(url):
    p = urlsplit(url)
    must(p.scheme in ("postgres", "postgresql") and not p.fragment, "unsupported PostgreSQL URL")
    params, query = {}, parse_qsl(p.query, keep_blank_values=True, strict_parsing=True)
    allowed = {"host", "port", "sslmode", "sslcert", "sslkey", "sslrootcert", "connect_timeout", "application_name"}
    for k, v in query:
        must(k in allowed and k not in params, "unsupported/ambiguous PostgreSQL URL option")
        params[k] = v
    host = unquote(p.hostname or "")
    must(not (host and "host" in params) and not (p.port and "port" in params), "ambiguous PostgreSQL endpoint")
    host = params.pop("host", host)
    endpoint(host)
    port, db = int(params.pop("port", p.port or 5432)), unquote(p.path[1:] if p.path.startswith("/") else p.path)
    must(0 < port < 65536 and re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}", db), "unsupported database name/port")
    env = base_env()
    env.update({"PGHOST": host, "PGPORT": str(port), "PGDATABASE": db, "PGUSER": unquote(p.username or "ipguard")})
    if p.password is not None:
        env["PGPASSWORD"] = unquote(p.password)
    for k, v in params.items():
        env["PG" + k.upper()] = v
    return env, host, port, db


def read_env(env):
    env = dict(env)
    env.update(PGCONNECT_TIMEOUT="4", PGOPTIONS="-c default_transaction_read_only=on -c statement_timeout=8000")
    return env


def query(sql, env, prefix=(), connection=()):
    result = subprocess.run([*prefix, "psql", "-X", "-w", "-qAt", "-v", "ON_ERROR_STOP=1", *connection, "-c", sql],
                            env=read_env(env), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                            text=True, timeout=12)
    must(result.returncode == 0, "read-only PostgreSQL metadata check failed; no database action approved")
    return result.stdout.strip()


@contextlib.contextmanager
def verified_connection(deployment):
    if not deployment:
        endpoint(os.environ.get("PGHOST", ""))
        must(not any(os.environ.get(k) for k in ("PGSERVICE", "PGHOSTADDR", "PGSERVICEFILE")) and
             re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}", os.environ.get("PGDATABASE", "ipguard")),
             "unverifiable PostgreSQL service/connection settings")
        yield os.environ.copy(), [], [], ""
        return
    app, host, port, db = app_environment(os.environ["DATABASE_URL"])
    sock = host if local_socket(host) else "/var/run/postgresql"
    conn = ["-h", sock, "-p", str(port), "-d", db, "-U", "postgres"]
    prefix = ["runuser", "-u", "postgres", "--"]
    admin = base_env()
    tag = "ipguard-capacity-" + secrets.token_hex(15)
    app["PGAPPNAME"] = tag
    # Hold a read-only, idle application connection. Only the intended local admin database can see
    # this unpredictable session marker. A forwarded port, same-name database, or different cluster fails shut.
    with subprocess.Popen(["psql", "-X", "-w", "-qAt"], env=read_env(app), stdin=subprocess.PIPE,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as session:
        try:
            session.stdin.write(b"SELECT 1;\n")
            session.stdin.flush()
            sql = ("SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() "
                   f"AND application_name='{tag}' AND backend_type='client backend')")
            for attempt in range(8):
                must(session.poll() is None, "application database connection unavailable")
                if query(sql, admin, prefix, conn) == "t":
                    break
                time.sleep(.15)
            else:
                raise Refused("application cluster and local backup cluster do not match")
            yield admin, prefix, conn, f"host={sock} port={port} dbname={db} user=postgres"
        finally:
            session.stdin.close()
            try:
                session.wait(timeout=3)
            except subprocess.TimeoutExpired:
                session.kill()
                session.wait()


def metadata(env, prefix, conn, table):
    must(table is None or table in FULL, "unknown FULL relation")
    tables = (table,) if table else FULL
    sizes = ",".join(f"COALESCE(pg_total_relation_size(to_regclass('{t}')),0)" for t in tables)
    # Relation parent paths account for the database and existing index/TOAST tablespaces.
    # Include all configured tablespaces as a conservative bound for temp files and new indexes.
    sql = f"""SELECT json_build_object(
      'name',current_database(),'data',current_setting('data_directory'),'port',current_setting('port'),
      'started',floor(extract(epoch from pg_postmaster_start_time()))::bigint,'ip',inet_server_addr()::text,
      'oid',(SELECT oid::text FROM pg_database WHERE datname=current_database()),
      'db_bytes',pg_database_size(current_database()),'rel_bytes',greatest({sizes}),
      'history_bytes',COALESCE((SELECT sum(pg_total_relation_size(to_regclass(n))) FROM
        unnest(ARRAY['node_scan_rounds','dns_sync_runs','latency_probe_results','latency_probe_rollups']) n),0),
      'spaces',(SELECT COALESCE(json_agg(pg_tablespace_location(oid)),'[]') FROM pg_tablespace WHERE pg_tablespace_location(oid)<>''),
      'dirs',(SELECT COALESCE(json_agg(DISTINCT regexp_replace(pg_relation_filepath(oid),'/[^/]+$','')),'[]')
        FROM pg_class WHERE relkind IN ('r','i','S','m','t') AND relpersistence<>'t' AND pg_relation_filepath(oid) IS NOT NULL)
    )"""
    raw = json.loads(query(sql, env, prefix, conn))
    return locate(raw)


def locate(m, proc=Path("/proc")):
    must(m["ip"] is None or m["ip"] in ("127.0.0.1", "::1"), "nonlocal PostgreSQL responder")
    data = Path(m["data"])
    must(data.is_absolute(), "unknown PostgreSQL data directory")
    data = data.resolve(strict=True)
    pidfile = (data / "postmaster.pid").read_text().splitlines()
    must(len(pidfile) >= 4 and pidfile[0].isdecimal() and int(pidfile[0]) >= 1 and
         Path(pidfile[1]).resolve(strict=True) == data and abs(int(pidfile[2]) - m["started"]) <= 1 and
         pidfile[3] == m["port"] and (proc / pidfile[0] / "cwd").resolve(strict=True) == data,
         "PostgreSQL is not the live cluster on this filesystem; refusing")
    wal = (data / "pg_wal").resolve(strict=True)
    must(wal.is_dir(), "cannot locate PostgreSQL WAL")
    paths = {data}
    def add_dirs(root):
        for directory in (root, root / "pgsql_tmp", root / str(m["oid"])):
            if directory.is_symlink() or directory.exists():
                resolved = directory.resolve(strict=True)
                must(resolved.is_dir(), "PostgreSQL temporary/data mount unavailable")
                paths.add(resolved)
    add_dirs(data / "base")
    for p in m["spaces"]:
        must(Path(p).is_absolute(), "unknown tablespace path")
        ts = Path(p).resolve(strict=True)
        paths.add(ts)
        for version_root in ts.glob("PG_*"):
            add_dirs(version_root)
    for rel in m["dirs"]:
        must(rel and not Path(rel).is_absolute() and ".." not in Path(rel).parts, "unknown PostgreSQL relation path")
        paths.add((data / rel).resolve(strict=True))
    must(all(p.is_dir() for p in paths), "PostgreSQL tablespace unavailable")
    return {**m, "storage": list(paths), "wal": wal}


def stream_to(path, expected, cfg, *, lock=False):
    with contextlib.ExitStack() as stack:
        if lock:
            import fcntl
            fd = os.open(lock_dir(), os.O_RDONLY)
            stack.callback(os.close, fd)
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        check([("new-partial", [path.parent], expected, 1)], cfg)
        written = 0
        # Exclusive create. No existing backup or partial is ever removed to make room.
        with path.open("xb") as dest:
            while chunk := sys.stdin.buffer.read(8 * MIB):
                check([("next-write", [path], len(chunk), 0)], cfg, report=False)
                written += len(chunk)
                must(written <= expected, "stream exceeded its admitted byte budget")
                dest.write(chunk)
                dest.flush()
            if lock:
                must(written == expected, "incomplete upload")
            os.fsync(dest.fileno())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="cmd", required=True)
    subs.add_parser("lock-dir")
    package = subs.add_parser("package")
    package.add_argument("--stage", type=Path, required=True); package.add_argument("--dist", type=Path, required=True)
    package.add_argument("inputs", type=Path, nargs="+")
    release = subs.add_parser("release")
    release.add_argument("archive", type=Path); release.add_argument("target", type=Path)
    floor = subs.add_parser("floor")
    floor.add_argument("target", type=Path, nargs="+")
    for name in ("receive", "dump-stream"):
        p = subs.add_parser(name)
        p.add_argument("path", type=Path); p.add_argument("expected", type=int)
    info = subs.add_parser("database")
    info.add_argument("phase", choices=["retention", "backup", "full", "deploy", "init"])
    info.add_argument("--backup", type=Path); info.add_argument("--table", choices=FULL)
    args = parser.parse_args()
    cfg = policy()
    if args.cmd == "lock-dir":
        print(lock_dir()); return
    if args.cmd == "floor":
        check([("initial-floor", args.target, 16*MIB, 16)], cfg); return
    if args.cmd == "package":
        check(package_charges(args.inputs, args.stage, args.dist), cfg); return
    if args.cmd == "release":
        check([archive_charge(args.archive, args.target)], cfg); return
    if args.cmd in ("receive", "dump-stream"):
        must(args.expected > 0 and args.path.is_absolute(), "invalid output budget")
        stream_to(args.path, args.expected, cfg, lock=args.cmd == "receive"); return
    with verified_connection(args.phase in ("deploy", "init")) as (env, prefix, conn, target):
        m = metadata(env, prefix, conn, args.table)
        check(db_charges(m, args.phase, args.backup, cfg), cfg)
        # Only the explicitly verified local dump conninfo (no secret) plus integer estimate are emitted.
        if args.phase == "deploy":
            print(target + "\t" + str(dump_peak(m["db_bytes"], cfg)))
        elif args.phase == "backup":
            print(dump_peak(m["db_bytes"], cfg))


if __name__ == "__main__":
    try:
        main()
    except (Refused, OSError, ValueError, KeyError, subprocess.SubprocessError, tarfile.TarError) as exc:
        # Invalid URI/credential or external program errors must not reveal secrets.
        print("[capacity] REFUSED: " + (str(exc) if isinstance(exc, Refused) else type(exc).__name__), file=sys.stderr)
        sys.exit(1)
