#!/usr/bin/env bash
# Install the prebuilt application on Linux. --verify only unpacks into a temporary directory.
set -euo pipefail
umask 027
die() { echo "$*" >&2; exit 1; }

unpack_release() {
  python3 -I - "$archive" "$revision" "$1" <<'PY'
import hashlib, os, re, shutil, sys, tarfile
from pathlib import Path

archive, revision, dest = Path(sys.argv[1]), sys.argv[2], Path(sys.argv[3])
manifest = Path(str(archive) + ".sha256").read_text(encoding="ascii").splitlines()
if len(manifest) != 1 or not re.fullmatch(r"[0-9a-f]{64} [ *]" + re.escape(archive.name), manifest[0]):
    raise SystemExit("Invalid SHA-256 manifest (expected one entry for this archive)")
executables = {"bin/control", "bin/ipguard-worker"}
metadata = {"REVISION", "DATABASE_FINGERPRINT"}
probes = {"bin/latency-probe/latency-probe-" + target + ext for target in
          ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64.exe", "windows-arm64.exe")
          for ext in ("", ".gz")}
scripts = {"scripts/" + name for name in ("deploy-release.sh", "cleanup-deployments.py", "daily-maintenance.sh",
           "install-nightly.py", "db-diagnostics.py", "capacity_guard.py", "latency-probe/install.sh", "latency-probe/install.ps1",
           "systemd/ip-list-web.service", "systemd/ip-list-worker.service", "systemd/ip-list-db-diagnostics.service")}
required = executables | metadata | probes | scripts | {"out/index.html", "out/login/index.html"}
allowed_dirs = {"bin", "bin/latency-probe", "out", "scripts", "scripts/latency-probe", "scripts/systemd"}
files, seen = set(), set()
total = 0
with archive.open("rb") as source:
    digest = hashlib.sha256()
    for chunk in iter(lambda: source.read(1024 * 1024), b""):
        digest.update(chunk)
    if digest.hexdigest() != manifest[0][:64]:
        raise SystemExit("Archive SHA-256 mismatch")
    source.seek(0)
    # Never apply tar ownership, modes, links or special nodes, even as root.
    os.umask(0o022)
    with tarfile.open(fileobj=source, mode="r|gz") as tar:
        for count, member in enumerate(tar, 1):
            if count > 50000:
                raise SystemExit("Too many release members")
            name = member.name
            if name == "." and member.isdir():
                continue
            name = name[2:] if name.startswith("./") else name
            parts = name.split("/")
            if (not name or len(name) > 1024 or any(p in ("", ".", "..", ".git") or p.startswith(".env") for p in parts)
                    or "\\" in name or ":" in name or any(ord(c) < 32 or ord(c) == 127 for c in name)
                    or name in seen):
                raise SystemExit("Invalid archive entry")
            seen.add(name)
            if parts[0] == "out" and len(parts) > 1 and parts[1] in {"bin", "scripts", *metadata}:
                raise SystemExit("Private release path in static export")
            path = dest.joinpath(*parts)
            if member.isdir() and (name in allowed_dirs or parts[0] == "out"):
                path.mkdir(mode=0o755, parents=True, exist_ok=True)
                continue
            if member.type not in (tarfile.REGTYPE, tarfile.AREGTYPE) or (name not in required and not name.startswith("out/")):
                raise SystemExit("Unexpected archive member or layout (flat legacy artifacts are not supported)")
            total += member.size
            if member.size < 0 or member.size > 512 * 1024**2 or total > 2 * 1024**3:
                raise SystemExit("Archive exceeds release size limits")
            path.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
            with tar.extractfile(member) as inp, path.open("xb") as out:
                shutil.copyfileobj(inp, out, length=1024 * 1024)
            path.chmod(0o755 if name in executables else 0o644)
            files.add(name)
if required - files:
    raise SystemExit("Incomplete release: " + ", ".join(sorted(required - files)))
if (dest / "REVISION").read_bytes() != (revision + "\n").encode("ascii"):
    raise SystemExit("Incorrect release revision")
if not re.fullmatch(rb"[0-9a-f]{64}\n", (dest / "DATABASE_FINGERPRINT").read_bytes()):
    raise SystemExit("Invalid database fingerprint")
PY
}
verify=0
if [[ "${1:-}" == --verify ]]; then verify=1; shift; fi
[[ $# -eq 2 && "$1" =~ ^[a-f0-9]{40}$ ]] || die "Usage: deploy-release.sh [--verify] COMMIT_SHA ARCHIVE"
revision=$1
archive=$(realpath -e -- "$2")
capacity_script="$(dirname "$(realpath -e -- "$0")")/capacity_guard.py"
if (( verify )); then
  scratch=$(mktemp -d)
  trap 'rm -rf -- "$scratch"' EXIT
  python3 -I "$capacity_script" release "$archive" "$scratch"
  unpack_release "$scratch"
  echo "Verified release $revision: isolated out/ plus six probe downloads and application files"
  exit 0
fi

[[ "$EUID" -eq 0 && "$(uname -s)" == Linux && "$(uname -m)" == x86_64 ]] || die "Requires root on Linux x64"

# A digest supplied alongside an upload is not an authenticity signature. The upload directory,
# deployer and helper must come from a trusted root-owned CI/admin path, not an old ipguard-owned release.
trusted_path() {
  python3 -I - "$1" <<'PY'
import os, stat, sys
from pathlib import Path
p = Path(sys.argv[1])
if not p.is_absolute():
    raise SystemExit("Absolute trusted path required")
for part in (p, *p.parents):
    s = part.lstat()
    sticky_parent = part != p and stat.S_ISDIR(s.st_mode) and bool(s.st_mode & stat.S_ISVTX)
    if s.st_uid != 0 or stat.S_ISLNK(s.st_mode) or ((s.st_mode & 0o022) and not sticky_parent):
        raise SystemExit("Not a trusted root-owned path: " + str(part))
PY
}
env_file=/etc/ip-list.env
release_root=/opt/ip-list-releases
current=/opt/ip-list-current
previous_link=/opt/ip-list-previous
release_dir="$release_root/$revision"
backup_root=/opt/ip-list-backups/cicd
unit_dir=/etc/systemd/system
deployer=$(realpath -e -- "$0")
cleanup_script="$(dirname "$deployer")/cleanup-deployments.py"
for file in "$deployer" "$cleanup_script" "$capacity_script" "$archive" "$archive.sha256" "$env_file"; do
  trusted_path "$file"; [[ -f "$file" ]] || die "Expected regular file: $file"
done
grep -q '^CONTROL_INTERNAL_TOKEN=.' "$env_file" || die "Missing CONTROL_INTERNAL_TOKEN in $env_file"
id ipguard >/dev/null
for tool in curl systemd-run systemctl pg_dump pg_restore psql runuser python3 flock; do command -v "$tool" >/dev/null; done
# Keep the previous deployer's lock without opening a pre-existing symlink for writing.
lock_file=/run/lock/ip-list-deploy.lock
if [[ ! -e "$lock_file" ]]; then (set -o noclobber; : > "$lock_file") 2>/dev/null || [[ -f "$lock_file" ]]; fi
trusted_path "$lock_file"; [[ -f "$lock_file" ]] || die "Not a regular deploy lock"
exec 9<"$lock_file"
flock -n 9 || die "Another deployment is running"
shared_lock=$(python3 -I "$capacity_script" lock-dir)
exec 8<"$shared_lock"; flock -xn 8 || die "Another release/backup/maintenance capacity operation is running"
python3 -I "$capacity_script" floor "$release_root" "$backup_root" "$unit_dir" /usr/local/sbin
for dir in "$release_root" "$(dirname "$backup_root")" "$backup_root"; do
  if [[ ! -e "$dir" && ! -L "$dir" ]]; then
    trusted_path "$(dirname "$dir")"
    install -d -m 0755 "$dir"
  fi
  trusted_path "$dir"; [[ -d "$dir" ]] || die "Not a directory: $dir"
done
chmod 0700 "$backup_root"
trusted_path "$unit_dir"
for link in "$current" "$previous_link"; do
  if [[ -L "$link" ]]; then
    [[ "$(stat -c %u -- "$link")" == 0 ]] || die "Release pointer is not root-owned: $link"
    target=$(realpath -e -- "$link")
    [[ "$target" =~ ^/opt/ip-list-releases/[a-f0-9]{40}$ && -d "$target" ]] || die "Unexpected release pointer: $link"
  elif [[ -e "$link" ]]; then die "Expected a symlink: $link"; fi
done
health() {
  systemctl is-active --quiet ip-list-worker && systemctl is-active --quiet ip-list-web \
    && curl -fsS --max-time 3 http://127.0.0.1:8082/health >/dev/null \
    && curl -fsS --max-time 3 http://127.0.0.1:3000/health >/dev/null \
    && curl -fsS --max-time 3 http://127.0.0.1:3000/login/ >/dev/null \
    && curl -fsS --max-time 3 http://127.0.0.1:3000/probe-downloads/install.sh >/dev/null \
    && [[ "$(curl -sS -I --max-time 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:3000/REVISION)" == 404 ]]
}
previous=''
if [[ -L "$current" ]]; then previous=$(readlink -f -- "$current"); fi
python3 -I "$capacity_script" release "$archive" "$release_root"
staging=$(mktemp -d "$release_root/.staging.XXXXXX")
trap 'rm -rf -- "$staging"' EXIT
unpack_release "$staging"
bash -n "$staging/scripts/daily-maintenance.sh"
fingerprint=$(<"$staging/DATABASE_FINGERPRINT")
# A legacy ipguard-owned directory cannot attest whether schema init is needed.
# Compute the known rollout baseline from the three Git blobs of d154565 (see docs/cicd.md).
# An unknown legacy layout needs an independently verified root-owned receipt; do not guess or run init.
needs_migration=1
if [[ -n "$previous" ]]; then
  prior_fp=''
  receipt="/etc/ip-list-deploy-baselines/${previous##*/}.sha256"
  if trusted_path "$previous/DATABASE_FINGERPRINT" 2>/dev/null && [[ -f "$previous/DATABASE_FINGERPRINT" ]]; then
    prior_fp=$(<"$previous/DATABASE_FINGERPRINT")
  elif [[ "${previous##*/}" == d154565533379bdf9e419c686e6bd3e28bb72caf ]]; then
    prior_fp=5fed522fe31af7e68a377f780445d249a38e14c18673b43cb1db8f9256674954
  elif [[ -f "$receipt" ]] && trusted_path "$receipt"; then
    prior_fp=$(<"$receipt")
  fi
  [[ "$prior_fp" =~ ^[0-9a-f]{64}$ ]] || die "Untrusted previous schema fingerprint; verify the prior artifact and supply $receipt before switching"
  if [[ "$prior_fp" == "$fingerprint" ]]; then needs_migration=0; fi
fi

if [[ -e "$release_dir" || -L "$release_dir" ]]; then
  # Never delete a rollback target or reuse app-writable payloads. Only a byte-identical trusted release qualifies.
  trusted_path "$release_dir"; [[ -d "$release_dir" ]] || die "Release directory invalid"
  bad=$(find "$release_dir" -xdev \( ! -user root -o ! -group root -o -perm /7022 -o ! -type f ! -type d \) -print -quit)
  [[ -z "$bad" ]] && diff -qr --no-dereference "$staging" "$release_dir" >/dev/null || die "Existing release differs; leaving it untouched"
  [[ -x "$release_dir/bin/control" && -x "$release_dir/bin/ipguard-worker" ]] || die "Existing release is not executable"
  if [[ "$previous" == "$release_dir" ]]; then
    health || die "Already selected, but health or static isolation check failed"
    echo "Release $revision is already deployed and healthy"; exit 0
  fi
fi
# Do not prune usable releases/backups to make a capacity check pass.
guard_database() {
  systemd-run --quiet --wait --pipe --collect --property="EnvironmentFile=$env_file" \
    /usr/bin/python3 -I "$capacity_script" database "$@"
}
if (( needs_migration )); then
  budget=$(guard_database deploy --backup "$backup_root") || die "Backup/init preflight refused before stopping services"
  IFS=$'\t' read -r database_target dump_budget <<< "$budget"
  [[ "$dump_budget" =~ ^[1-9][0-9]*$ && "$database_target" == host=/* ]] || die "Invalid backup budget or target"
fi
snapshot=$(mktemp -d "$backup_root/deploy-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")
services=(worker web api)
files=(ip-list-worker.service ip-list-web.service ip-list-worker.service.d/release.conf ip-list-web.service.d/release.conf)
declare -A active enabled load
for service in "${services[@]}"; do
  unit="ip-list-$service.service"
  if load[$service]=$(systemctl show -p LoadState --value "$unit"); then :
  elif [[ "${load[$service]}" != not-found ]]; then die "Cannot inspect $unit"; fi
  if [[ "${load[$service]}" == not-found ]]; then
    active[$service]=inactive; enabled[$service]=''; continue
  fi
  active[$service]=$(systemctl show -p ActiveState --value "$unit")
  enabled[$service]=$(systemctl show -p UnitFileState --value "$unit")
  case "${load[$service]}/${active[$service]}/${enabled[$service]}" in
    loaded/active/enabled|loaded/active/disabled|loaded/inactive/enabled|loaded/inactive/disabled|not-found/inactive/) ;;
    masked/inactive/masked) [[ "$service" == api ]] || die "Refusing masked $unit";;
    *) die "Unsupported or transitioning unit state for $unit; no services stopped";;
  esac
  if [[ "${load[$service]}" == loaded ]]; then
    # Legacy units that explicitly bypass User= for hooks are not safe to run against a legacy release.
    # Check effective properties (including drop-ins), not just the packaged base text.
    hooks=$(systemctl show --value -p ExecConditionEx -p ExecStartPreEx -p ExecStartEx -p ExecStartPostEx \
      -p ExecReloadEx -p ExecStopEx -p ExecStopPostEx "$unit")
    perms=$(systemctl show --value -p PermissionsStartOnly "$unit")
    if [[ "$perms" == yes ]] || [[ "$hooks" == *privileged* || "$hooks" == *no-setuid* || "$hooks" == *ambient* ]]; then
      die "Privileged service hook in $unit; inspect it before deploying"
    fi
  fi
  if [[ "${active[$service]}" == active ]]; then
    service_user=$(systemctl show -p User --value "$unit")
    [[ -n "$service_user" && "$service_user" != root && "$service_user" != 0 ]] || die "Refusing privileged existing service: $unit"
  fi
done
for file in "${files[@]}"; do
  dir=$(dirname "$unit_dir/$file")
  if [[ -e "$dir" || -L "$dir" ]]; then trusted_path "$dir"; fi
  if [[ -e "$unit_dir/$file" || -L "$unit_dir/$file" ]]; then
    trusted_path "$unit_dir/$file"; [[ -f "$unit_dir/$file" ]] || die "Expected regular unit: $file"
    mkdir -p "$snapshot/units/$(dirname "$file")"
    cp -p -- "$unit_dir/$file" "$snapshot/units/$file"
  fi
done

if (( needs_migration )); then
  runuser -u postgres -- pg_dump --format=custom --dbname="$database_target" \
    | python3 -I "$capacity_script" dump-stream "$snapshot/database.dump.partial" "$dump_budget"
  pg_restore --list "$snapshot/database.dump.partial" >/dev/null
  chmod 0600 "$snapshot/database.dump.partial"; mv "$snapshot/database.dump.partial" "$snapshot/database.dump"
else
  echo "Trusted database fingerprint unchanged; skipping backup and migration"
fi
if (( needs_migration )); then
  guard_database init || die "Post-backup database space check refused before stopping services"
fi
if [[ ! -d "$release_dir" ]]; then
  chown -R root:root -- "$staging"
  find "$staging" -type d -exec chmod =755 {} +
  mv -T -- "$staging" "$release_dir"
fi

# Only application units are changed. Keep original files plus enablement and running state.
transaction=0; committed=0; switched=0; capacity_blocked=0
rollback() {
  local status=$? unit service file rollback_failed=0
  trap - EXIT
  set +e
  if (( transaction && ! committed )); then
    echo "Deployment failed; restoring application pointers, unit files, enablement and running state" >&2
    for service in worker web; do
      unit="ip-list-$service.service"
      if systemctl is-active --quiet "$unit"; then systemctl stop "$unit" || rollback_failed=1; fi
      if [[ "${enabled[$service]}" != enabled ]] && systemctl is-enabled --quiet "$unit"; then
        systemctl disable "$unit" >/dev/null || rollback_failed=1
      fi
    done
    if (( switched )); then
      if [[ -n "$previous" ]]; then
        ln -s -- "$previous" "$current.rollback.$$" && mv -Tf -- "$current.rollback.$$" "$current" || rollback_failed=1
      else
        rm -f -- "$current" || rollback_failed=1
      fi
    fi
    for file in "${files[@]}"; do
      if [[ -f "$snapshot/units/$file" ]]; then
        cp -p -- "$snapshot/units/$file" "$unit_dir/$file" || rollback_failed=1
      else
        rm -f -- "$unit_dir/$file" || rollback_failed=1
      fi
    done
    systemctl daemon-reload || rollback_failed=1
    for service in "${services[@]}"; do
      if [[ "${enabled[$service]}" == enabled ]]; then
        systemctl enable "ip-list-$service.service" >/dev/null || rollback_failed=1
      fi
    done
    if (( ! rollback_failed )); then
      for service in "${services[@]}"; do
        if [[ "${active[$service]}" == active ]]; then
          systemctl start "ip-list-$service.service" || rollback_failed=1
        fi
      done
    fi
    if (( rollback_failed )); then
      # The normal retention job intentionally ignores recovery-*; keep all evidence for the operator.
      recovery="$backup_root/recovery-${snapshot##*/}"
      if mv -T -- "$snapshot" "$recovery"; then snapshot=$recovery; fi
      echo "Application rollback incomplete. Inspect $snapshot; no database was restored." >&2
    fi
    if [[ -f "$snapshot/database.dump" ]]; then echo "Database backup (not restored): $snapshot/database.dump" >&2; fi
  fi
  rm -rf -- "$staging"
  if (( ! rollback_failed && ! capacity_blocked )); then
    python3 -I "$cleanup_script" || echo "Retention cleanup failed; inspect server storage" >&2
  fi
  exit "$status"
}
trap rollback EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

transaction=1
for service in web worker api; do
  if [[ "${active[$service]}" == active ]]; then systemctl stop "ip-list-$service.service"; fi
done
if [[ "${enabled[api]}" == enabled ]]; then systemctl disable ip-list-api.service >/dev/null; fi
if (( needs_migration )); then
  if ! guard_database init; then capacity_blocked=1; die "Final database space check refused before initialization"; fi
  systemd-run --quiet --wait --pipe --collect --property="EnvironmentFile=$env_file" \
    --property=User=ipguard --property=Group=ipguard --property="WorkingDirectory=$release_dir" \
    "$release_dir/bin/ipguard-worker" -init
fi
for service in worker web; do
  # Respect an existing host/vendor base unit and unrelated local drop-ins.
  if [[ "${load[$service]}" == not-found ]]; then
    install -m 0644 "$release_dir/scripts/systemd/ip-list-$service.service" "$unit_dir/ip-list-$service.service"
  fi
  install -d -m 0755 "$unit_dir/ip-list-$service.service.d"
done
cat > "$unit_dir/ip-list-worker.service.d/release.conf" <<'EOF'
[Service]
User=ipguard
Group=ipguard
EnvironmentFile=/etc/ip-list.env
WorkingDirectory=/opt/ip-list-current
ReadOnlyPaths=/opt/ip-list-releases
ExecStart=
ExecStart=/usr/bin/env INTERNAL_ADDR=127.0.0.1:8082 CONTROL_ADDR=127.0.0.1:3000 /opt/ip-list-current/bin/ipguard-worker
EOF
cat > "$unit_dir/ip-list-web.service.d/release.conf" <<'EOF'
[Service]
User=ipguard
Group=ipguard
EnvironmentFile=/etc/ip-list.env
WorkingDirectory=/opt/ip-list-current
ReadOnlyPaths=/opt/ip-list-releases
ExecStart=
ExecStart=/usr/bin/env CONTROL_ADDR=127.0.0.1:3000 WORKER_URL=http://127.0.0.1:8082 WEB_DIR=/opt/ip-list-current/out PROBE_BIN_DIR=/opt/ip-list-current/bin/latency-probe PROBE_SCRIPT_DIR=/opt/ip-list-current/scripts/latency-probe /opt/ip-list-current/bin/control
EOF
ln -s -- "$release_dir" "$current.next.$$"
mv -Tf -- "$current.next.$$" "$current"; switched=1
systemctl daemon-reload
for service in worker web; do systemctl enable "ip-list-$service.service" >/dev/null; done
systemctl start ip-list-worker.service ip-list-web.service
healthy=0
for ((attempt=0; attempt<30; attempt++)); do
  if health; then healthy=1; break; fi
  sleep 2
done
(( healthy )) || die "Application health, probe download or private-file isolation check failed"
if [[ -n "$previous" && "$previous" != "$release_dir" ]]; then
  ln -s -- "$previous" "$previous_link.next.$"
  mv -Tf -- "$previous_link.next.$" "$previous_link"
fi
committed=1
echo "Successfully deployed $revision"
if [[ -f "$snapshot/database.dump" ]]; then echo "Database backup: $snapshot/database.dump"; fi

# Auxiliary jobs are post-commit. Their failure must not partially roll back a healthy application.
if python3 -I "$release_dir/scripts/install-nightly.py" "$release_dir/scripts/db-diagnostics.py" /usr/local/sbin/ip-list-db-diagnostics \
  && install -m 0644 "$release_dir/scripts/systemd/ip-list-db-diagnostics.service" "$unit_dir/ip-list-db-diagnostics.service" \
  && systemctl daemon-reload && systemctl enable ip-list-db-diagnostics.service && systemctl restart ip-list-db-diagnostics.service; then
  echo "Database diagnostics started"
else
  echo "Warning: diagnostics setup failed after application commit" >&2
fi
if systemctl cat ip-list-daily-scan.timer >/dev/null 2>&1; then
  systemctl disable --now ip-list-daily-scan.timer || echo "Warning: could not disable legacy scan timer" >&2
fi
if systemctl cat ip-list-daily-scan.service >/dev/null 2>&1; then
  systemctl stop ip-list-daily-scan.service || echo "Warning: could not stop legacy scan service" >&2
fi
if ! (install -m 0644 "$release_dir/scripts/capacity_guard.py" /usr/local/sbin/ip-list-capacity-guard.next \
  && mv -fT -- /usr/local/sbin/ip-list-capacity-guard.next /usr/local/sbin/ip-list-capacity-guard \
  && install -m 0755 "$release_dir/scripts/daily-maintenance.sh" /usr/local/sbin/ip-list-daily-maintenance.next \
  && mv -fT -- /usr/local/sbin/ip-list-daily-maintenance.next /usr/local/sbin/ip-list-daily-maintenance); then
  echo "Warning: daily maintenance setup failed after application commit" >&2
fi
