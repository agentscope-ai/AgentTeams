# Loop pause/resume e2e (#1431 / #1402)

Exercise the Controller HTTP API, embedded Loop CR, object store and Project MCP
in fresh processes. Check both pause orders, the independent user veto, Worker
and Manager permission checks, and a real concurrent pause between the ETag
read and iteration commit. Both Controller workflow and MCP readiness must
stay empty until release. Each case uses a unique historical Task lookup
record for the Loop CR and removes only that record at teardown.

## Skip conditions

The whole file skips when `E2E_CONTROLLER_URL` is unset, `E2E_MINIO != "1"`,
or any of `E2E_K8S_API_URL` / `E2E_K8S_CA` / `E2E_K8S_NAMESPACE` /
`E2E_K8S_TOKEN` is missing — the skip reason names exactly which vars are
absent. In a normal dev checkout all of them are absent, so
`pytest plugins/tests/teamharness/e2e -q` reports all-skipped. The
worker/manager role-boundary tokens (`E2E_K8S_WORKER_TOKEN` /
`E2E_K8S_MANAGER_TOKEN`) are NOT skip conditions: a run without them fails
loudly, because the role boundary must be exercised, not skipped.

## Prerequisites (for a real run)

- A reachable **object store** (RustFS or MinIO, S3-compatible) with the
  `mc` CLI on `PATH`.
- A running **agentteams-controller** in **embedded** kube mode (see below)
  that talks to that object store, with auth enabled (CLI token). Embedded
  mode is required: the Loop CR is created through the embedded
  kube-apiserver, and the role-boundary identities are entries in its
  static token file.
- Python 3.11 with `pytest` installed.

## Running locally (embedded controller, single machine)

```bash
# 1. object store (RustFS or MinIO, any S3 engine on :9000)
minio server /tmp/e2e-minio/data --address :9000 --console-address :9001 &
export MC_HOST_agentteams=http://minioadmin:minioadmin@127.0.0.1:9000
mc mb --ignore-existing agentteams/agentteams-storage

# 2. controller in embedded mode (kube-apiserver must be on PATH)
CGO_ENABLED=1 go -C agentteams-controller build -o /tmp/agentteams-controller ./cmd/controller
AGENTTEAMS_KUBE_MODE=embedded \
AGENTTEAMS_DATA_DIR=/tmp/at-e2e/data \
AGENTTEAMS_CONFIG_DIR=/tmp/at-e2e/config \
AGENTTEAMS_CRD_DIR="$PWD/agentteams-controller/config/crd" \
AGENTTEAMS_HTTP_ADDR=127.0.0.1:18090 \
AGENTTEAMS_FS_ENDPOINT=http://127.0.0.1:9000 \
AGENTTEAMS_FS_ACCESS_KEY=minioadmin \
AGENTTEAMS_FS_SECRET_KEY=minioadmin \
AGENTTEAMS_FS_BUCKET=agentteams-storage \
AGENTTEAMS_STORAGE_PREFIX=agentteams/agentteams-storage \
AGENTTEAMS_MATRIX_URL=http://127.0.0.1:9000 \
nohup /tmp/agentteams-controller > /tmp/at-e2e/controller.log 2>&1 &
echo $! > /tmp/at-e2e/controller.pid

# AGENTTEAMS_MATRIX_URL pointed at the object store is deliberate: the init
# loop counts any HTTP answer as "Matrix ready" (only connection errors
# retry), so registerAdmin fails fast and non-fatally and the CLI token is
# minted within seconds instead of after the 5-minute Matrix wait.

# 3. wait for the CLI token (written to /var/run/agentteams/cli-token;
#    pre-create the directory owned by your user if the controller can't)
until [ -s /var/run/agentteams/cli-token ]; do sleep 1; done

# 4. role-boundary identities: the embedded apiserver reads its static
#    token file (--token-auth-file) at STARTUP only, so the two identities
#    need a restart. The file is written only-if-absent by the apiserver
#    bootstrap, so appending never clobbers the admin line; etcd (kine),
#    the CRDs and the bucket all survive the restart.
WORKER_TOKEN="$(openssl rand -hex 32)"
MANAGER_TOKEN="$(openssl rand -hex 32)"
printf '%s,system:serviceaccount:default:agentteams-worker-e2e,worker-e2e,""\n' \
  "$WORKER_TOKEN" >> /tmp/at-e2e/data/pki/token.csv
printf '%s,system:serviceaccount:default:agentteams-manager,mgr-e2e,""\n' \
  "$MANAGER_TOKEN" >> /tmp/at-e2e/data/pki/token.csv
printf '%s' "$WORKER_TOKEN" > /tmp/at-e2e/e2e-worker-token
printf '%s' "$MANAGER_TOKEN" > /tmp/at-e2e/e2e-manager-token
kill "$(cat /tmp/at-e2e/controller.pid)" 2>/dev/null || true
sleep 2
pkill -x kube-apiserver 2>/dev/null || true
sleep 1
AGENTTEAMS_KUBE_MODE=embedded \
AGENTTEAMS_DATA_DIR=/tmp/at-e2e/data \
AGENTTEAMS_CONFIG_DIR=/tmp/at-e2e/config \
AGENTTEAMS_CRD_DIR="$PWD/agentteams-controller/config/crd" \
AGENTTEAMS_HTTP_ADDR=127.0.0.1:18090 \
AGENTTEAMS_FS_ENDPOINT=http://127.0.0.1:9000 \
AGENTTEAMS_FS_ACCESS_KEY=minioadmin \
AGENTTEAMS_FS_SECRET_KEY=minioadmin \
AGENTTEAMS_FS_BUCKET=agentteams-storage \
AGENTTEAMS_STORAGE_PREFIX=agentteams/agentteams-storage \
AGENTTEAMS_MATRIX_URL=http://127.0.0.1:9000 \
nohup /tmp/agentteams-controller >> /tmp/at-e2e/controller.log 2>&1 &
echo $! > /tmp/at-e2e/controller.pid
until [ -s /var/run/agentteams/cli-token ]; do sleep 1; done

# 5. run the e2e suite
E2E_CONTROLLER_URL=http://127.0.0.1:18090 \
E2E_MINIO=1 \
E2E_CONTROLLER_TOKEN="$(cat /var/run/agentteams/cli-token)" \
E2E_K8S_API_URL=https://127.0.0.1:6443 \
E2E_K8S_CA=/tmp/at-e2e/data/pki/ca.crt \
E2E_K8S_NAMESPACE=default \
E2E_K8S_TOKEN="$(cat /var/run/agentteams/cli-token)" \
E2E_K8S_WORKER_TOKEN="$(cat /tmp/at-e2e/e2e-worker-token)" \
E2E_K8S_MANAGER_TOKEN="$(cat /tmp/at-e2e/e2e-manager-token)" \
AGENTTEAMS_FS_ENDPOINT=http://127.0.0.1:9000 \
AGENTTEAMS_FS_ACCESS_KEY=minioadmin \
AGENTTEAMS_FS_SECRET_KEY=minioadmin \
AGENTTEAMS_STORAGE_PREFIX=agentteams/agentteams-storage \
pytest plugins/tests/teamharness/e2e -q -rs
```

The same sequence, automated, is the `loop-pause-e2e` job in
`.github/workflows/test-controller.yml`.
