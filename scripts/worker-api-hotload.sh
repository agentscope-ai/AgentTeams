#!/usr/bin/env bash
# Temporary bridge for a running managed Docker Worker until its next restart.
set -euo pipefail
container=${1:?Usage: worker-api-hotload.sh container runtime}
case "${2:-}" in codex|claudecode|deepseek-harness|qwenpaw|hermes) runtime=$2 ;; *) exit 2 ;; esac
lib=$(cd "$(dirname "$0")/../shared/lib" && pwd)
docker exec "$container" python3 -c '
import os,socket
assert os.environ["AGENTTEAMS_WORKER_CR_NAME"] and os.environ["AGENTTEAMS_WORKER_NAME"]
assert os.environ.get("AGENTTEAMS_AGENT_ROLE","worker") in ("worker","leader")
with socket.socket() as s: s.bind(("0.0.0.0",18961))
'
dir=$(docker exec "$container" mktemp -d /tmp/worker-api.XXXXXXXX)
for source in "$lib"/worker_api.py "$lib"/worker_api_*.py; do
    file=$(basename "$source")
    docker exec -i "$container" sh -c 'cat > "$1"' sh "$dir/$file" < "$source"
done
docker exec -d -e PYTHONPATH=/opt/agentteams/scripts/lib "$container" python3 "$dir/worker_api.py" "$runtime"
docker exec "$container" python3 -c '
import socket,time
for attempt in range(30):
    try:
        socket.create_connection(("127.0.0.1",18961),timeout=1).close()
        break
    except OSError:
        time.sleep(.1)
else:
    raise SystemExit("Worker API unavailable. Check Harness dependencies.")
'
echo "Internal listener ready. No gateway route was created."
