#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."

revision="${RELEASE_SHA:-$(git rev-parse HEAD)}"
[[ "$revision" =~ ^[a-f0-9]{40}$ ]] || { echo "Invalid release revision" >&2; exit 1; }
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
mkdir -p dist "$stage/out" "$stage/bin/latency-probe" "$stage/scripts/"{latency-probe,systemd}

# Only the static export is public. Downloads use the gateway's separate allowlisted route.
test -f out/index.html && test -f out/login/index.html || { echo "Missing static export: run npm run build" >&2; exit 1; }
ship_scripts=(scripts/latency-probe/install.{sh,ps1} scripts/{deploy-release.sh,daily-maintenance.sh,capacity_guard.py,cleanup-deployments.py,db-diagnostics.py,install-nightly.py} scripts/systemd/{ip-list-web,ip-list-worker,ip-list-db-diagnostics}.service)
ship_probes=()
for name in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64.exe windows-arm64.exe; do
  ship_probes+=("bin/latency-probe/latency-probe-$name" "bin/latency-probe/latency-probe-$name.gz")
done
python3 -I scripts/capacity_guard.py package --stage "$stage" --dist "$PWD/dist" out bin/control bin/ipguard-worker "${ship_probes[@]}" "${ship_scripts[@]}"
for path in bin/control bin/ipguard-worker; do
  test -x "$path" || { echo "Missing executable $path" >&2; exit 1; }
  install -m 0755 "$path" "$stage/$path"
done
cp -a out/. "$stage/out/"
for file in "${ship_probes[@]}" "${ship_scripts[@]}"; do
  install -m 0644 "$file" "$stage/$file"
done
printf '%s\n' "$revision" > "$stage/REVISION"
sha256sum backend/internal/ipguard/schema.sql backend/internal/ipguard/web.go backend/internal/ipguard/bootstrap.go | sha256sum | cut -d ' ' -f 1 > "$stage/DATABASE_FINGERPRINT"
# Refuse rather than copying symlinks, non-regular entries, or private files in the UI export.
bad=$(find "$stage" \( ! -type f ! -type d -o -name '.env*' -o -name '.git' \) -print -quit)
[[ -z "$bad" ]] || { echo "Unexpected non-regular or private release entry" >&2; exit 1; }
for name in bin scripts REVISION DATABASE_FINGERPRINT; do
  [[ ! -e "$stage/out/$name" ]] || { echo "Private release path in static export: $name" >&2; exit 1; }
done
tar -czf "dist/ip-list-$revision.tar.gz" -C "$stage" .
(cd dist && sha256sum "ip-list-$revision.tar.gz" > "ip-list-$revision.tar.gz.sha256")
