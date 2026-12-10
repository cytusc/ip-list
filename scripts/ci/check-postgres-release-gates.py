#!/usr/bin/env python3
"""Run exact, non-skippable regressions only against this GitHub job's disposable PostgreSQL."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
TEST_DSN = "postgres://postgres:postgres@localhost:5432/ipguard_test?sslmode=disable"
SNAPSHOTS = (
    "TestAvailableIPSnapshotMembershipAndEvidence",
    "TestAvailableIPSnapshotCountryAndOwnership",
    "TestAvailableIPSnapshotFallbackAndFailure",
    "TestAvailableIPSnapshotWithDisabledWriterStats",
    "TestAvailableIPSnapshotListEndpoint",
    "TestAvailableIPSnapshotSelectiveProbe",
)
BLACKLIST = "rest::node_links::tests::blacklist_vetoes_node_cf_and_combined_export_paths"
IDENTITY = """SELECT current_database(),current_user,(SELECT rolsuper FROM pg_roles WHERE rolname=current_user),
                     (pg_control_system()).system_identifier::text"""


def require(condition, message):
    if not condition:
        raise ValueError(message)


def check_go_receipt(raw):
    runs = {name: [] for name in SNAPSHOTS}
    for line in raw.splitlines():
        event = json.loads(line)
        name, action = event.get("Test"), event.get("Action")
        if name in runs and action in ("run", "pass", "skip", "fail"):
            runs[name].append(action)
        if name and name.partition("/")[0] in runs and action in ("skip", "fail"):
            raise ValueError(f"required Go case {name}: {action}")
    for name, outcome in runs.items():
        require(outcome == ["run", "pass"], f"missing or duplicate PG-backed Go result: {name}: {outcome}")


def check_rust_receipt(raw):
    require(re.search(r"^test " + re.escape(BLACKLIST) + r" \.\.\. ok\s*$", raw, re.MULTILINE),
            "the exact PostgreSQL Rust blacklist test did not run")
    require(re.search(r"^test result: ok\. 1 passed; 0 failed; 0 ignored;", raw, re.MULTILINE),
            "the Rust PG test was ignored or not uniquely selected")


def run(cmd, env, show=True):
    if show:
        print("+", " ".join(cmd), flush=True)
    p = subprocess.run(cmd, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                       stderr=None, text=True, errors="replace")
    if show:
        print(p.stdout, flush=True)
    require(p.returncode == 0, f"command exited {p.returncode}: {cmd[0]}")
    return p.stdout


def main():
    env = dict(os.environ)
    require(env.get("GITHUB_ACTIONS") == "true" and env.get("TEST_DATABASE_URL") == TEST_DSN,
            "requires the isolated GitHub job's exact localhost test URL; no fallback")
    cid = env.get("CI_POSTGRES_SERVICE_ID", "")
    require(re.fullmatch("[0-9a-f]{12,64}", cid), "missing GitHub job PostgreSQL service-container ID")
    # Verify runner TCP credentials/database and the job's service container are the very same cluster,
    # not simply two databases ending in _test. Refuse silently skipped non-superuser stats fixtures.
    clean = {k: v for k, v in env.items() if not k.startswith("PG")}
    clean.update(PGHOST="localhost", PGPORT="5432", PGDATABASE="ipguard_test", PGUSER="postgres",
                 PGPASSWORD="postgres", PGCONNECT_TIMEOUT="5", PGSSLMODE="disable")
    psql = ["psql", "-X", "-w", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-d", "ipguard_test",
            "-U", "postgres", "-c", IDENTITY]
    local = run(psql, clean, show=False).strip()
    service = run(["docker", "exec", "-e", "PGPASSWORD=postgres", "-e", "PGCONNECT_TIMEOUT=5", cid,
                   *psql[:1], "-h", "127.0.0.1", "-p", "5432", *psql[1:]], clean, show=False).strip()
    require(local == service and re.fullmatch(r"ipguard_test\|postgres\|t\|[0-9]+", local),
            "wrong PostgreSQL database, role, privilege or service-container cluster")
    print("Confirmed TEST_DATABASE_URL -> this job's pg service, database=ipguard_test role=postgres superuser=yes",
          flush=True)
    regex = "^(" + "|".join(SNAPSHOTS) + ")$"
    raw = run(["go", "-C", "backend", "test", "./internal/ipguard", "-count=1", "-json", "-run", regex], clean)
    check_go_receipt(raw)
    raw = run(["cargo", "test", "--color", "never", "--manifest-path", "backend/rust/Cargo.toml",
               "-p", "control", "--release", BLACKLIST, "--", "--exact"], clean)
    check_rust_receipt(raw)
    print(f"PostgreSQL release gate passed: {len(SNAPSHOTS)} Go + 1 Rust; none skipped", flush=True)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError) as e:
        sys.exit("PostgreSQL release gate refused: " + str(e))
