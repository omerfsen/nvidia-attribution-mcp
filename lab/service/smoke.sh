#!/usr/bin/env bash
# Smoke test the running lab Service: healthz, the openapi version, one create / observation /
# attribution / delete cycle with a three-line syslog observation, and the run identity of the container.
# Prints each check; exits non-zero on the first failure. Writes lab/service/.work/smoke.json.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lab/service/pin.env
. "$here/pin.env"
port=${LAB_PORT_OVERRIDE:-$LAB_PORT}
svc="http://127.0.0.1:$port"
tmp=$(mktemp -d)
att=""
cleanup() {
	if [ -n "$att" ]; then curl -s -o /dev/null -m 5 -X DELETE "$svc/v2/attributor/$att" || true; fi
	rm -rf "$tmp"
}
trap cleanup EXIT

fail() { echo "smoke: FAIL: $*" >&2; exit 1; }
ok() { echo "smoke: ok: $*"; }
# req METHOD PATH [BODYFILE] -> sets $code, body in $tmp/out
req() {
	local args=(-s -m 60 -o "$tmp/out" -w '%{http_code}' -X "$1" "$svc$2")
	[ $# -ge 3 ] && args+=(-H 'Content-Type: application/json' --data-binary "@$3")
	code=$(curl "${args[@]}")
}

req GET /v2/healthz
[ "$code" = 200 ] || fail "healthz answered $code"
[ "$(cat "$tmp/out")" = null ] || fail "healthz body is $(head -c 100 "$tmp/out"), want null"
ok "GET /v2/healthz 200 null"

req GET /openapi.json
[ "$code" = 200 ] || fail "openapi.json answered $code"
version=$(jq -r .info.version "$tmp/out")
[ "$version" = "$SERVICE_VERSION" ] || fail "openapi info.version is $version, want $SERVICE_VERSION"
ok "openapi info.version $version"

# A unique job id per run, so a leftover session from an earlier run cannot give 409.
job="lab-smoke-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
jq -n --arg job "$job" '{
  workload: {
    id: $job, type: "slurm", scheduler: "slurm",
    job_start_time: "2026-08-06T18:00:00+00:00", job_end_time: "2026-08-06T20:00:00+00:00",
    interest_start_time: "2026-08-06T18:00:00+00:00", interest_end_time: "2026-08-06T20:00:00+00:00",
    timezone: "UTC", status: "NODE_FAIL",
    nodes: {"node-a": [0,1,2,3,4,5,6,7], "node-b": [8,9,10,11,12,13,14,15]},
    name: $job, username: "", framework: "pytorch"
  },
  metadata: {cluster: "", agent: "nvidia-attribution-mcp-lab/smoke", tenant: "", ruleset: ""}
}' >"$tmp/create.json"
req POST /v2/attributor "$tmp/create.json"
[ "$code" = 201 ] || fail "create answered $code"
att=$(jq -r .attributor_id "$tmp/out")
[[ "$att" =~ ^[0-9]{1,20}$ ]] || fail "attributor_id is not decimal digits"
ok "POST /v2/attributor 201 (id is ${#att} decimal digits)"

ns() { echo "$(date -u -d "$1" +%s)000000000"; }
lines=(
	"2026-08-06T18:29:00+00:00 node-a systemd[1]: Started sample training scope."
	"2026-08-06T18:39:00+00:00 node-a kernel: NVRM: Xid (PCI:0000:84:00): 79,"
	"2026-08-06T19:09:00+00:00 node-a systemd[1]: Stopped sample training scope."
)
entries=$(for l in "${lines[@]}"; do
	jq -cn --arg b "$l" --argjson ts "$(ns "${l%% *}")" '{body: $b, ts: $ts, resources: [{kind: "node", hostname: "node-a"}]}'
done | jq -cs .)
jq -n --arg body "$entries" '{
  context: {time_interval: {start: "2026-08-06T18:00:00+00:00", end: "2026-08-06T20:00:00+00:00"}, source: "syslog"},
  body: $body
}' >"$tmp/obs.json"
req POST "/v2/attributor/$att/observation" "$tmp/obs.json"
[ "$code" = 201 ] || fail "observation answered $code"
obs_id=$(jq -r .observation_id "$tmp/out")
accepted=$(jq -r .ingest.accepted "$tmp/out")
[ "$accepted" = 3 ] || fail "ingest accepted $accepted entries, want 3: $(jq -c .ingest "$tmp/out")"
ok "POST observation 201, accepted 3, dropped $(jq -c .ingest.dropped "$tmp/out")"

req POST "/v2/attributor/$att/observation" "$tmp/obs.json"
[ "$code" = 409 ] || fail "duplicate observation answered $code, want 409"
dup_keys=$(jq -c 'keys' "$tmp/out")
ok "duplicate observation 409, body keys $dup_keys"

