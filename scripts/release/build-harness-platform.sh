#!/usr/bin/env bash
set -euo pipefail
runtime=${1:?runtime required}
version=${2:?version required}
platform=${3:?platform required}
controller=${4:?controller image required}
registry=${REGISTRY:-higress-registry.cn-hangzhou.cr.aliyuncs.com}
image="${registry}/agentteams/agentteams-harness-${runtime}:${version}"
common=(--label "org.opencontainers.image.revision=$(git rev-parse HEAD)" --label "org.opencontainers.image.version=${RELEASE_VERSION:?}" --build-arg APT_MIRROR= --build-arg PIP_INDEX_URL=https://pypi.org/simple/)
common+=(--label "io.agentteams.harness.version=$RELEASE_VERSION")
case "$runtime" in
  openclaw) target=worker; output=LOCAL_WORKER ;;
  qwenpaw) target=qwenpaw-worker; output=LOCAL_QWENPAW_WORKER ;;
  hermes) target=hermes-worker; output=LOCAL_HERMES_WORKER ;;
  deepseek) target=deepseek-harness-worker; output=LOCAL_DEEPSEEK_HARNESS_WORKER ;;
  openhuman) target=openhuman-worker; output=LOCAL_OPENHUMAN_WORKER ;;
  qoder)
    docker build --platform "$platform" --build-context at=. "${common[@]}" \
      --build-arg "CONTROLLER_IMAGE=$controller" -t "$image" qoder-harness
    ;;
  antigravity)
    docker build --platform "$platform" --build-context at=. "${common[@]}" -t "$image" antigravity-harness
    ;;
  claudecode)
    docker build --platform "$platform" --build-context agentteams=. "${common[@]}" \
      --build-arg "AGENTTEAMS_CONTROLLER_IMAGE=$controller" -t "$image" claudecode-harness
    ;;
  opencode)
    docker build --platform "$platform" --build-context at=. "${common[@]}" \
      --build-arg "AGENTTEAMS_CONTROLLER_IMAGE=$controller" -t "$image" opencode-harness
    ;;
  codex)
    docker build --platform "$platform" --build-context at=. "${common[@]}" --build-arg "AGENTTEAMS_CONTROLLER_IMAGE=$controller" -t "${image}-source" codex-harness
    docker build --platform "$platform" "${common[@]}" --build-arg "CODEX_IMAGE=${image}-source" --build-arg "CONTROLLER_IMAGE=$controller" -f scripts/release/Dockerfile.codex -t "$image" .
    ;;
  pi)
    # The Pi runtime lives in its own repository (checked out at pi-harness by
    # the release workflow). Its Makefile consumes the same three build
    # contexts as the in-tree harnesses, pointed at this checkout.
    make -C pi-harness build VERSION="$version" IMAGE="$image" \
      AT_SOURCE="$PWD" \
      SHARED_CONTEXT="$PWD/shared/lib" \
      TEAMHARNESS_CONTEXT="$PWD/plugins/teamharness" \
      DOCKER_BUILD_ARGS="${common[*]}"
    ;;
  *) echo "Unknown runtime: $runtime" >&2; exit 1 ;;
esac
if [[ "$runtime" != qoder && "$runtime" != antigravity && "$runtime" != codex && "$runtime" != opencode && "$runtime" != claudecode && "$runtime" != pi ]]; then
  make -o build-agentteams-controller "build-${target}" \
    "$output=$image" "LOCAL_CONTROLLER_BUILD_IMAGE=$controller" "OPENCLAW_BASE_VERSION=v1.2.8" \
    "DOCKER_PLATFORM=$platform" HIGRESS_REGISTRY=higress-registry.us-west-1.cr.aliyuncs.com \
    "DOCKER_BUILD_ARGS=${common[*]}"
