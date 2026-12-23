#!/usr/bin/env bash
# Copyright (c) 2026, Oracle and/or its affiliates.
# Licensed under the Universal Permissive License v 1.0 as shown at
# https://oss.oracle.com/licenses/upl.
#
# Exercise a disposable deployment of examples/097_safe_scale_in/storage.yaml.
# On failure leave the deployment intact for diagnosis.
set -euo pipefail
umask 077
context=${1:?explicit Kubernetes context required}
namespace=${2:?disposable namespace required}
material=${3:?example management material directory required}
work=$(mktemp -d)
forward=
watcher=
cleanup() {
  for pid in "$forward" "$watcher"; do
    if [[ -n "$pid" ]]; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    fi
  done
  rm -f "$work/forward.log" "$work/drain.log"
  rmdir "$work"
}
trap cleanup EXIT

k=(kubectl --context "$context" -n "$namespace")
resource=coh/safe-storage
target=safe-storage-2
snapshot() {
  "${k[@]}" get pods -l coherenceDeployment=safe-storage -o json |
    jq -ec '[.items[] | select(.metadata.deletionTimestamp == null) |
      [.metadata.name, .metadata.uid, (.status.containerStatuses[] | select(.name=="coherence") | .containerID)]] | sort'
}
ready() {
  "${k[@]}" wait --for=condition=Ready "$resource" --timeout=180s
  "${k[@]}" get "$resource" -o json | jq -e --argjson n "$1" --arg cluster "safe-storage-$namespace" '
    .spec.cluster == $cluster and .spec.scaling.drain != null and .spec.replicas == $n and
    .status.observedReplicas == $n and .status.readyReplicas == $n and .status.drain == null' >/dev/null
}
ready 3
if "${k[@]}" logs "$target" -c coherence | grep -F 'NoSuchMethodError' | grep -F 'Cluster.getLocalMember'; then
  echo "The Operator MBean cannot resolve the local Coherence member" >&2
  exit 1
fi
before=$(snapshot)
[[ $(jq 'length' <<<"$before") == 3 ]]
survivors=$(jq -c '.[0:2]' <<<"$before")
pod_uid=$(jq -er --arg target "$target" '.[] | select(.[0] == $target) | .[1]' <<<"$before")
ip=$("${k[@]}" get pod "$target" -o jsonpath='{.status.podIP}')

# Verify the member independently of the Operator. A forwarded cluster MBean
# may identify the management senior even when we connect to the target Pod.
"${k[@]}" port-forward --address 127.0.0.1 "pod/$target" :30000 >"$work/forward.log" 2>&1 &
forward=$!
for _ in {1..60}; do
  port=$(sed -n 's/.*127\.0\.0\.1:\([0-9]*\) .*/\1/p' "$work/forward.log")
  [[ -n "$port" ]] && break
  sleep 0.5
done
[[ -n "$port" ]] || { cat "$work/forward.log" >&2; exit 1; }
management() {
  printf 'Authorization: Basic %s\n' "$(printf '%s:%s' "$(cat "$material/username")" \
    "$(cat "$material/password")" | base64 | tr -d '\r\n')" |
    curl --noproxy '*' --silent --show-error --fail --max-time 10 --header @- \
      --resolve "management.example:$port:127.0.0.1" --cacert "$material/ca.pem" \
      --cert "$material/client.pem" --key "$material/client.key" \
      "https://management.example:$port/management/coherence/cluster$1"
}
node=$(management '/members?fields=nodeId,memberName,unicastAddress&links=' |
  jq -er --arg pod "$target" --arg ip "$ip" '
    [.items[] | select(.memberName==$pod and (.unicastAddress|split("/")|last)==$ip)] |
    select(length==1) | .[0].nodeId | tonumber')
expected=$(management "/members/$node/drain" |
  jq -er 'select(.protocolVersion==1 and .draining==false) | .targetUid | select(length>0)')
echo "Expecting $target ($ip) to drain member $node"
kill "$forward" 2>/dev/null || true
wait "$forward" 2>/dev/null || true
forward=

"${k[@]}" get "$resource" --watch -o jsonpath='{.status.phase}{" "}{.status.drain.podUid}{" "}{.status.drain.targetUid}{" "}{.status.drain.state}{" "}{.status.drain.phase}{"\n"}' >"$work/drain.log" &
watcher=$!
for _ in {1..30}; do
  [[ -s "$work/drain.log" ]] && break
  sleep 1
done
[[ -s "$work/drain.log" ]]
"${k[@]}" scale "$resource" --current-replicas=3 --replicas=2
"${k[@]}" wait --for=delete "pod/$target" --timeout=180s
ready 2
grep -F " $pod_uid $expected DRAINED Committing" "$work/drain.log"
[[ $(snapshot) == "$survivors" ]]
echo "Certified target removed, both original survivors running"

# One remaining storage member cannot keep one backup. Prove that a reversal
# withdraws the operation and does not recreate either Pod or container.
"${k[@]}" scale "$resource" --current-replicas=2 --replicas=1
"${k[@]}" wait --for='jsonpath={.status.drain.state}=BLOCKED' "$resource" --timeout=90s
"${k[@]}" get "$resource" -o json | jq -e '
  .status.observedReplicas == 2 and .status.drain.pod == "safe-storage-1" and
  any(.status.conditions[]; .type=="ScaleInBlocked" and .status=="True" and
    (.message|contains("INSUFFICIENT_TOPOLOGY")))' >/dev/null
[[ $("${k[@]}" get sts safe-storage -o jsonpath='{.spec.replicas}') == 2 ]]
[[ $(snapshot) == "$survivors" ]]
"${k[@]}" scale "$resource" --current-replicas=1 --replicas=2
ready 2
[[ $(snapshot) == "$survivors" ]]
echo "Blocked scale-in withdrawn, both original survivors running"
