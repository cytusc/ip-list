#!/usr/bin/env bash
# Offline Linux integration. Run only inside a new user+mount+network namespace and chroot.
# No host /etc, /opt, systemd, database or network access is used by the deployer.
set -euo pipefail
here=$(cd "$(dirname "$0")/../.." && pwd)
if [[ "$(uname -s)" != Linux || "$(uname -m)" != x86_64 ]]; then echo "SKIP: requires Linux x86_64 user namespaces"; exit 77; fi
for tool in unshare chroot mount bash python3; do command -v "$tool" >/dev/null || { echo "SKIP: missing $tool"; exit 77; }; done
unshare --user --map-root-user --mount --propagation private --net true 2>/dev/null || {
  echo "SKIP: user/mount/network namespace isolation unavailable"; exit 77;
}
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
# Build two tiny offline fixture archives with the actual packager.
python3 - "$here" "$tmp" <<'PY'
import os, pathlib, shutil, subprocess, sys
root, temp = map(pathlib.Path, sys.argv[1:])
sys.path.insert(0, str(root/"scripts/tests"))
from test_release_layout import ReleaseLayoutTest
case = ReleaseLayoutTest()
case.setUp()
try:
    for digit in ("a", "b"):
        sha = digit * 40
        subprocess.run(["bash", "scripts/ci/package-release.sh"], cwd=case.root, check=True, env={**os.environ, "RELEASE_SHA":sha})
        for path in (case.root/"dist").glob("ip-list-"+sha+"*"):
            shutil.copyfile(path, temp/path.name)
finally:
    case.doCleanups()
PY
unshare --user --map-root-user --mount --propagation private --net --fork bash -se -- "$tmp" "$here" <<'NS'
set -euo pipefail
tmp=$1; here=$2; jail="$tmp/jail"
mkdir "$jail"
mount -t tmpfs -o size=2g tmpfs "$jail"
mkdir -p "$jail"/{usr,etc/systemd/system,opt,run/lock,var/lib,var/tmp/ip-list-cicd/1-1,sim/bin,sim/state,tmp,dev}
# Only tool directories are imported, read-only. Never bind the host root, /etc, /opt or /var.
for dir in /usr/bin /usr/lib /usr/lib64 /lib /lib64 /bin /sbin /usr/sbin /usr/share; do
  [[ -e "$dir" ]] || continue
  if [[ -L "$dir" ]]; then ln -s -- "$(readlink "$dir")" "$jail$dir"
  else mkdir -p "$jail$dir"; mount --bind "$dir" "$jail$dir"; mount -o remount,bind,ro "$jail$dir"; fi
done
mkdir -p "$jail/usr/local/sbin"
# Some distributions supply Python in /usr/local. Use the distro python (/usr/bin/python3).
[[ -x "$jail/usr/bin/python3" ]] || { echo "SKIP: /usr/bin/python3 is required in the fixture"; exit 77; }
touch "$jail/dev/null"; mount --bind /dev/null "$jail/dev/null"
printf 'root:x:0:0::/root:/bin/bash\nipguard:x:999:999::/tmp:/bin/false\npostgres:x:998:998::/tmp:/bin/false\n' > "$jail/etc/passwd"
printf 'root:x:0:\nipguard:x:999:\npostgres:x:998:\n' > "$jail/etc/group"
printf 'CONTROL_INTERNAL_TOKEN=dummy\n' > "$jail/etc/ip-list.env"
printf 'RESERVE_MIB=64\nRESERVE_PERCENT=1\n' > "$jail/etc/ip-list-capacity.conf"
cp "$here"/scripts/{deploy-release.sh,cleanup-deployments.py,capacity_guard.py} "$tmp"/ip-list-*.tar.gz* "$jail/var/tmp/ip-list-cicd/1-1/"
cat > "$jail/sim/bin/systemctl" <<'MOCK'
#!/bin/bash
set -eu
op=$1; shift; prop=''; args=()
while (($#)); do case "$1" in -p) prop=$2; shift 2;; --*) shift;; *) args+=("$1"); shift;; esac; done
for arg in "${args[@]}"; do
  unit=${arg%.service}; base="/etc/systemd/system/$unit.service"; s="/sim/state/$unit"
  case "$op" in
    show) case "$prop" in
      LoadState) [[ -f "$base" ]] && echo loaded || echo not-found;;
      ActiveState) [[ -f "$s.active" ]] && echo active || echo inactive;;
      UnitFileState) if [[ ! -f "$base" ]]; then echo; elif [[ -f "$s.enabled" ]]; then echo enabled; else echo disabled; fi;;
      User) echo ipguard;;
    esac;;
    enable|disable|start|restart) [[ -f "$base" ]] || exit 1
       case "$op" in enable) touch "$s.enabled";; disable) rm -f "$s.enabled";; start|restart) touch "$s.active";; esac;;
    stop) rm -f "$s.active";;
    is-active) [[ -f "$s.active" ]] || exit 3;;
    is-enabled) [[ -f "$s.enabled" ]] || exit 1;;
    cat) [[ -f "$base" ]] || exit 1;;
    *) exit 9;;
  esac
