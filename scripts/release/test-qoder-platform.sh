#!/usr/bin/env bash
# Exercise the image as shipped, without a network or an account volume.
set -euo pipefail
image=${1:?image required}
platform=${2:?platform required}
tests=${3:-"$PWD/qoder-harness/tests"}
test -f "$tests/test_account.py"
args=(--platform "$platform" --network none)
docker run --rm "${args[@]}" --read-only --tmpfs /tmp \
  -v "$tests:/opt/at/tests:ro" -e AT_SOURCE=/opt/agentteams \
  --entrypoint python3 "$image" -B -m unittest discover -s /opt/at/tests

status=0
docker run --rm "${args[@]}" -e AGENTTEAMS_WORKER_NAME=offline \
  -e QODER_MODEL_ROUTE=gateway -e AGENTTEAMS_WORKER_GATEWAY_KEY=fixture "$image" || status=$?
if [[ "$status" != 64 ]]; then
  echo "Expected unsupported Qoder gateway startup to exit 64, got $status" >&2
  exit 1
fi

id=$(docker run -d "${args[@]}" --tmpfs /var/lib/qoder-subscription \
  -e AGENTTEAMS_QODER_SUBSCRIPTION=1 -e AGENTTEAMS_WORKER_NAME=offline "$image")
trap 'docker rm -f "$id" >/dev/null' EXIT
for _ in {1..30}; do
  if docker exec "$id" test -S /run/qoder-account.sock; then break; fi
  sleep 1
done
docker exec "$id" test -S /run/qoder-account.sock
for action in status cancel logout status; do
  docker exec "$id" /opt/venv/bin/python -I /opt/at/account.py "$action" 00000000000000000000000000000000 \
    | python3 -c 'import json,sys; sys.exit(json.load(sys.stdin).get("authenticated") is not False)'
done
docker exec --user 10301:10301 "$id" bash -ec '
  test ! -r /run/qoder-account.sock
  test ! -w /run/qoder-account.sock
  test -r /opt/agentteams/entrypoint.sh
  test -x /usr/local/bin/agt
  test -x /usr/local/bin/mc
  test -x /opt/at/qodercli'
