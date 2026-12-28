#!/usr/bin/env bash
# Copyright (c) 2026, Oracle and/or its affiliates.
# Licensed under the Universal Permissive License v 1.0 as shown at
# https://oss.oracle.com/licenses/upl.
#
# Run against an installed Operator on an explicitly selected test cluster.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
context=${1:?explicit Kubernetes context required}
# Pin the multi-platform 27.01-SNAPSHOT index until the GA image is published.
export COHERENCE_IMAGE=${COHERENCE_IMAGE:-phx.ocir.io/odx-stateservice/coherence-ce@sha256:8c064d6820da27032f32e7ab5d317dcaab8bb11fb7558ac873dd528dc8de2ca1}
sample=examples/097_safe_scale_in
material=$(mktemp -d)
namespace=
cleanup() {
  local rc=$?
  rm -rf "$material"
  if [[ -n "$namespace" ]]; then
    if (( rc != 0 )); then
      "${k[@]}" get pods,sts,coh -o wide || true
      "${k[@]}" get events --sort-by=.lastTimestamp | tail -40 || true
      "${k[@]}" get coh safe-storage -o json | jq '.status' || true
      "${k[@]}" logs -l coherenceDeployment=safe-storage -c coherence --prefix --tail=30 || true
    fi
    kubectl --context "$context" delete namespace "$namespace" --timeout=120s
  fi
}
trap cleanup EXIT

# Trust just the two short-lived test certificates. Never put a password on
# the command line or under the directory uploaded as a CI artifact.
(
  cd "$material"
  printf 'operator' > username
  for file in password storepass.txt keypass.txt trustpass.txt; do
    openssl rand -hex 24 | tr -d '\n' > "$file"
  done
  keytool -genkeypair -alias server -keyalg RSA -keysize 2048 -validity 2 \
    -dname CN=management.example -ext SAN=dns:management.example \
    -storetype JKS -keystore server.jks -storepass:file storepass.txt -keypass:file keypass.txt
  keytool -exportcert -rfc -alias server -keystore server.jks -storepass:file storepass.txt -file ca.pem
  openssl req -new -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=operator \
    -keyout client.key -out client.pem
  keytool -importcert -noprompt -alias client -file client.pem \
    -storetype JKS -keystore truststore.jks -storepass:file trustpass.txt
)

# Generate a short, unique namespace. Never adopt an existing deployment.
namespace=$(kubectl --context "$context" create -f - -o jsonpath='{.metadata.name}' <<'YAML'
apiVersion: v1
kind: Namespace
metadata:
  generateName: drain-
YAML
)
export NAMESPACE="$namespace"
k=(kubectl --context "$context" -n "$namespace")
echo "Testing $COHERENCE_IMAGE in $context/$namespace"
"${k[@]}" create secret generic management-stores \
  --from-file="$material/server.jks" --from-file="$material/storepass.txt" \
  --from-file="$material/keypass.txt" --from-file="$material/truststore.jks" \
  --from-file="$material/trustpass.txt"
"${k[@]}" create secret generic management-ca --from-file="$material/ca.pem"
"${k[@]}" create secret tls management-client --cert="$material/client.pem" --key="$material/client.key"
"${k[@]}" create secret generic management-auth --from-file="$material/username" --from-file="$material/password"
"${k[@]}" create configmap management-login --from-file="$sample/jaas.conf"
# Pass these names literally so envsubst only replaces the example placeholders.
# shellcheck disable=SC2016
envsubst '${NAMESPACE} ${COHERENCE_IMAGE}' < "$sample/storage.yaml" | "${k[@]}" create -f -
"${k[@]}" wait --for=condition=Ready coherence/safe-storage --timeout=10m
bash test/safe-scale-in/verify.sh "$context" "$namespace" "$material"