req GET "/v2/attributor/$att/attribution?include_decision_graph=true&include_interesting=true"
[ "$code" = 200 ] || fail "attribution answered $code"
cp "$tmp/out" "$here/.work/smoke-attribution.json"
model=$(jq -r .model_type "$tmp/out")
outcome=$(jq -r .verdict.attribution_outcome "$tmp/out")
root=$(jq -r '.verdict.root_symptom.symptom // .verdict.root_symptom // empty | tostring' "$tmp/out")
in_ctx=$(jq --argjson id "$obs_id" '[.observation_context[]? | tostring] | index($id | tostring) != null' "$tmp/out")
[ "$model" = AttributionResponseV2 ] || fail "model_type is $model"
[ "$in_ctx" = true ] || fail "observation $obs_id not in observation_context"
[ "$outcome" = "Fail InfraHW" ] || fail "attribution_outcome is \"$outcome\", want \"Fail InfraHW\" for the XID 79 line"
[ "$root" = XID-79-GPU_HAS_FALLEN_OFF_THE_BUS ] || fail "root symptom is \"$root\", want XID-79-GPU_HAS_FALLEN_OFF_THE_BUS"
ok "GET attribution 200 $model, outcome \"$outcome\", root $root, observation in observation_context"
echo "smoke: root_symptom: $(jq -c '.verdict.root_symptom' "$tmp/out" | head -c 400)"

req DELETE "/v2/attributor/$att"
[ "$code" = 204 ] || fail "delete answered $code"
gone=$att
att=""
ok "DELETE 204"
req DELETE "/v2/attributor/$gone"
[ "$code" = 404 ] || fail "second delete answered $code, want 404"
ok "second DELETE 404"

# The run identity, seen from inside and from the engine. Each check below was shown to fail once with
# its run-line flag removed (docs/build-log.md), so it can tell the flag is missing.
in_c() { docker exec "$LAB_CONTAINER" "$@"; }
uid=$(in_c id -u)
[ "$uid" = "$LAB_UID" ] || fail "container uid is $uid"
# --read-only: the root mount must carry ro, and /var/tmp (1777 in the image, so writable by any uid on a
# writable root) must refuse a file. /app alone proves nothing: it is root-owned 0755.
root_opts=$(in_c cat /proc/mounts | awk '$2 == "/" { o = $4 } END { print o }')
[[ ",$root_opts," == *,ro,* ]] || fail "root mount is mounted ${root_opts%%,*}, want ro"
in_c sh -c 'echo x >/var/tmp/.lab-smoke-probe' 2>/dev/null && fail "/var/tmp is writable: the root is not read-only"
egress=$(in_c /app/.venv/bin/python -c '
import socket
try:
    socket.create_connection(("1.1.1.1", 443), timeout=3); print("open")
except OSError as e:
    print("blocked")')
[ "$egress" = blocked ] || fail "the container reached 1.1.1.1:443"
dns=$(in_c /app/.venv/bin/python -c '
import socket
try:
    socket.getaddrinfo("example.com", 443); print("resolved")
except OSError:
    print("blocked")')
[ "$dns" = blocked ] || fail "the container resolved example.com"
# --workers 1: extra workers run as multiprocessing.spawn children, not as "uvicorn" processes, so count
# every process in the container. No docker exec is running at this point.
procs=$(docker top "$LAB_CONTAINER" -eo pid | tail -n +2 | grep -c . || true)
[ "$procs" = 1 ] || fail "$procs processes in the container, want 1 (one uvicorn worker, nothing else)"
# --cap-drop=ALL and no-new-privileges: a non-root uid has CapEff 0 anyway, so check every set, and the
# bounding set above all, plus NoNewPrivs.
in_c cat /proc/1/status >"$tmp/status"
for set in CapInh CapPrm CapEff CapBnd CapAmb; do
	v=$(awk -v k="$set:" '$1 == k { print $2 }' "$tmp/status")
	[ "$v" = 0000000000000000 ] || fail "$set is \"$v\", want 0000000000000000"
done
nnp=$(awk '$1 == "NoNewPrivs:" { print $2 }' "$tmp/status")
[ "$nnp" = 1 ] || fail "NoNewPrivs is \"$nnp\", want 1"
# Peak RSS of the Service process (VmHWM), and the cgroup's memory.peak, which also counts page cache.
hwm_kib=$(awk '$1 == "VmHWM:" { print $2 }' "$tmp/status")
peak=$(in_c cat /sys/fs/cgroup/memory.peak 2>/dev/null || echo 0)
ok "uid $uid, root mount ro, /var/tmp refused, egress blocked, DNS blocked, 1 process, all cap sets 0, NoNewPrivs 1"
ok "peak RSS (VmHWM) $((hwm_kib / 1024)) MiB, cgroup memory.peak $((peak / 1048576)) MiB"

jq -n --arg version "$version" --arg outcome "$outcome" --arg root "$root" --arg uid "$uid" \
	--argjson peak "$peak" --argjson hwm "$hwm_kib" --argjson procs "$procs" \
	--arg image "$(docker inspect -f '{{.Image}}' "$LAB_CONTAINER")" '{
  service_version: $version, attribution_outcome: $outcome, root_symptom: $root,
  container_uid: ($uid|tonumber), container_processes: $procs, peak_rss_bytes: ($hwm * 1024),
  cgroup_memory_peak_bytes: $peak, image_id: $image,
  checks: ["healthz null", "openapi 2.0.0", "create 201", "observation 201 accepted 3", "duplicate 409",
           "attribution 200 AttributionResponseV2", "verdict Fail InfraHW", "root XID-79-GPU_HAS_FALLEN_OFF_THE_BUS",
           "delete 204", "delete again 404", "non-root", "root mount ro", "/var/tmp not writable",
           "no egress", "no DNS", "one process", "CapInh CapPrm CapEff CapBnd CapAmb all 0", "NoNewPrivs 1"]
}' >"$here/.work/smoke.json"
echo "smoke: all checks passed"