done
MOCK
cat > "$jail/sim/bin/curl" <<'MOCK'
#!/bin/bash
set -eu
[[ ! -f /sim/fail-health ]] || exit 22
case "${@: -1}" in
  */REVISION) printf '404';;
  */login/) test -f /opt/ip-list-current/out/login/index.html;;
  */probe-downloads/install.sh) test -f /opt/ip-list-current/scripts/latency-probe/install.sh;;
  */health) :;;
  *) exit 2;;
esac
MOCK
cat > "$jail/sim/bin/systemd-run" <<'MOCK'
#!/bin/bash
case "$*" in
  *"capacity_guard.py database deploy"*) printf 'host=/run/postgresql port=5432 dbname=fixture user=postgres\t67108864\n';;
  *"capacity_guard.py database init"*) [[ ! -e /sim/fail-capacity ]];;
  *"-init") echo init >> /sim/inits;;
  *) exit 3;;
esac
MOCK
printf '#!/bin/bash\necho fake-dump\n' > "$jail/sim/bin/runuser"
printf '#!/bin/bash\ntest -s "${@: -1}"\n' > "$jail/sim/bin/pg_restore"
printf '#!/bin/bash\nexit 1\n' > "$jail/sim/bin/pg_dump"
printf '#!/bin/bash\nexit 2\n' > "$jail/sim/bin/psql"
printf '#!/bin/bash\nexit 0\n' > "$jail/sim/bin/sleep"
chmod +x "$jail"/sim/bin/*
# All fixed production paths below exist only inside the private filesystem.
env PATH=/sim/bin:/usr/bin:/bin chroot_bin_unused=1 "$(command -v chroot)" "$jail" /bin/bash -se <<'CASES'
set -euo pipefail
cd /var/tmp/ip-list-cicd/1-1
a=$(printf 'a%.0s' {1..40}); b=$(printf 'b%.0s' {1..40})
deploy() { bash ./deploy-release.sh "$1" "./ip-list-$1.tar.gz"; }
touch /sim/fail-capacity
if deploy "$a"; then echo "capacity-denied deployment unexpectedly succeeded"; exit 1; fi
test ! -e /opt/ip-list-current; test ! -e /sim/inits; test ! -e /sim/state/ip-list-worker.active
rm /sim/fail-capacity
touch /sim/fail-health
if deploy "$a"; then echo "fresh deployment unexpectedly succeeded"; exit 1; fi
test ! -e /opt/ip-list-current && test ! -L /opt/ip-list-current
for svc in web worker; do
  test ! -e "/etc/systemd/system/ip-list-$svc.service"
  test ! -e "/sim/state/ip-list-$svc.active"; test ! -e "/sim/state/ip-list-$svc.enabled"
done
rm /sim/fail-health
deploy "$a"
test "$(readlink /opt/ip-list-current)" = "/opt/ip-list-releases/$a"
for svc in web worker; do
  test -s "/etc/systemd/system/ip-list-$svc.service"; test -f "/sim/state/ip-list-$svc.active"; test -f "/sim/state/ip-list-$svc.enabled"
done
test "$(stat -c '%u:%g:%a' /opt/ip-list-current/bin/control)" = '0:0:755'
test "$(stat -c '%u:%g:%a' /opt/ip-list-current/scripts/deploy-release.sh)" = '0:0:644'
test -z "$(find "/opt/ip-list-releases/$a" \( ! -uid 0 -o ! -gid 0 -o -perm /022 \) -print -quit)"
test ! -e /opt/ip-list-current/out/scripts; test -f /opt/ip-list-current/scripts/latency-probe/install.sh
grep -q 'WEB_DIR=/opt/ip-list-current/out ' /etc/systemd/system/ip-list-web.service.d/release.conf
# Mixed previous states must be restored rather than starting everything or enabling all units.
rm /sim/state/ip-list-web.{enabled,active}
printf 'legacy api\n' > /etc/systemd/system/ip-list-api.service
touch /sim/state/ip-list-api.{active,enabled}
printf '# pre-existing web override\n' >> /etc/systemd/system/ip-list-web.service.d/release.conf
sha256sum /etc/systemd/system/ip-list-{web,worker}.service{,.d/release.conf} > /sim/unit-hashes
before=$(wc -l < /sim/inits)
touch /sim/fail-health
if deploy "$b"; then echo "upgrade unexpectedly succeeded"; exit 1; fi
test "$(readlink /opt/ip-list-current)" = "/opt/ip-list-releases/$a"
sha256sum --check /sim/unit-hashes
test -f /sim/state/ip-list-worker.active; test -f /sim/state/ip-list-worker.enabled
test ! -f /sim/state/ip-list-web.active; test ! -f /sim/state/ip-list-web.enabled
test -f /sim/state/ip-list-api.active; test -f /sim/state/ip-list-api.enabled
test "$(wc -l < /sim/inits)" = "$before"
echo "PASS: isolated clean install, clean rollback, upgrade rollback, trusted fingerprint and file ownership"
CASES
NS
