# install/dev — developer-only build helpers

These tools are **not** part of the production installer. They are for PR testing and for producing arm64 images when the Pi must not compile.

## build-main.sh

Builds an image from a git ref in a temporary worktree.

```bash
# Controller / embedded (Pi flavor; run on a Docker host, not the Pi)
install/dev/build-main.sh \
  --ref origin/main \
  --component controller \
  --flavor embedded \
  --platform linux/arm64 \
  --tag agentteams-embedded:pr-1428-<sha> \
  --save

# Standalone controller
install/dev/build-main.sh --ref origin/main --component controller \
  --platform linux/amd64 --tag agentteams-controller:dev

# Manager / worker / QwenPaw worker
install/dev/build-main.sh --ref origin/main --component manager-qwenpaw --tag ...
install/dev/build-main.sh --ref origin/main --component qwenpaw-worker --tag ...
```

Load on the Pi:

```bash
cat agentteams-embedded_pr-1428-<sha>.tar | ssh swrp51@192.168.31.8 'docker load'
```

Then run the upgrade script with `--controller-image <tag>` (and `--higress-backfill-dir` if the gateway plugin set is missing).

## Failure handling

Every component build is propagated: a failing `make` aborts the script with a
non-zero exit before it writes `build-manifest.json`, before `--save`/`--push`,
and before printing `done`. This includes `--component all` (a later component
cannot mask an earlier failure). A pre-existing target tag is not a success
signal; the script removes a stale manifest at start and only moves a new one
into place after all requested builds succeed.

Regression:

```bash
bash install/dev/tests/test-build-main-failure.sh
```

## Cross-platform builds need QEMU binfmt

On an x86 host, `--platform linux/arm64` fails with `exec format error` until arm64 emulation is registered:

```bash
docker run --privileged --rm tonistiigi/binfmt --install arm64
docker run --rm --platform linux/arm64 alpine uname -m   # aarch64
```

The build script checks this before the long build and prints the commands if it is missing.

## Constraints

- **Pi: no build.** The Pi is a deployment/test node; build off-Pi.
- The QwenPaw container used for development has no Docker; run this on a host with Docker.
- `main` includes #1387 (merge `e2d62b0e`); use `--ref origin/main`. The Pi image `pi-jt-s3` already contains the same external-S3 feature; a fresh `origin/main` build is optional for final verification.
- Runtime version upgrades are an image field / online upgrade, not an AgentTeams build.
- Manager/worker/dashboard are separate images; build only when their code changes.

### Dashboard builds for a local Controller

Use the Core Make targets for a Controller deployment. Next.js compiles the
base path into browser URLs. Changing a container variable after the build
cannot move those assets from `/` to `/dashboard/`.

```bash
# Fresh installs use /dashboard/. Match an existing instance by its prefix.
export AGENTTEAMS_RESOURCE_PREFIX=example-
export DASHBOARD_CONTEXT=../agentteams-dashboard
export DASHBOARD_IMAGE=agentteams/agentteams-dashboard:dev-unified
make build-dashboard
# On a running instance with the same settings:
make install-dashboard
make wait-dashboard-ready
```

Set `AGENTTEAMS_ENV_FILE` for a nonstandard manager env file. The build reads
the saved entry mode without executing the file. For a separate root-path
build use `AGENTTEAMS_UNIFIED_ENTRY=0 make build-dashboard DASHBOARD_IMAGE=agentteams/agentteams-dashboard:dev`.
Use separate tags for the two variants. A direct build in the Dashboard
repository defaults to the standalone site.

`make update-dashboard` builds and checks the image before asking the
installer to replace the Dashboard. It does not switch the Controller's entry
mode. Readiness requires HTTP 200 for the page, a JavaScript bundle referenced
by that page, and the Controller health proxy on the same entry.
