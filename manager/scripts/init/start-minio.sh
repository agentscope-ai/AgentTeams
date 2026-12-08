#!/bin/bash
# start-minio.sh - Start the embedded MinIO sidecar for the local MinIO provider.
#
# External S3/RustFS deployments use AGENTTEAMS_STORAGE_PROVIDER=s3|oss and
# talk to their own endpoint; the sidecar must stay out of that path. The
# sidecar also refuses weak/missing credentials instead of falling back to
# the historical admin/admin pair, which MinIO rejects (password < 8 chars).

provider="${AGENTTEAMS_STORAGE_PROVIDER:-minio}"
provider="$(printf "%s" "$provider" | tr "[:upper:]" "[:lower:]")"
if [ -n "$provider" ] && [ "$provider" != "minio" ]; then
    endpoint="${AGENTTEAMS_FS_ENDPOINT:-<unset>}"
    echo "minio sidecar skipped: AGENTTEAMS_STORAGE_PROVIDER=$provider uses external S3 endpoint $endpoint"
    exec sleep infinity
fi

minio_user="${AGENTTEAMS_MINIO_USER:-${AGENTTEAMS_ADMIN_USER:-admin}}"
minio_password="${AGENTTEAMS_MINIO_PASSWORD:-${AGENTTEAMS_ADMIN_PASSWORD:-}}"
if [ -z "$minio_password" ]; then
    echo "FATAL: embedded MinIO needs a root password; set AGENTTEAMS_MINIO_PASSWORD (or AGENTTEAMS_ADMIN_PASSWORD) to a value of at least 8 characters." >&2
    echo "       The supported installer generates this value; zero-env boot is not a supported path." >&2
    exit 0
fi
if [ "${#minio_password}" -lt 8 ]; then
    echo "FATAL: embedded MinIO root password is shorter than 8 characters; set AGENTTEAMS_MINIO_PASSWORD (or AGENTTEAMS_ADMIN_PASSWORD) to a longer value." >&2
    exit 0
fi

export MINIO_ROOT_USER="$minio_user"
export MINIO_ROOT_PASSWORD="$minio_password"

mkdir -p /data/minio

exec minio server /data/minio --console-address ":9001" --address ":9000"
