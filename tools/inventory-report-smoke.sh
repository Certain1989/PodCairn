#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Offline snapshot inventory comparison in the exact read-only scratch image.
# Synthetic archive and credentials only; no network, no host /tmp mount.
set -euo pipefail
export LC_ALL=C
[[ $# == 2 && $1 =~ ^sha256:[a-f0-9]{64}$ && -d $2 ]]
image=$1
root=$(mktemp -d "$2/inventory.XXXXXX")
cid=""
cleanup() {
  if [[ -n $cid ]]; then docker rm -f "$cid" >/dev/null || true; fi
  sudo rm -rf -- "$root"
}
trap cleanup EXIT
# The runner account cannot list the private tree, so name every directory.
dirs=(config media backup report scratch)
sudo mkdir "${dirs[@]/#/$root/}"
sudo chown -R 65534:65534 "$root"
sudo chmod 0700 "$root" "${dirs[@]/#/$root/}"
base=(--pull never --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
roots=(--mount "type=bind,src=$root/config,dst=/config" --mount "type=bind,src=$root/media,dst=/media")
docker run --rm "${base[@]}" "${roots[@]}" -e MANAGEMENT_MODE=headless "$image" init-archive >/dev/null

# Publish one catalogue snapshot through the supported manual backup form.
password=$(openssl rand -hex 24)
cid=$(docker run -d "${base[@]}" "${roots[@]}" --mount "type=bind,src=$root/backup,dst=/backup" \
  -e MANAGEMENT_MODE=basic -e LISTEN_ADDR=127.0.0.1:8080 -e AUTH_USER=synthetic -e AUTH_PASSWORD="$password" \
  -e PUBLIC_ORIGIN=https://podcairn.invalid -e TRUSTED_PROXY_IP=127.0.0.1 "$image")
pid=$(docker inspect --format '{{.State.Pid}}' "$cid")
request() {
  # The synthetic Basic credential reaches curl on stdin, not argv.
  printf 'user = "synthetic:%s"\n' "$password" | sudo nsenter --target "$pid" --net curl --config - --noproxy '*' \
    --silent --max-time 5 -H 'Host: podcairn.invalid' -H 'X-Forwarded-Proto: https' -H 'X-Forwarded-For: 192.0.2.1' "$@"
}
for attempt in $(seq 1 20); do
  if [[ $(request -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/healthz || true) == 200 ]]; then break; fi
  sleep 1
done
# Management reads and writes refuse rather than queue while the catalogue
# is busy (for example during the first scheduler pass), so retry a bounded
# number of times on that explicit refusal only.
page=""
for attempt in $(seq 1 20); do
  if page=$(request --fail --include http://127.0.0.1:8080/backup); then break; fi
  page=""
  sleep 1
done
cookie=$(sed -n 's/^[Ss]et-[Cc]ookie: \(__Host-podcairn-session=[^;]*\);.*/\1/p' <<< "$page" | tr -d '\r')
csrf=$(sed -n 's/.*name="csrf" value="\([0-9a-f]*\)".*/\1/p' <<< "$page" | head -n 1)
[[ -n $cookie && -n $csrf ]]
status=""
for attempt in $(seq 1 20); do
  status=$(request -o /dev/null -w '%{http_code}' -H "Cookie: $cookie" -H 'Origin: https://podcairn.invalid' \
    --data-urlencode "csrf=$csrf" --data-urlencode action=now --data-urlencode confirm=yes http://127.0.0.1:8080/backup || true)
  if [[ $status != 409 ]]; then break; fi
  sleep 1
done
[[ $status == 303 ]]
snapshot=""
for attempt in $(seq 1 60); do
  snapshot=$(sudo find "$root/backup/catalogue" -mindepth 1 -maxdepth 1 -type d -name 'snapshot-*' -printf '%f\n' 2>/dev/null || true)
  if [[ -n $snapshot ]] && sudo test -f "$root/backup/catalogue/$snapshot/snapshot.json"; then break; fi
  snapshot=""
  sleep 1
done
[[ $snapshot =~ ^snapshot-[A-Za-z0-9_-]+$ ]]
unset password
docker stop --time 15 "$cid" >/dev/null
test "$(docker inspect --format '{{.State.ExitCode}}' "$cid")" = 0
docker rm "$cid" >/dev/null
cid=""

# The documented invocation: read-only inputs, a separate private report
# mount, and neither /tmp nor an explicit scratch override.
inputs=(--mount "type=bind,src=$root/backup,dst=/backup,readonly"
  --mount "type=bind,src=$root/media,dst=/mnt/archive-media,readonly"
  --mount "type=bind,src=$root/report,dst=/mnt/report")
check_report() {
  sudo test "$(sudo find "$root/report" -mindepth 1 -printf '%f\n')" = "$1"
  sudo jq -se --arg id "${snapshot#snapshot-}" '.[0].type == "header" and .[0].snapshot_id == $id
    and .[-1].type == "footer" and .[-1].report_complete == true' \
    "$root/report/$1" >/dev/null
}
docker run --rm "${base[@]}" "${inputs[@]}" "$image" inventory-report \
  "/backup/catalogue/$snapshot" /mnt/archive-media /mnt/report/inventory.jsonl
check_report inventory.jsonl
# An existing report is never replaced.
if docker run --rm "${base[@]}" "${inputs[@]}" "$image" inventory-report \
  "/backup/catalogue/$snapshot" /mnt/archive-media /mnt/report/inventory.jsonl 2>/dev/null; then exit 1; fi
sudo rm -- "$root/report/inventory.jsonl"
# An explicit operator scratch location is honoured, not overwritten.
docker run --rm "${base[@]}" "${inputs[@]}" --mount "type=bind,src=$root/scratch,dst=/mnt/scratch" \
  -e SQLITE_TMPDIR=/mnt/scratch "$image" inventory-report \
  "/backup/catalogue/$snapshot" /mnt/archive-media /mnt/report/scratch.jsonl
check_report scratch.jsonl
sudo test -z "$(sudo ls -A "$root/scratch")"
echo "Offline inventory report verified in the read-only image"