fi
# These containers have no credentials, mounts, or connection to the demo network.
bwrap=$(docker run --rm --network none --platform "$platform" --entrypoint sh "$image" -ec '
  command -v agt >/dev/null; agt tracing --help >/dev/null; test -d /opt/agentteams/agent
  if [ -f /usr/bin/bwrap ] && [ ! -L /usr/bin/bwrap ] && [ -x /usr/bin/bwrap ]; then echo 1; else echo 0; fi')
[[ "$bwrap" == 0 || "$bwrap" == 1 ]]
# Stamp the published image without changing its filesystem layers.
docker build --platform "$platform" --label "io.agentteams.harness.bwrap=$bwrap" -t "$image" - <<< "FROM $image"

case "$runtime" in
  openclaw) docker run --rm --platform "$platform" --entrypoint bash -v "$PWD/worker/tests/image-smoke.sh:/tmp/smoke.sh:ro" "$image" /tmp/smoke.sh ;;
  qwenpaw) docker run --rm --platform "$platform" --entrypoint /opt/venv/qwenpaw/bin/python "$image" -c 'import qwenpaw_worker' ;;
  hermes) docker run --rm --platform "$platform" --entrypoint /opt/venv/hermes/bin/python "$image" -c 'import hermes_worker' ;;
  deepseek) make -C deepseek-harness smoke IMAGE="${image%:*}" VERSION="$version" ;;
  openhuman) docker run --rm --platform "$platform" --entrypoint openhuman-core "$image" --help ;;
  qoder)
    docker run --rm --platform "$platform" --network none --entrypoint /opt/at/qodercli "$image" --version
    bash scripts/release/test-qoder-platform.sh "$image" "$platform"
    docker run --rm --platform "$platform" --network none --entrypoint python3 "$image" \
      -c 'import agentteams_qoder.runtime, qoder_agent_sdk, task_coordination'
    docker run --rm --platform "$platform" --network none --entrypoint bash "$image" \
      -ec 'test -r /opt/at/account.py && test -x /opt/venv/bin/python && bash -n /opt/at/run.sh && bash -n /opt/agentteams/entrypoint.sh'
    ;;
  antigravity)
    bash antigravity-harness/test_startup.sh "$image" "$platform"
    docker run --rm --network none --platform "$platform" --tmpfs /var/lib/antigravity \
      -v "$PWD/antigravity-harness/test_offline.py:/tmp/test_offline.py:ro" \
      --entrypoint sh "$image" -ec '
        test -x /usr/bin/bwrap
        test -s /opt/at/project_runner.py
        git --version
        /opt/venv/bin/python - -v < /tmp/test_offline.py'
    ;;
  claudecode)
    docker run --rm --platform "$platform" --network none --entrypoint python3 \
      --workdir /opt/agentteams/claude-code "$image" -c 'import bridge, claude_agent_sdk'
    ;;
  opencode)
    docker run --rm --platform "$platform" --entrypoint python3 "$image" -c 'import agentteams_opencode.bridge'
    docker run --rm --platform "$platform" --network none --env AGENTTEAMS_OTEL_ENABLED=false --env XDG_DATA_HOME=/tmp/at-search-fresh --entrypoint bun \
      -v "$PWD/opencode-harness/tests/image-search-smoke.ts:/opt/agentteams/opencode/tests/image-search-smoke.ts:ro" \
      "$image" /opt/agentteams/opencode/tests/image-search-smoke.ts
    docker run --rm --platform "$platform" --entrypoint bun "$image" -e 'import { OpenCode } from "@opencode/sdk"; const host=await OpenCode.create({database:{path:":memory:"},models:{fetch:false},config:{project:false,content:"{}"}}); await host.close();'
    ;;
  codex)
    docker run --rm --platform "$platform" --entrypoint codex "$image" --version
    docker run --rm --platform "$platform" --network none --user 10302:10302 --entrypoint /usr/local/bin/codex-code-mode-host "$image" --help >/dev/null
    docker run --rm --platform "$platform" --entrypoint /opt/venv/bin/python "$image" -c 'import agentteams_codex.bridge'
    ;;
  pi) make -C pi-harness smoke-image IMAGE="${image%:*}" VERSION="$version" ;;
esac
if [[ "${HARNESS_VERIFY_ONLY:-false}" != true ]]; then
  docker push "$image"
fi
