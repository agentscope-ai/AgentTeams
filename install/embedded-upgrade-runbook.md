# Embedded Docker rollout after the controller upgrade

These commands use Bash, Docker, and `jq` on a single-node installation. Set the
names, registry, and versions to match the deployment. Run the
[controller preflight, backup, and upgrade](README.md#controller-upgrade-with-backup-and-rollback)
first and confirm `/v1/models` returns the expected code. A key-auth-protected
route normally returns 401 without credentials.

```bash
controller=agentteams-controller
manager=agentteams-manager
dashboard=agentteams-dashboard
registry=higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams
version=v1.3.0
qwenpaw_image="$registry/agentteams-harness-qwenpaw:$version"
hermes_image="$registry/agentteams-harness-hermes:$version"
umask 077
backup=$(mktemp -d "${HOME}/agentteams-rollout.XXXXXX")
agt() { docker exec "$controller" agt "$@"; }
agt get workers -o json > "$backup/workers.json"
agt get managers default -o json > "$backup/manager.json"
docker inspect --format '{{.Config.Image}}' "$manager" > "$backup/manager-image"
docker ps -a --filter label=agentteams.io/worker \
  --format '{{.Label "agentteams.io/worker"}}\t{{.Names}}\t{{.Image}}' > "$backup/worker-containers.tsv"
jq -r '.workers[] | [.name, .runtime, .phase, (.image // "")] | @tsv' "$backup/workers.json"
docker pull "$qwenpaw_image"
docker pull "$hermes_image"
```

### Workers

Start with an idle, running Worker from each runtime. Use the Worker resource
name with `agt` and the matching container name from `worker-containers.tsv`
with Docker. Save the previous image for each selected Worker. If the
resource JSON has no image override, use the image recorded by Docker.

```bash
worker=replace-with-qwenpaw-canary
worker_container=replace-with-its-container-name
image="$qwenpaw_image"  # Use "$hermes_image" for the Hermes canary.
previous_worker_image=$(jq -r --arg worker "$worker" \
  '.workers[] | select(.name == $worker) | .image // ""' "$backup/workers.json")
if [ -z "$previous_worker_image" ]; then
  previous_worker_image=$(docker inspect --format '{{.Config.Image}}' "$worker_container")
fi
agt update worker --name "$worker" --image "$image"

deadline=$((SECONDS + 300))
until agt get workers "$worker" -o json |
    jq -e '.phase == "Running" and (.updating != true) and (.retrying != true)' >/dev/null &&
    [ "$(docker inspect --format '{{.Config.Image}} {{.State.Running}}' "$worker_container" 2>/dev/null)" = "$image true" ]; do
  if (( SECONDS >= deadline )); then
    agt get workers "$worker"
    docker logs --tail 100 "$worker_container"
    break
  fi
  sleep 5
done
```

Send a small task to each canary in Matrix and verify its reply before starting
the next wave. Apply the same commands to a few idle Workers at a time, using
the image for each Worker's runtime. Wait for the checks above on every Worker
in the wave before advancing.

On v1.3.0 the Worker reconciler processes one request at a time. A rebuild
deletes the old container and schedules a retry after 30 seconds. A container
can be absent between those steps. The `STATUS` column in `agt get workers`
can show `Updating` while `PHASE` still says `Running`. The reported
v1.2.7 → v1.3.0 rollout took about 15 minutes for 29 QwenPaw Workers. Allow
extra time for image pulls and startup retries. One transient TeamHarness
startup timeout in that rollout recovered on the next reconcile.

On failure, pause the wave and set the affected Worker's image back to its
previous reference. Repeat the checks above with that reference.

```bash
agt update worker --name "$worker" --image "$previous_worker_image"
```

### Manager

For a QwenPaw Manager on the affected v1.3.0 image, check the
`agents/manager/.mc.bin/` prefix in the configured object-storage bucket before
switching images. A stale config there can overwrite the new alias during
startup and cause a restart loop. If present, remove the stale config with
your storage administrator before retrying. Treat any previously synced
`config.json` as a credential exposure and rotate the affected storage keys.
This is unnecessary for a Harness build that excludes the config from both
upload and restore, except for cleaning up previously uploaded credentials.

```bash
agt update manager --name default --image "$qwenpaw_image"
agt get managers default -o json | jq -e '.phase == "Running" and .ready'
docker inspect --format '{{.Config.Image}} {{.State.Running}} {{.RestartCount}}' "$manager"
```

Poll until the Manager reports ready and the expected image is running with
a stable restart count. Verify a reply in the Manager DM before switching
the Dashboard. To roll back, use the recorded Manager image and repeat the
readiness and DM checks.

```bash
agt update manager --name default --image "$(cat "$backup/manager-image")"
```

### Dashboard and unified entry

Dashboard has its own version. For a standalone Dashboard upgrade, save its
current image, mounts, and data, then use the website installer's `dashboard`
subcommand with the instance's installer env file and the desired Dashboard
version. The example uses the preview entry.

```bash
installer_env="$HOME/agentteams-manager.env"
dashboard_version=v1.4.5
docker inspect --format '{{.Config.Image}}' "$dashboard" > "$backup/dashboard-image"
docker inspect --format '{{json .Mounts}}' "$dashboard" > "$backup/dashboard-mounts.json"
# Stop the Dashboard briefly and copy the directories present in this version.
dashboard_paths=()
for dir in /app/db /data/agentteams-dashboard; do
  if docker exec "$dashboard" test -d "$dir"; then dashboard_paths+=("$dir"); fi
done
docker stop "$dashboard"
for dir in "${dashboard_paths[@]}"; do
  docker cp "$dashboard:$dir" "$backup/${dir##*/}"
done
docker start "$dashboard"

AGENTTEAMS_ENV_FILE="$installer_env" AGENTTEAMS_DASHBOARD_VERSION="$dashboard_version" \
  bash <(curl -fsSL https://agentteams.cloud/install-preview.sh) -v "$version" dashboard
```

For unified entry, use the Dashboard image built for base path `/dashboard`
and the persistent data mount at `/data/agentteams-dashboard`. The website
installer copies data from the legacy `/app/db` path. If the old config has
the name `dashboard-config.json`, confirm the migrated directory contains
the expected `config.json`. If it contains only the legacy file, copy that
file to `config.json` and restart the Dashboard. Keep any existing
`config.json`, which takes precedence over backend settings from the environment.

Enable the routes in the Controller. Export its live environment to a private
file, then add or update these four values. Use the Docker network address
for the internal entry and the browser-facing address for the external entry.

```bash
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$controller" > "$backup/controller-before-unified.env"
cp "$backup/controller-before-unified.env" "$backup/controller-unified.env"
# Edit controller-unified.env and set each key once:
# AGENTTEAMS_UNIFIED_ENTRY_ENABLED=true
# AGENTTEAMS_DASHBOARD_URL=http://agentteams-dashboard:3000
# AGENTTEAMS_ENTRY_INTERNAL_URL=http://agentteams-controller:8080
# AGENTTEAMS_ENTRY_EXTERNAL_URL=http://127.0.0.1:18080

higress_args=()
# If preflight reported missing plugin refs:
# higress_args=(--higress-backfill-dir /path/to/backfill/plugins)
./install/agentteams-upgrade.sh controller --controller-name "$controller" \
  --env-file "$backup/controller-unified.env" --allow-env-drift \
  --controller-image "$registry/agentteams-embedded:$version" \
  "${higress_args[@]}" --target "$version" \
  --backup-dir "$backup/unified-controller" --yes

dashboard_image="$registry/agentteams-dashboard:${dashboard_version}-unified"
docker pull "$dashboard_image"
AGENTTEAMS_ENV_FILE="$installer_env" AGENTTEAMS_UNIFIED_ENTRY=1 \
  AGENTTEAMS_DASHBOARD_VERSION="$dashboard_version" AGENTTEAMS_DASHBOARD_IMAGE="$dashboard_image" \
  bash <(curl -fsSL https://agentteams.cloud/install-preview.sh) -v "$version" dashboard

entry=http://127.0.0.1:18080
for path in / /dashboard/ /api/v1/version; do
  curl -sS -o /dev/null -w "%{http_code} $path\n" "$entry$path"
done
```

Verify 302, 200, and 401 respectively on a key-auth-protected v1.3.0 deployment
and sign in at `/dashboard/`. Confirm that the expected Docker image and
data mount are in use. Allow a few minutes for the controller replacement
and Dashboard startup, plus image download time.

If unified entry fails, repeat the controller command with
`controller-before-unified.env` and a fresh backup directory, then run the
installer's `dashboard` subcommand with `AGENTTEAMS_UNIFIED_ENTRY=0` and
`AGENTTEAMS_DASHBOARD_IMAGE` set to the saved image. Restore the Dashboard
backup to the data path expected by that image if the config needs recovery.
