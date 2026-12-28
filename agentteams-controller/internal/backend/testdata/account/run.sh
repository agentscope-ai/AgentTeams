#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../../.."
export AGENTTEAMS_TEST_ACCOUNT_BACKEND=${1:?specify docker or kind}
image=agentteams-account-fixture:local
docker build --provenance=false -t "$image" internal/backend/testdata/account
if [[ "$1" == kind ]]; then
  work=$(mktemp -d)
  export KUBECONFIG="$work/config"
  cluster="at-account-$$-$RANDOM"
  trap 'kind delete cluster --name "$cluster"' EXIT
  kind create cluster --name "$cluster" --wait 120s
  kind load docker-image --name "$cluster" "$image"
  kubectl apply -f config/crd/workers.agentteams.io.yaml
  kubectl wait --for=condition=Established crd/workers.agentteams.io --timeout=30s
fi
go test -count=1 -timeout=5m -run '^TestAccountLifecycle$' -v ./internal/backend
