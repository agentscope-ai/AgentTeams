# ============================================================
# AgentTeams Makefile
# ============================================================
# Unified build, test, and release interface.
# Used locally and in CI/CD (GitHub Actions).
#
# Usage:
#   make build                    # Build Core-context images (Codex/Claude use publish-harnesses)
#   make build-manager            # Build Manager image only
#   make build-worker             # Build Worker image only
#   make test                     # Build + run all integration tests
#   make test SKIP_BUILD=1        # Run tests without rebuilding
#   make test TEST_FILTER="01 02" # Run specific tests
#   make push                     # Build + push multi-arch images (amd64 + arm64)
#   make push-native              # Push native-arch images only (dev use, NOT recommended for registry)
#   make clean                    # Remove local images and test containers
#   make status                   # Show status of Manager and all Worker containers
#   make logs                     # Show recent logs for Manager and all Workers (LINES=N)
# ============================================================

# ---------- Configuration ----------

VERSION        ?= latest
DEEPSEEK_HARNESS_WORKER_VERSION ?= $(VERSION)
REGISTRY       ?= higress-registry.cn-hangzhou.cr.aliyuncs.com
REPO           ?= agentteams

MANAGER_IMAGE        ?= $(WORKER_IMAGE)
MANAGER_QWENPAW_IMAGE  ?= $(QWENPAW_WORKER_IMAGE)
WORKER_IMAGE         ?= $(REGISTRY)/$(REPO)/agentteams-harness-openclaw
HERMES_WORKER_IMAGE  ?= $(REGISTRY)/$(REPO)/agentteams-harness-hermes
QWENPAW_WORKER_IMAGE ?= $(REGISTRY)/$(REPO)/agentteams-harness-qwenpaw
OPENHUMAN_WORKER_IMAGE ?= $(REGISTRY)/$(REPO)/agentteams-harness-openhuman
DEEPSEEK_HARNESS_WORKER_IMAGE ?= $(REGISTRY)/$(REPO)/agentteams-harness-deepseek
OPENCLAW_BASE_IMAGE  ?= $(REGISTRY)/$(REPO)/openclaw-base
CONTROLLER_IMAGE     ?= $(REGISTRY)/$(REPO)/agentteams-controller
SERVICE_IMAGE        ?= $(REGISTRY)/$(REPO)/agentteams-service
EMBEDDED_IMAGE       ?= $(REGISTRY)/$(REPO)/agentteams-embedded

MANAGER_TAG        ?= $(MANAGER_IMAGE):$(VERSION)
MANAGER_QWENPAW_TAG  ?= $(MANAGER_QWENPAW_IMAGE):$(VERSION)
WORKER_TAG         ?= $(WORKER_IMAGE):$(VERSION)
HERMES_WORKER_TAG  ?= $(HERMES_WORKER_IMAGE):$(VERSION)
QWENPAW_WORKER_TAG ?= $(QWENPAW_WORKER_IMAGE):$(VERSION)
OPENHUMAN_WORKER_TAG ?= $(OPENHUMAN_WORKER_IMAGE):$(VERSION)
DEEPSEEK_HARNESS_WORKER_TAG ?= $(DEEPSEEK_HARNESS_WORKER_IMAGE):$(DEEPSEEK_HARNESS_WORKER_VERSION)
OPENCLAW_BASE_TAG  ?= $(OPENCLAW_BASE_IMAGE):$(VERSION)
CONTROLLER_TAG     ?= $(CONTROLLER_IMAGE):$(VERSION)
SERVICE_TAG        ?= $(SERVICE_IMAGE):$(VERSION)
EMBEDDED_TAG       ?= $(EMBEDDED_IMAGE):$(VERSION)

# Local image names (no registry prefix, used by tests and install script)
LOCAL_MANAGER        = agentteams/manager:$(VERSION)
LOCAL_MANAGER_QWENPAW  = agentteams/manager-qwenpaw:$(VERSION)
LOCAL_WORKER         = agentteams/agentteams-harness-openclaw:$(VERSION)
LOCAL_HERMES_WORKER  = agentteams/agentteams-harness-hermes:$(VERSION)
LOCAL_QWENPAW_WORKER = agentteams/agentteams-harness-qwenpaw:$(VERSION)
LOCAL_OPENHUMAN_WORKER = agentteams/agentteams-harness-openhuman:$(VERSION)
LOCAL_DEEPSEEK_HARNESS_WORKER = agentteams/agentteams-harness-deepseek:$(VERSION)
LOCAL_OPENCLAW_BASE  = agentteams/openclaw-base:$(VERSION)
LOCAL_CONTROLLER     = agentteams/agentteams-controller:$(VERSION)
LOCAL_SERVICE        = agentteams/agentteams-service:$(VERSION)
LOCAL_CONTROLLER_BUILD_IMAGE ?= $(LOCAL_CONTROLLER)
LOCAL_EMBEDDED       = agentteams/agentteams-embedded:$(VERSION)

# Higress base image registry (regional mirrors auto-synced from cn-hangzhou primary)
#   China (default): higress-registry.cn-hangzhou.cr.aliyuncs.com
#   North America:   higress-registry.us-west-1.cr.aliyuncs.com
#   Southeast Asia:  higress-registry.ap-southeast-7.cr.aliyuncs.com
HIGRESS_REGISTRY  ?= higress-registry.cn-hangzhou.cr.aliyuncs.com

# Build flags
DOCKER_BUILD_ARGS ?=
DOCKER_PLATFORM   ?=
# Makefile helper: comma literal for $(subst)
comma := ,

ifdef DOCKER_PLATFORM
  PLATFORM_FLAG = --platform $(DOCKER_PLATFORM)
else
  PLATFORM_FLAG =
endif

REGISTRY_ARG = --build-arg HIGRESS_REGISTRY=$(HIGRESS_REGISTRY)
BUILTIN_VERSION_ARG = --build-arg BUILTIN_VERSION=$(VERSION)
CONTROLLER_VERSION ?= $(if $(filter latest,$(VERSION)),dev,$(VERSION))
CONTROLLER_VERSION_ARG = --build-arg CONTROLLER_VERSION=$(CONTROLLER_VERSION) --label org.opencontainers.image.version=$(CONTROLLER_VERSION)

# Named build context for shared libraries (requires BuildKit / Docker 23+)
SHARED_LIB_CTX = --build-context agentteams=. --build-context shared=./shared/lib

# Multi-arch build configuration
# Platforms for multi-arch builds (comma-separated, no spaces)
MULTIARCH_PLATFORMS ?= linux/amd64,linux/arm64
# Buildx builder name (auto-created if not exists)
BUILDX_BUILDER     ?= agentteams-multiarch

# Pre-release version detection
# Pre-release versions (containing -rc, -beta, -alpha, etc.) should NOT push :latest tag
# This allows testing specific versions without affecting the latest stable image
IS_PRERELEASE := $(shell echo "$(VERSION)" | grep -qiE -- '-(rc|beta|alpha|pre|preview|dev|snapshot)(\.?[0-9]+)?$$' && echo 1 || echo 0)
# Whether to push :latest tag (push for stable releases, skip for latest and pre-releases)
PUSH_LATEST := $(if $(filter latest,$(VERSION)),,$(if $(filter 1,$(IS_PRERELEASE)),,yes))

# Test flags
SKIP_BUILD     ?=
TEST_FILTER    ?=

# Logs flags
LINES          ?= 50

# ---------- Phony targets ----------

.PHONY: all build build-openclaw-base build-agentteams-controller build-agentteams-service build-agentteams-service-pc build-embedded build-manager build-manager-qwenpaw build-worker build-hermes-worker build-openhuman-worker \
        build-qwenpaw-worker build-deepseek-harness-worker \
        tag push push-openclaw-base push-agentteams-controller push-agentteams-service push-embedded push-manager push-manager-qwenpaw push-worker push-hermes-worker push-openhuman-worker \
        push-qwenpaw-worker push-deepseek-harness-worker push-openclaw-base-platform push-openclaw-base-manifest \
        push-native push-native-manager push-native-manager-qwenpaw push-native-worker push-native-hermes-worker push-native-openhuman-worker \
        push-native-qwenpaw-worker push-native-deepseek-harness-worker \
        buildx-setup \
        test test-quick test-installed test-embedded \
        install install-embedded uninstall uninstall-embedded replay replay-log \
        verify wait-ready wait-ready-embedded \
        generate sync-crds check-crd-sync \
        status logs \
        mirror-images clean help

# ---------- Default ----------

all: build

# ---------- Build ----------

build: build-manager-qwenpaw build-hermes-worker build-openhuman-worker build-qwenpaw-worker build-deepseek-harness-worker build-agentteams-controller ## Build Core-context Harness images and local role aliases; Codex/Claude use publish-harnesses

build-openclaw-base: ## Build OpenClaw base image
	@echo "==> Building OpenClaw base image: $(LOCAL_OPENCLAW_BASE) (registry: $(HIGRESS_REGISTRY))"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
		-t $(LOCAL_OPENCLAW_BASE) \
		./openclaw-base/

# build targets use the locally-built openclaw-base; push targets use the registry image
# OPENCLAW_BASE_VERSION controls which base image tag manager/worker builds depend on.
# Single source of truth: hack/versions.env (OPENCLAW_BASE_TAG, derived from the
# OpenClaw pin). Override on the command line to use a different base.
OPENCLAW_BASE_VERSION ?= $(shell sed -n 's/^OPENCLAW_BASE_TAG=//p' hack/versions.env)
OPENCLAW_BASE_BUILD_ARG = --build-arg OPENCLAW_BASE_IMAGE=$(OPENCLAW_BASE_IMAGE):$(OPENCLAW_BASE_VERSION)
OPENCLAW_BASE_PUSH_ARG  = --build-arg OPENCLAW_BASE_IMAGE=$(OPENCLAW_BASE_IMAGE):$(OPENCLAW_BASE_VERSION)

.PHONY: stage-agent-assets
qwenpaw/adapters/teamharness/plugin.py:
	git submodule update --init -- qwenpaw

stage-agent-assets: ## Assemble shared role prompts and skills for Controller images
	@rm -rf ./agentteams-controller/agent ./agentteams-controller/plugins && cp -r ./manager/agent ./agentteams-controller/agent && cp -RP ./plugins ./agentteams-controller/plugins
	@rm -rf ./agentteams-controller/plugins/agentteams-teamharness ./agentteams-controller/plugins/tests
	# QwenPaw adapter code ships from the pinned Harness checkout (#1693); the
	# bundle-side adapters/qwenpaw dir (team_context.py remnant) is build-source
	# only and must not land in Controller images.
	@rm -rf ./agentteams-controller/plugins/teamharness/adapters/qwenpaw
	@mkdir -p ./agentteams-controller/agent/manager-agent
	@cp ./plugins/teamharness/prompts/manager/*.md ./agentteams-controller/agent/manager-agent/
	@cp -r ./plugins/teamharness/skills/manager ./agentteams-controller/agent/manager-agent/skills
	@cp -r ./plugins/teamharness/skills/agent/task-diagnosis ./agentteams-controller/agent/manager-agent/skills/
	@mkdir -p ./agentteams-controller/agent/team-leader-agent/skills
	@cp ./plugins/teamharness/prompts/agent/leader.md ./agentteams-controller/agent/team-leader-agent/AGENTS.md
	@cp ./plugins/teamharness/prompts/agent/leader-heartbeat.md ./agentteams-controller/agent/team-leader-agent/HEARTBEAT.md
	@for skill in communication file-sharing roomflow team-coordination project-management task-delegation task-management organization; do cp -r ./plugins/teamharness/skills/team/$$skill ./agentteams-controller/agent/team-leader-agent/skills/; done
	@for skill in task-diagnosis mcporter find-skills; do cp -r ./plugins/teamharness/skills/agent/$$skill ./agentteams-controller/agent/team-leader-agent/skills/; done
	# The AGENTS.md prompt and the skills/{communication,file-sharing,
	# task-execution,mcporter,find-skills} copies under the three worker
	# templates below are build-time mirrors of plugins/teamharness
	# (prompts/agent/worker.md + skills/{team,agent}/*): the teamharness dirs
	# are the source of truth and this loop re-asserts them at staging time.
	# openhuman-worker-agent keeps runtime-specific variants (its own skill
	# home layout) and is deliberately NOT in this loop.
	@for template in worker-agent hermes-worker-agent copaw-worker-agent; do \
		cp ./plugins/teamharness/prompts/agent/worker.md ./agentteams-controller/agent/$$template/AGENTS.md; \
		for skill in communication file-sharing task-execution; do cp -r ./plugins/teamharness/skills/team/$$skill ./agentteams-controller/agent/$$template/skills/; done; \
		for skill in mcporter find-skills; do cp -r ./plugins/teamharness/skills/agent/$$skill ./agentteams-controller/agent/$$template/skills/; done; \
	done
	# DSH/Pi workers are FileSync runtimes: the controller seeds SOUL.md,
	# AGENTS.md and HEARTBEAT.md from these templates and the entrypoint pulls
	# them when missing (T-54 C3). They get the worker prompt plus a worker
	# heartbeat; the generic worker-agent above stays HEARTBEAT-free so the
	# OpenClaw/subscription runtimes keep their existing governance set.
	@for template in deepseek-harness-worker-agent pi-worker-agent; do \
		cp ./plugins/teamharness/prompts/agent/worker.md ./agentteams-controller/agent/$$template/AGENTS.md; \
		cp ./plugins/teamharness/prompts/agent/worker-heartbeat.md ./agentteams-controller/agent/$$template/HEARTBEAT.md; \
		for skill in communication file-sharing task-execution; do cp -r ./plugins/teamharness/skills/team/$$skill ./agentteams-controller/agent/$$template/skills/; done; \
		for skill in mcporter find-skills; do cp -r ./plugins/teamharness/skills/agent/$$skill ./agentteams-controller/agent/$$template/skills/; done; \
	done

build-agentteams-controller: stage-agent-assets ## Build agentteams-controller image (prerequisite for Manager)
	@echo "==> Building agentteams-controller image: $(LOCAL_CONTROLLER)"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(CONTROLLER_VERSION_ARG) $(DOCKER_BUILD_ARGS) \
		-t $(LOCAL_CONTROLLER) \
		./agentteams-controller/
	@rm -rf ./agentteams-controller/agent ./agentteams-controller/plugins

OPENCODE_HARNESS_DIR ?= opencode-harness
LOCAL_OPENCODE_WORKER ?= agentteams/agentteams-harness-opencode:latest
.PHONY: build-opencode-worker
build-opencode-worker: build-agentteams-controller ## Build experimental OpenCode Worker/Leader image from its independent checkout
	docker build $(PLATFORM_FLAG) --build-context at=. $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-t $(LOCAL_OPENCODE_WORKER) $(OPENCODE_HARNESS_DIR)
build-agentteams-service: ## Build agentteams-service image
	@echo "==> Building agentteams-service image: $(LOCAL_SERVICE)"
	docker build $(PLATFORM_FLAG) $(DOCKER_BUILD_ARGS) \
		-t $(LOCAL_SERVICE) \
		./agentteams-service/

build-agentteams-service-pc: ## Build agentteams-service image with the PowerContext runtime (opt-in variant)
	@echo "==> Building agentteams-service (powercontext) image: $(LOCAL_SERVICE)"
	docker build $(PLATFORM_FLAG) $(DOCKER_BUILD_ARGS) \
		-f ./agentteams-service/Dockerfile.powercontext \
		-t $(LOCAL_SERVICE) \
		./agentteams-service/

build-manager: build-worker ## Alias the shared OpenClaw Harness as the legacy Manager image
	docker tag $(LOCAL_WORKER) $(LOCAL_MANAGER)

build-manager-qwenpaw: build-qwenpaw-worker ## Alias the shared QwenPaw Harness as the legacy Manager image
	docker tag $(LOCAL_QWENPAW_WORKER) $(LOCAL_MANAGER_QWENPAW)

build-embedded: build-agentteams-controller ## Build embedded all-in-one controller image (infra + controller, no agent)
	@echo "==> Building embedded image: $(LOCAL_EMBEDDED) (registry: $(HIGRESS_REGISTRY))"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-f agentteams-controller/Dockerfile.embedded \
		-t $(LOCAL_EMBEDDED) \
		.

worker/Dockerfile:
	git submodule update --init -- worker

build-worker push-worker: | worker/Dockerfile

build-worker: build-agentteams-controller ## Build shared OpenClaw Harness image
	@echo "==> Building Worker image: $(LOCAL_WORKER) (registry: $(HIGRESS_REGISTRY))"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(OPENCLAW_BASE_BUILD_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-t $(LOCAL_WORKER) \
		./worker/

hermes/Dockerfile:
	git submodule update --init -- hermes

build-hermes-worker push-hermes-worker: | hermes/Dockerfile qwenpaw/adapters/teamharness/plugin.py

build-hermes-worker: build-agentteams-controller ## Build Hermes Worker image
	@echo "==> Building Hermes Worker image: $(LOCAL_HERMES_WORKER) (registry: $(HIGRESS_REGISTRY))"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness_trace=./qwenpaw/adapters/teamharness --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-t $(LOCAL_HERMES_WORKER) \
		./hermes/

openhuman/Dockerfile:
	git submodule update --init -- openhuman

build-openhuman-worker push-openhuman-worker: | openhuman/Dockerfile

build-openhuman-worker: build-agentteams-controller ## Build OpenHuman Worker image (Rust + native Matrix)
	@echo "==> Building OpenHuman Worker image: $(LOCAL_OPENHUMAN_WORKER)"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-t $(LOCAL_OPENHUMAN_WORKER) \
		./openhuman/

build-qwenpaw-worker push-qwenpaw-worker: | qwenpaw/adapters/teamharness/plugin.py

build-qwenpaw-worker: build-agentteams-controller ## Build the shared QwenPaw Harness image
	@echo "==> Building QwenPaw Worker image: $(LOCAL_QWENPAW_WORKER) (registry: $(HIGRESS_REGISTRY))"
	OUT_DIR=dist/adapters/qwenpaw ruby qwenpaw/adapters/teamharness/scripts/build-qwenpaw-plugin.rb plugins/teamharness/plugin.yaml >/dev/null
	OUT_DIR=dist/adapters/qwenpaw ruby plugins/workerflow/adapters/qwenpaw/scripts/build-qwenpaw-plugin.rb plugins/workerflow/plugin.yaml >/dev/null
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-t $(LOCAL_QWENPAW_WORKER) \
		./qwenpaw/

build-deepseek-harness-worker: build-agentteams-controller ## Build DeepSeek Harness image
	@echo "==> Building DeepSeek Harness Worker image: $(LOCAL_DEEPSEEK_HARNESS_WORKER) (registry: $(HIGRESS_REGISTRY))"
	docker build $(PLATFORM_FLAG) $(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER_BUILD_IMAGE) \
		-f deepseek-harness/Dockerfile \
		-t $(LOCAL_DEEPSEEK_HARNESS_WORKER) \
		deepseek-harness

# ---------- Tag ----------

tag: build ## Tag images for registry push
	docker tag $(LOCAL_MANAGER) $(MANAGER_TAG)
	docker tag $(LOCAL_WORKER) $(WORKER_TAG)
	docker tag $(LOCAL_HERMES_WORKER) $(HERMES_WORKER_TAG)
	docker tag $(LOCAL_OPENHUMAN_WORKER) $(OPENHUMAN_WORKER_TAG)
	docker tag $(LOCAL_QWENPAW_WORKER) $(QWENPAW_WORKER_TAG)
ifeq ($(PUSH_LATEST),yes)
	docker tag $(LOCAL_MANAGER) $(MANAGER_IMAGE):latest
	docker tag $(LOCAL_WORKER) $(WORKER_IMAGE):latest
	docker tag $(LOCAL_HERMES_WORKER) $(HERMES_WORKER_IMAGE):latest
	docker tag $(LOCAL_OPENHUMAN_WORKER) $(OPENHUMAN_WORKER_IMAGE):latest
	docker tag $(LOCAL_QWENPAW_WORKER) $(QWENPAW_WORKER_IMAGE):latest
	docker tag $(LOCAL_CONTROLLER) $(CONTROLLER_IMAGE):latest
	@echo "==> Images tagged as $(VERSION) and latest"
else
	@echo "==> Images tagged as $(VERSION) (latest not pushed for pre-release)"
endif

# ---------- Push (multi-arch, default) ----------
# Default push always builds multi-arch manifests to avoid overwriting
# existing multi-arch images with a single-arch image.
# Automatically detects Docker vs Podman and uses the appropriate strategy:
#   Docker  -> docker buildx build --platform ... --push
#   Podman  -> podman build --platform X --manifest M (per-platform) + manifest push

# Runtime detection (works even when podman is aliased as docker)
IS_PODMAN := $(shell docker version 2>&1 | grep -qi podman && echo 1 || echo 0)

buildx-setup: ## Ensure multi-arch build prerequisites are met
ifeq ($(IS_PODMAN),1)
	@echo "==> Podman detected — no buildx setup needed (using manifest workflow)"
else
	@if ! docker buildx inspect $(BUILDX_BUILDER) >/dev/null 2>&1; then \
		echo "==> Creating buildx builder: $(BUILDX_BUILDER)"; \
		docker buildx create --name $(BUILDX_BUILDER) --driver docker-container --bootstrap; \
	else \
		echo "==> Buildx builder $(BUILDX_BUILDER) already exists"; \
	fi
endif

push: push-hermes-worker push-openhuman-worker push-qwenpaw-worker push-deepseek-harness-worker push-agentteams-controller push-embedded ## Build + push shared Harness images; experimental runtimes publish independently

push-openclaw-base: buildx-setup ## Build + push multi-arch OpenClaw base image
	@echo "==> Building + pushing multi-arch OpenClaw base: $(OPENCLAW_BASE_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	@# Podman: build each platform into a manifest list, then push
	-podman manifest rm $(OPENCLAW_BASE_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building OpenClaw base for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
			--manifest $(OPENCLAW_BASE_TAG) \
			./openclaw-base/ && ) true
	podman manifest push --all $(OPENCLAW_BASE_TAG) docker://$(OPENCLAW_BASE_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(OPENCLAW_BASE_TAG) docker://$(OPENCLAW_BASE_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
		-t $(OPENCLAW_BASE_TAG) \
		$(if $(PUSH_LATEST),-t $(OPENCLAW_BASE_IMAGE):latest) \
		--push \
		./openclaw-base/
endif

push-openclaw-base-platform: ## Push one native OpenClaw base platform to a staging tag
	$(MAKE) push-openclaw-base MULTIARCH_PLATFORMS=linux/$(ARCH) OPENCLAW_BASE_TAG=$(OPENCLAW_BASE_TAG)-$(ARCH) PUSH_LATEST=

push-openclaw-base-manifest: ## Publish the completed OpenClaw base architectures together
	docker buildx imagetools create -t $(OPENCLAW_BASE_TAG) \
		$(if $(PUSH_LATEST),-t $(OPENCLAW_BASE_IMAGE):latest) \
		$(OPENCLAW_BASE_TAG)-amd64 $(OPENCLAW_BASE_TAG)-arm64

# A versioned controller image must never carry the `dev` build version; only
# the floating :latest snapshot build may use it.
require-controller-version:
	@if [ "$(CONTROLLER_VERSION)" = "dev" ] && [ "$(VERSION)" != "latest" ]; then \
		echo "ERROR: CONTROLLER_VERSION=dev is only allowed for VERSION=latest (got VERSION=$(VERSION))" >&2; \
		exit 1; \
	fi

push-agentteams-controller: require-controller-version buildx-setup stage-agent-assets ## Build + push multi-arch agentteams-controller image
	@echo "==> Building + pushing multi-arch agentteams-controller: $(CONTROLLER_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(CONTROLLER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building agentteams-controller for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(CONTROLLER_VERSION_ARG) $(DOCKER_BUILD_ARGS) \
			--manifest $(CONTROLLER_TAG) \
			./agentteams-controller/ && ) true
	podman manifest push --all $(CONTROLLER_TAG) docker://$(CONTROLLER_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(CONTROLLER_TAG) docker://$(CONTROLLER_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(CONTROLLER_VERSION_ARG) $(DOCKER_BUILD_ARGS) \
		-t $(CONTROLLER_TAG) \
		$(if $(PUSH_LATEST),-t $(CONTROLLER_IMAGE):latest) \
		--push \
		./agentteams-controller/
endif
	@rm -rf ./agentteams-controller/agent ./agentteams-controller/plugins


push-agentteams-service: buildx-setup ## Build + push multi-arch agentteams-service image
	@echo "==> Building + pushing multi-arch agentteams-service: $(SERVICE_TAG) [$(MULTIARCH_PLATFORMS)]"
	docker buildx build \
		--platform $(MULTIARCH_PLATFORMS) \
		--push \
		-t $(SERVICE_TAG) \
		./agentteams-service/

push-embedded: require-controller-version push-agentteams-controller buildx-setup ## Build + push multi-arch embedded all-in-one image
	@echo "==> Building + pushing multi-arch agentteams-embedded: $(EMBEDDED_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(EMBEDDED_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building agentteams-embedded for $(plat)..." && \
		podman build --platform $(plat) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			$(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
			--manifest $(EMBEDDED_TAG) \
			-f agentteams-controller/Dockerfile.embedded . && ) true
	podman manifest push --all $(EMBEDDED_TAG) docker://$(EMBEDDED_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(EMBEDDED_TAG) docker://$(EMBEDDED_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		$(REGISTRY_ARG) $(DOCKER_BUILD_ARGS) \
		-t $(EMBEDDED_TAG) \
		$(if $(PUSH_LATEST),-t $(EMBEDDED_IMAGE):latest) \
		--push \
		-f agentteams-controller/Dockerfile.embedded .
endif

push-manager: push-worker ## Compatibility command: publish the shared OpenClaw Harness

push-manager-qwenpaw: push-qwenpaw-worker ## Compatibility command: publish the shared QwenPaw Harness

push-worker: push-agentteams-controller ## Build + push multi-arch OpenClaw Harness image
	@echo "==> Building + pushing multi-arch Worker: $(WORKER_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	@# Podman: build each platform into a manifest list, then push
	-podman manifest rm $(WORKER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building Worker for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(OPENCLAW_BASE_PUSH_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			--manifest $(WORKER_TAG) \
			./worker/ && ) true
	podman manifest push --all $(WORKER_TAG) docker://$(WORKER_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(WORKER_TAG) docker://$(WORKER_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(OPENCLAW_BASE_PUSH_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		-t $(WORKER_TAG) \
		$(if $(PUSH_LATEST),-t $(WORKER_IMAGE):latest) \
		--push \
		./worker/
endif

push-hermes-worker: push-agentteams-controller buildx-setup ## Build + push multi-arch Hermes Worker image
	@echo "==> Building + pushing multi-arch Hermes Worker: $(HERMES_WORKER_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(HERMES_WORKER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building Hermes Worker for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness_trace=./qwenpaw/adapters/teamharness --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			--manifest $(HERMES_WORKER_TAG) \
			./hermes/ && ) true
	podman manifest push --all $(HERMES_WORKER_TAG) docker://$(HERMES_WORKER_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(HERMES_WORKER_TAG) docker://$(HERMES_WORKER_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness_trace=./qwenpaw/adapters/teamharness --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		-t $(HERMES_WORKER_TAG) \
		$(if $(PUSH_LATEST),-t $(HERMES_WORKER_IMAGE):latest) \
		--push \
		./hermes/
endif

push-openhuman-worker: push-agentteams-controller buildx-setup ## Build + push multi-arch OpenHuman Harness image
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(OPENHUMAN_WORKER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		podman build --platform $(plat) $(REGISTRY_ARG) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			--manifest $(OPENHUMAN_WORKER_TAG) ./openhuman/ && ) true
	podman manifest push --all $(OPENHUMAN_WORKER_TAG) docker://$(OPENHUMAN_WORKER_TAG)
	$(if $(PUSH_LATEST),podman manifest push --all $(OPENHUMAN_WORKER_TAG) docker://$(OPENHUMAN_WORKER_IMAGE):latest)
else
	docker buildx build --builder $(BUILDX_BUILDER) --platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		-t $(OPENHUMAN_WORKER_TAG) $(if $(PUSH_LATEST),-t $(OPENHUMAN_WORKER_IMAGE):latest) \
		--push ./openhuman/
endif

push-qwenpaw-worker: push-agentteams-controller ## Build + push multi-arch QwenPaw Harness image
	@echo "==> Building + pushing multi-arch QwenPaw Worker: $(QWENPAW_WORKER_TAG) [$(MULTIARCH_PLATFORMS)]"
	OUT_DIR=dist/adapters/qwenpaw ruby qwenpaw/adapters/teamharness/scripts/build-qwenpaw-plugin.rb plugins/teamharness/plugin.yaml >/dev/null
	OUT_DIR=dist/adapters/qwenpaw ruby plugins/workerflow/adapters/qwenpaw/scripts/build-qwenpaw-plugin.rb plugins/workerflow/plugin.yaml >/dev/null
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(QWENPAW_WORKER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building QwenPaw Worker for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			--manifest $(QWENPAW_WORKER_TAG) \
			./qwenpaw/ && ) true
	podman manifest push --all $(QWENPAW_WORKER_TAG) docker://$(QWENPAW_WORKER_TAG)
	$(if $(PUSH_LATEST), \
		podman manifest push --all $(QWENPAW_WORKER_TAG) docker://$(QWENPAW_WORKER_IMAGE):latest && \
		echo "  -> Also pushed :latest tag")
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context agentteams=. $(DOCKER_BUILD_ARGS) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		-t $(QWENPAW_WORKER_TAG) \
		$(if $(PUSH_LATEST),-t $(QWENPAW_WORKER_IMAGE):latest) \
		--push \
		./qwenpaw/
endif

push-deepseek-harness-worker: push-agentteams-controller ## Build + push multi-arch DeepSeek Harness image
	@echo "==> Building + pushing multi-arch DeepSeek Harness Worker: $(DEEPSEEK_HARNESS_WORKER_TAG) [$(MULTIARCH_PLATFORMS)]"
ifeq ($(IS_PODMAN),1)
	-podman manifest rm $(DEEPSEEK_HARNESS_WORKER_TAG) 2>/dev/null
	$(foreach plat,$(subst $(comma), ,$(MULTIARCH_PLATFORMS)), \
		echo "  -> Building DeepSeek Harness Worker for $(plat)..." && \
		podman build --platform $(plat) \
			$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
			--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
			--manifest $(DEEPSEEK_HARNESS_WORKER_TAG) \
			-f deepseek-harness/Dockerfile deepseek-harness && ) true
	podman manifest push --all $(DEEPSEEK_HARNESS_WORKER_TAG) docker://$(DEEPSEEK_HARNESS_WORKER_TAG)
else
	docker buildx build \
		--builder $(BUILDX_BUILDER) \
		--platform $(MULTIARCH_PLATFORMS) \
		$(REGISTRY_ARG) $(SHARED_LIB_CTX) --build-context teamharness=./plugins/teamharness $(DOCKER_BUILD_ARGS) \
		-t $(DEEPSEEK_HARNESS_WORKER_TAG) \
		--build-arg AGENTTEAMS_CONTROLLER_IMAGE=$(CONTROLLER_TAG) \
		--push \
		-f deepseek-harness/Dockerfile deepseek-harness
endif

# ---------- Push native-arch only (dev use) ----------
# WARNING: Pushing single-arch images will overwrite multi-arch manifests.
# Only use for local development / testing, never for release.

push-native: tag ## Push native-arch images (dev only, overwrites multi-arch!)
	@echo "WARNING: Pushing native-arch only — this overwrites multi-arch manifests!"
	@echo "==> Pushing Manager: $(MANAGER_TAG)"
	docker push $(MANAGER_TAG)
	@echo "==> Pushing Worker: $(WORKER_TAG)"
	docker push $(WORKER_TAG)
	@echo "==> Pushing Hermes Worker: $(HERMES_WORKER_TAG)"
	docker push $(HERMES_WORKER_TAG)
	@echo "==> Pushing QwenPaw Worker: $(QWENPAW_WORKER_TAG)"
	docker push $(QWENPAW_WORKER_TAG)
ifeq ($(PUSH_LATEST),yes)
	docker push $(MANAGER_IMAGE):latest
	docker push $(WORKER_IMAGE):latest
	docker push $(HERMES_WORKER_IMAGE):latest
	docker push $(QWENPAW_WORKER_IMAGE):latest
endif

push-native-manager: build-manager ## Push native-arch Manager only (dev)
	docker tag $(LOCAL_MANAGER) $(MANAGER_TAG)
	docker push $(MANAGER_TAG)

push-native-manager-qwenpaw: build-manager-qwenpaw ## Push native-arch Manager QwenPaw only (dev)
	docker tag $(LOCAL_MANAGER_QWENPAW) $(MANAGER_QWENPAW_TAG)
	docker push $(MANAGER_QWENPAW_TAG)

push-native-worker: build-worker ## Push native-arch Worker only (dev)
	docker tag $(LOCAL_WORKER) $(WORKER_TAG)
	docker push $(WORKER_TAG)

push-native-hermes-worker: build-hermes-worker ## Push native-arch Hermes Worker only (dev)
	docker tag $(LOCAL_HERMES_WORKER) $(HERMES_WORKER_TAG)
	docker push $(HERMES_WORKER_TAG)

push-native-openhuman-worker: build-openhuman-worker ## Push native-arch OpenHuman Worker only (dev)
	docker tag $(LOCAL_OPENHUMAN_WORKER) $(OPENHUMAN_WORKER_TAG)
	docker push $(OPENHUMAN_WORKER_TAG)

push-native-qwenpaw-worker: build-qwenpaw-worker ## Push native-arch QwenPaw Worker only (dev)
	docker tag $(LOCAL_QWENPAW_WORKER) $(QWENPAW_WORKER_TAG)
	docker push $(QWENPAW_WORKER_TAG)

push-native-deepseek-harness-worker: build-deepseek-harness-worker ## Push native-arch DeepSeek Harness Worker only (dev)
	docker tag $(LOCAL_DEEPSEEK_HARNESS_WORKER) $(DEEPSEEK_HARNESS_WORKER_TAG)
	docker push $(DEEPSEEK_HARNESS_WORKER_TAG)

# ---------- Test ----------

# Wait for Manager services to be ready (used internally by test target)
# Uses docker exec to check health inside container (works regardless of port mappings)
# Usage: make wait-ready [CONTAINER=name]
.PHONY: verify-bundle
.PHONY: wait-ready
wait-ready:
	@echo "==> Waiting for Manager services to be ready (container: $(or $(CONTAINER),agentteams-controller))..."
	@TIMEOUT=300; ELAPSED=0; \
	while [ "$$ELAPSED" -lt "$$TIMEOUT" ]; do \
		RESULT=$$(docker exec $(or $(CONTAINER),agentteams-controller) bash -c 'curl -s -o /dev/null -w "%{http_code} " "http://127.0.0.1:6167/_matrix/client/versions" 2>/dev/null || echo "000 "; curl -s -o /dev/null -w "%{http_code} " "http://127.0.0.1:9000/minio/health/live" 2>/dev/null || echo "000 "; curl -s -o /dev/null -w "%{http_code}" "http://127.0.0.1:8001/" 2>/dev/null || echo "000"' 2>/dev/null); \
		MATRIX=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f1); \
		MINIO=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f2); \
		CONSOLE=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f3); \
		if [ "$$MATRIX" = "200" ] && [ "$$MINIO" = "200" ] && [ "$$CONSOLE" = "200" ]; then \
			echo "==> Services ready (took $${ELAPSED}s)"; \
			echo "==> Waiting 60s for Manager Agent initialization..."; \
			sleep 60; \
			echo "==> Manager Agent should be ready now"; \
			exit 0; \
		fi; \
		sleep 5; \
		ELAPSED=$$((ELAPSED + 5)); \
		echo "    Still waiting... ($${ELAPSED}s) Matrix=$$MATRIX MinIO=$$MINIO Console=$$CONSOLE"; \
	done; \
	echo "ERROR: Manager did not become ready within $${TIMEOUT}s"; \
	exit 1

test: ## Run integration tests (creates test container)
ifdef SKIP_INSTALL
	@echo "==> Running tests against existing installation"
	@docker exec agentteams-controller touch /root/manager-workspace/yolo-mode 2>/dev/null || true
	./tests/run-all-tests.sh --skip-build --use-existing $(if $(TEST_FILTER),--test-filter "$(TEST_FILTER)")
else
	@echo "==> Installing test Manager and running tests"
	$(MAKE) uninstall 2>/dev/null || true
	AGENTTEAMS_YOLO=1 $(MAKE) install
	$(MAKE) wait-ready
	./tests/run-all-tests.sh --skip-build --use-existing $(if $(TEST_FILTER),--test-filter "$(TEST_FILTER)")
endif

test-quick: ## Run test-01 only (quick smoke test)
	$(MAKE) test TEST_FILTER="01"

test-installed: ## Run tests against an already-installed Manager (no container lifecycle)
	./tests/run-all-tests.sh --skip-build --use-existing $(if $(TEST_FILTER),--test-filter "$(TEST_FILTER)")

# ---------- Install / Uninstall ----------

install: ## Install Manager locally (non-interactive, set AGENTTEAMS_LLM_API_KEY)
ifndef SKIP_BUILD
	$(MAKE) build
endif
	@echo "==> Installing AgentTeams Manager (non-interactive)..."
	AGENTTEAMS_NON_INTERACTIVE=1 AGENTTEAMS_VERSION=$(VERSION) AGENTTEAMS_MOUNT_SOCKET=1 \
		AGENTTEAMS_MATRIX_E2EE=0 \
		AGENTTEAMS_INSTALL_MANAGER_IMAGE=$(LOCAL_MANAGER) \
		AGENTTEAMS_INSTALL_WORKER_IMAGE=$(LOCAL_WORKER) \
		AGENTTEAMS_INSTALL_HERMES_WORKER_IMAGE=$(LOCAL_HERMES_WORKER) \
		AGENTTEAMS_INSTALL_OPENHUMAN_WORKER_IMAGE=$(LOCAL_OPENHUMAN_WORKER) \
		AGENTTEAMS_INSTALL_CONTROLLER_IMAGE=$(LOCAL_CONTROLLER) \
		bash -c 'bash <(curl -fsSL https://agentteams.cloud/install.sh) "$${@}"' -- manager

install-interactive: ## Install Manager interactively (prompts for config)
ifndef SKIP_BUILD
	$(MAKE) build
endif
	@echo "==> Installing AgentTeams Manager (interactive)..."
	AGENTTEAMS_VERSION=$(VERSION) AGENTTEAMS_MOUNT_SOCKET=1 \
		AGENTTEAMS_INSTALL_MANAGER_IMAGE=$(LOCAL_MANAGER) \
		AGENTTEAMS_INSTALL_WORKER_IMAGE=$(LOCAL_WORKER) \
		AGENTTEAMS_INSTALL_HERMES_WORKER_IMAGE=$(LOCAL_HERMES_WORKER) \
		AGENTTEAMS_INSTALL_OPENHUMAN_WORKER_IMAGE=$(LOCAL_OPENHUMAN_WORKER) \
		bash -c 'bash <(curl -fsSL https://agentteams.cloud/install.sh) "$${@}"' -- manager

uninstall: ## Stop and remove Manager + all Worker containers
	@echo "==> Uninstalling AgentTeams..."
	-docker stop agentteams-manager 2>/dev/null && docker rm agentteams-manager 2>/dev/null || true
	-docker stop agentteams-controller 2>/dev/null && docker rm agentteams-controller 2>/dev/null || true
	@for c in $$(docker ps -a --filter "name=agentteams-worker-" --format '{{.Names}}' 2>/dev/null); do \
		echo "  Removing Worker: $$c"; \
		docker rm -f "$$c" 2>/dev/null || true; \
	done
	-docker volume rm agentteams-data 2>/dev/null && echo "  Removed volume: agentteams-data" || true
	@ENV_FILE="$${AGENTTEAMS_ENV_FILE:-$${HOME}/agentteams-manager.env}"; \
	[ -f "$$ENV_FILE" ] || ENV_FILE="./agentteams-manager.env"; \
	if [ -f "$$ENV_FILE" ]; then \
		DATA_DIR=$$(grep '^AGENTTEAMS_DATA_DIR=' "$$ENV_FILE" 2>/dev/null | cut -d= -f2-); \
		if [ -n "$$DATA_DIR" ] && [ -d "$$DATA_DIR" ]; then \
			echo "  External data directory preserved: $$DATA_DIR"; \
			echo "  To delete: rm -rf $$DATA_DIR"; \
		fi; \
		WORKSPACE_DIR=$$(grep '^AGENTTEAMS_WORKSPACE_DIR=' "$$ENV_FILE" 2>/dev/null | cut -d= -f2-); \
		if [ -n "$$WORKSPACE_DIR" ] && [ -d "$$WORKSPACE_DIR" ]; then \
			PARENT=$$(dirname "$$WORKSPACE_DIR"); \
			BASE=$$(basename "$$WORKSPACE_DIR"); \
			RUNTIME=$$(grep '^AGENTTEAMS_MANAGER_RUNTIME=' "$$ENV_FILE" 2>/dev/null | cut -d= -f2- || echo "qwenpaw"); \
			if [ "$$RUNTIME" != "openclaw" ]; then \
				RM_IMAGE="$(LOCAL_MANAGER_QWENPAW)"; \
			else \
				RM_IMAGE="$(LOCAL_MANAGER)"; \
			fi; \
			if docker run --rm --entrypoint sh -v "$$PARENT:/host-parent" $$RM_IMAGE -c "rm -rf /host-parent/$$BASE" 2>/dev/null; then \
				echo "  Removed: $$WORKSPACE_DIR"; \
			else \
				echo "  WARNING: Failed to remove $$WORKSPACE_DIR (docker run failed)"; \
			fi; \
		fi; \
	fi
	@echo "==> AgentTeams uninstalled"

# ---------- Embedded Install / Uninstall / Test ----------

install-embedded: ## Install in embedded mode (dual-container: controller + agent)
ifndef SKIP_BUILD
	$(MAKE) build-embedded build-manager build-manager-qwenpaw build-worker build-qwenpaw-worker build-hermes-worker
endif
	@echo "==> Installing AgentTeams (embedded mode)..."
	AGENTTEAMS_NON_INTERACTIVE=1 \
		AGENTTEAMS_INSTALL_EMBEDDED_IMAGE=$(LOCAL_EMBEDDED) \
		AGENTTEAMS_INSTALL_MANAGER_IMAGE=$(LOCAL_MANAGER) \
		AGENTTEAMS_INSTALL_MANAGER_QWENPAW_IMAGE=$(LOCAL_MANAGER_QWENPAW) \
		AGENTTEAMS_INSTALL_WORKER_IMAGE=$(LOCAL_WORKER) \
		AGENTTEAMS_INSTALL_QWENPAW_WORKER_IMAGE=$(LOCAL_QWENPAW_WORKER) \
		AGENTTEAMS_INSTALL_HERMES_WORKER_IMAGE=$(LOCAL_HERMES_WORKER) \
		AGENTTEAMS_INSTALL_OPENHUMAN_WORKER_IMAGE=$(LOCAL_OPENHUMAN_WORKER) \
		AGENTTEAMS_MATRIX_E2EE=0 \
		bash -c 'bash <(curl -fsSL https://agentteams.cloud/install.sh) "$${@}"' --

wait-ready-embedded: ## Wait for embedded-mode services to be ready
	@echo "==> Waiting for embedded services..."
	@TIMEOUT=300; ELAPSED=0; \
	while [ "$$ELAPSED" -lt "$$TIMEOUT" ]; do \
		RESULT=$$(docker exec agentteams-controller bash -c 'curl -s -o /dev/null -w "%{http_code} " "http://127.0.0.1:6167/_matrix/client/versions" 2>/dev/null || echo "000 "; curl -s -o /dev/null -w "%{http_code} " "http://127.0.0.1:9000/minio/health/live" 2>/dev/null || echo "000 "; curl -s -o /dev/null -w "%{http_code}" "http://127.0.0.1:8001/" 2>/dev/null || echo "000"' 2>/dev/null); \
		MATRIX=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f1); \
		MINIO=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f2); \
		CONSOLE=$$(echo "$$RESULT" | tr -d '\n' | cut -d' ' -f3); \
		AGENT=$$(docker ps --format '{{.Names}}' 2>/dev/null | grep -c '^agentteams-manager$$' || echo 0); \
		if [ "$$MATRIX" = "200" ] && [ "$$MINIO" = "200" ] && [ "$$CONSOLE" = "200" ] && [ "$$AGENT" -ge 1 ]; then \
			echo "==> All services ready (took $${ELAPSED}s)"; \
			echo "==> Waiting 60s for Manager Agent initialization..."; \
			sleep 60; \
			echo "==> Manager Agent should be ready now"; \
			exit 0; \
		fi; \
		sleep 5; \
		ELAPSED=$$((ELAPSED + 5)); \
		echo "    Still waiting... ($${ELAPSED}s) Matrix=$$MATRIX MinIO=$$MINIO Console=$$CONSOLE Agent=$$AGENT"; \
	done; \
	echo "ERROR: Embedded services did not become ready within $${TIMEOUT}s"; \
	exit 1

test-embedded: ## Run integration tests in embedded mode
ifdef SKIP_INSTALL
	@echo "==> Running tests against existing embedded installation"
	@docker exec agentteams-manager touch /root/manager-workspace/yolo-mode 2>/dev/null || true
	./tests/run-all-tests.sh --skip-build --use-existing $(if $(TEST_FILTER),--test-filter "$(TEST_FILTER)")
else
	@echo "==> Installing embedded mode and running tests"
	$(MAKE) uninstall-embedded 2>/dev/null || true
	AGENTTEAMS_YOLO=1 \
		$(MAKE) install-embedded
	$(MAKE) wait-ready-embedded
	./tests/run-all-tests.sh --skip-build --use-existing $(if $(TEST_FILTER),--test-filter "$(TEST_FILTER)")
endif

uninstall-embedded: ## Stop and remove embedded containers
	@echo "==> Uninstalling AgentTeams (embedded mode)..."
	-docker stop agentteams-manager 2>/dev/null && docker rm agentteams-manager 2>/dev/null || true
	-docker stop agentteams-controller 2>/dev/null && docker rm agentteams-controller 2>/dev/null || true
	@for c in $$(docker ps -a --filter "name=agentteams-worker-" --format '{{.Names}}' 2>/dev/null); do \
		echo "  Removing Worker: $$c"; \
		docker rm -f "$$c" 2>/dev/null || true; \
	done
	-docker volume rm agentteams-data 2>/dev/null && echo "  Removed volume: agentteams-data" || true
	@if [ -d "$${HOME}/agentteams-manager" ]; then \
		rm -rf "$${HOME}/agentteams-manager" && echo "  Cleaned workspace: ~/agentteams-manager"; \
	fi
	@echo "==> AgentTeams (embedded) uninstalled"

# ---------- Replay ----------

replay: ## Send a task to Manager (TASK="..." or interactive, YOLO mode auto-enabled)
	@docker exec agentteams-controller touch /root/manager-workspace/yolo-mode 2>/dev/null || true
ifdef TASK
	REPLAY_USE_DOCKER_EXEC=1 ./scripts/replay-task.sh "$(TASK)"
else
	REPLAY_USE_DOCKER_EXEC=1 ./scripts/replay-task.sh
endif

replay-log: ## View the latest replay conversation log
	@LATEST=$$(ls -t logs/replay/replay-*.log 2>/dev/null | head -1); \
	if [ -z "$$LATEST" ]; then \
		echo "No replay logs found. Run 'make replay' first."; \
	else \
		echo "==> Latest log: $$LATEST"; \
		echo ""; \
		cat "$$LATEST"; \
	fi

# ---------- Verify ----------

verify: ## Run post-install verification against the running Manager container
	@bash ./install/agentteams-verify.sh $(or $(CONTAINER),agentteams-controller)

BUNDLE ?=
RUNTIME ?=

verify-bundle: ## Bundle L3/L4 conformance: isolated install/load/uninstall, upgrade + rollback (P-b/P-c); narrow with BUNDLE=matrix|teamharness and RUNTIME=<adapter>
	@set -e; \
	case "$(BUNDLE)" in \
	  ""|all) paths="plugins/tests/agentteams-matrix/test_matrix_bundle_lifecycle.py plugins/tests/teamharness/test_teamharness_bundle_lifecycle.py" ;; \
	  matrix|agentteams-matrix) paths="plugins/tests/agentteams-matrix/test_matrix_bundle_lifecycle.py" ;; \
	  teamharness|agentteams-teamharness) paths="plugins/tests/teamharness/test_teamharness_bundle_lifecycle.py" ;; \
	  *) echo "unknown BUNDLE=$(BUNDLE) (use matrix, teamharness or empty)" >&2; exit 2 ;; \
	esac; \
	echo "==> Bundle lifecycle conformance (L3 isolation + L4 upgrade/rollback)"; \
	python3 -m pytest -q $$paths $(if $(RUNTIME),-k $(RUNTIME))

# ---------- Dev utils ----------

status: ## Show status of Manager and all Worker containers
	@echo "==> AgentTeams container status:"
	@docker ps -a --filter "name=agentteams-" --format "table {{.Names}}\t{{.Status}}\t{{.Image}}" 2>/dev/null \
		|| echo "  (no containers found or Docker not available)"

logs: ## Show recent logs for Manager and all Workers (override with LINES=N, default 50)
	@echo "==> Controller logs (last $(LINES) lines):"
	@docker logs agentteams-controller --tail $(LINES) 2>/dev/null || echo "  (Controller container not found)"
	@echo ""
	@for c in $$(docker ps -a --filter "name=agentteams-worker-" --format '{{.Names}}' 2>/dev/null); do \
		echo "==> Worker: $$c (last $(LINES) lines):"; \
		docker logs "$$c" --tail $(LINES) 2>/dev/null || echo "  (container not running)"; \
		echo ""; \
	done

# ---------- Mirror upstream images ----------

mirror-images: ## Mirror upstream images to Higress registry (multi-arch, via skopeo)
	./hack/mirror-images.sh

# ---------- Clean ----------

clean: ## Remove local images and test containers
	@echo "==> Stopping and removing test containers..."
	-docker stop $(TEST_CONTAINER) 2>/dev/null
	-docker rm $(TEST_CONTAINER) 2>/dev/null
	-docker ps -a --filter "name=agentteams-test-worker-" --format '{{.Names}}' | xargs -r docker rm -f 2>/dev/null
	@echo "==> Removing local images..."
	-docker rmi $(LOCAL_MANAGER) 2>/dev/null
	-docker rmi $(LOCAL_WORKER) 2>/dev/null
	-docker rmi $(LOCAL_DEEPSEEK_HARNESS_WORKER) 2>/dev/null
	-docker rmi $(LOCAL_OPENCLAW_BASE) 2>/dev/null
	@echo "==> Clean complete"

# ---------- Local K8s (kind + Helm) ----------

local-k8s-up: ## Create kind cluster and deploy AgentTeams via Helm
	@bash hack/local-k8s-up.sh

local-k8s-down: ## Tear down the local AgentTeams kind cluster
	@bash hack/local-k8s-down.sh

generate: ## Regenerate deepcopy functions and sync CRDs to Helm chart
	$(MAKE) -C agentteams-controller generate

sync-crds: ## Sync CRDs from agentteams-controller/config/crd/ to helm/agentteams/crds/
	@echo "==> Syncing CRDs to Helm chart..."
	@cp agentteams-controller/config/crd/*.yaml helm/agentteams/crds/
	@echo "==> CRDs synced"

check-node-pins: ## Verify Node.js 24.24.0 / 26.15.1 pins across images
	bash hack/check-node-pins.sh
	bash hack/tests/test-node-version-guard.sh

check-crd-sync: ## Verify CRDs are in sync between controller and Helm chart
	@if ! diff -r agentteams-controller/config/crd/ helm/agentteams/crds/ >/dev/null 2>&1; then \
		echo "ERROR: CRD files are out of sync."; \
		echo "Source of truth: agentteams-controller/config/crd/"; \
		echo "Run 'make sync-crds' to fix."; \
		diff -r agentteams-controller/config/crd/ helm/agentteams/crds/; \
		exit 1; \
	fi
	@echo "==> CRDs are in sync"

helm-lint: ## Lint Helm chart
	@helm dependency build helm/agentteams/
	@helm lint helm/agentteams/

helm-template: ## Render Helm templates locally (dry-run validation)
	@helm dependency build helm/agentteams/
	@bash tests/check-helm-agentteams.sh

# ---------- Help ----------

help: ## Show this help
	@echo "AgentTeams Makefile targets:"
	@echo ""
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'
	@echo ""
	@echo "Variables:"
	@echo "  VERSION              Image tag             (default: latest)"
	@echo "  REGISTRY             Container registry    (default: higress-registry.cn-hangzhou.cr.aliyuncs.com)"
	@echo "  REPO                 Repository namespace  (default: agentteams)"
	@echo "  HIGRESS_REGISTRY     Base image registry   (default: cn-hangzhou, see below)"
	@echo "  SKIP_BUILD           Skip build in 'install' (set to 1 to skip)"
	@echo "  SKIP_INSTALL         Skip install in 'test' (set to 1 to test existing)"
	@echo "  TEST_FILTER          Test numbers to run   (e.g., '01 02 03')"
	@echo "  TEST_CONTAINER       Test container name   (default: agentteams-manager-test)"
	@echo "  DOCKER_PLATFORM      Build platform        (e.g., linux/amd64)"
	@echo "  MULTIARCH_PLATFORMS  Multi-arch platforms   (default: linux/amd64,linux/arm64)"
	@echo "  BUILDX_BUILDER       Buildx builder name   (default: agentteams-multiarch)"
	@echo ""
	@echo "HIGRESS_REGISTRY regions (mirrors auto-synced from cn-hangzhou):"
	@echo "  China (default):  higress-registry.cn-hangzhou.cr.aliyuncs.com"
	@echo "  North America:    higress-registry.us-west-1.cr.aliyuncs.com"
	@echo "  Southeast Asia:   higress-registry.ap-southeast-7.cr.aliyuncs.com"
	@echo ""
	@echo "Push (multi-arch by default):"
	@echo "  make push VERSION=0.1.0             # Build amd64+arm64 and push"
	@echo "  make push MULTIARCH_PLATFORMS=linux/amd64,linux/arm64,linux/arm/v7"
	@echo "  make push-native VERSION=dev        # Push native-arch only (dev, overwrites multi-arch!)"
	@echo ""
	@echo "Dev utils:"
	@echo "  make status                                     # Show all AgentTeams container statuses"
	@echo "  make logs                                       # Show last 50 lines of Manager + Worker logs"
	@echo "  make logs LINES=100                             # Show last 100 lines"
	@echo ""
	@echo "Install / Uninstall / Replay:"
	@echo "  AGENTTEAMS_LLM_API_KEY=sk-xxx make install          # Build + install Manager (non-interactive)"
	@echo "  AGENTTEAMS_LLM_API_KEY=sk-xxx AGENTTEAMS_DATA_DIR=~/agentteams-data make install  # With external data dir"
	@echo "  make uninstall                                  # Stop + remove Manager and Workers"
	@echo ""
	@echo "Test:"
	@echo "  AGENTTEAMS_LLM_API_KEY=sk-xxx make test             # Install + run all tests (auto cleanup)"
	@echo "  make test SKIP_BUILD=1                          # Run tests without rebuilding"
	@echo "  make test TEST_FILTER=\"01 02\"                   # Run specific tests only"
	@echo "  make test SKIP_INSTALL=1                        # Run tests against existing Manager"
	@echo "  make test TEST_CONTAINER=my-test                # Use custom container name"
	@echo "  make replay TASK=\"Create worker alice\"          # Send a task to Manager"
	@echo "  make replay                                     # Interactive task input"
	@echo ""
	@echo "Local K8s (kind + Helm):"
	@echo "  AGENTTEAMS_LLM_API_KEY=sk-xxx make local-k8s-up    # Create kind cluster + helm install"
	@echo "  make local-k8s-down                             # Tear down kind cluster"
	@echo "  make helm-template                              # Validate Helm templates"
	@echo ""
	@echo "Mirror variables (for 'make mirror-images'):"
	@echo "  DATE_TAG         Tag for date-pinned images  (default: YYYYMMDD)"
	@echo "  DRY_RUN          Show commands only           (set to 1)"
	@echo "  USE_CONTAINER    Use skopeo container         (set to 1)"

# ---- AgentTeams Dashboard targets ----
# Dashboard can be built from a local source tree (DASHBOARD_CONTEXT)
# or pulled from a registry. After AgentTeams is installed, use
# make install-dashboard to start the Dashboard container.
#
# Prerequisites:
#   - AgentTeams must already be installed (agentteams-controller running)
#   - For build-dashboard: DASHBOARD_CONTEXT must point to a dashboard repo
#     (default: ../agentteams-dashboard). Set DASHBOARD_IMAGE to use a
#     pre-built image instead.
#   - Linux/macOS only (Bash installer). Windows PowerShell installer
#     does not yet include dashboard support.
#
# Variables:
#   DASHBOARD_CONTEXT   Path to dashboard source tree (default: ../agentteams-dashboard)
#   DASHBOARD_IMAGE     Override dashboard image (derived from DASHBOARD_VERSION by default)
#   DASHBOARD_VERSION   Dashboard version tag (default: v1.4.1)
#   AGENTTEAMS_PORT_DASHBOARD   Dashboard host port (default: 13000)

DASHBOARD_CONTEXT ?= ../agentteams-dashboard
DASHBOARD_VERSION ?= v1.4.1
DASHBOARD_IMAGE ?= $(REGISTRY)/$(REPO)/agentteams-dashboard:$(DASHBOARD_VERSION)
AGENTTEAMS_PORT_DASHBOARD ?= 13000

.PHONY: build-dashboard
build-dashboard:
	@if [ ! -d "$(DASHBOARD_CONTEXT)" ]; then \
		echo "Error: DASHBOARD_CONTEXT=$(DASHBOARD_CONTEXT) does not exist"; \
		echo "Set DASHBOARD_CONTEXT to the path of the agentteams-dashboard source tree,"; \
		echo "or set DASHBOARD_IMAGE to use a pre-built image."; \
		exit 1; \
	fi
	@echo "==> Building dashboard image from $(DASHBOARD_CONTEXT)..."
	@if grep -q "image:" $(DASHBOARD_CONTEXT)/Makefile 2>/dev/null; then \
		$(MAKE) -C $(DASHBOARD_CONTEXT) image VERSION=$(DASHBOARD_VERSION); \
	else \
		docker build -t $(DASHBOARD_IMAGE) $(DASHBOARD_CONTEXT)/; \
	fi
	@echo "==> Dashboard image built: $(DASHBOARD_IMAGE)"

.PHONY: install-dashboard
install-dashboard:
	@echo "==> Installing agentteams-dashboard..."
	@if ! docker ps --format '{{.Names}}' 2>/dev/null | grep -q "^agentteams-controller$$"; then \
		echo "Error: agentteams-controller is not running."; \
		echo "Install AgentTeams first: make install-embedded or make install"; \
		exit 1; \
	fi
	@if [ -z "$$(docker images -q $(DASHBOARD_IMAGE) 2>/dev/null)" ]; then \
		echo "Image $(DASHBOARD_IMAGE) not found locally; pulling..."; \
		docker pull $(DASHBOARD_IMAGE) 2>/dev/null || { \
			echo "Pull failed. Build locally with: make build-dashboard"; \
			exit 1; \
		}; \
	fi
	AGENTTEAMS_NON_INTERACTIVE=1 \
		AGENTTEAMS_DASHBOARD=1 \
		AGENTTEAMS_DASHBOARD_VERSION=$(DASHBOARD_VERSION) \
		AGENTTEAMS_DASHBOARD_IMAGE=$(DASHBOARD_IMAGE) \
		AGENTTEAMS_PORT_DASHBOARD=$(AGENTTEAMS_PORT_DASHBOARD) \
		bash -c 'bash <(curl -fsSL https://agentteams.cloud/install.sh) "$${@}"' -- dashboard
	@echo "==> Dashboard installed. Access it at http://localhost:$(AGENTTEAMS_PORT_DASHBOARD)"

.PHONY: update-dashboard
update-dashboard: build-dashboard
	@echo "==> Updating agentteams-dashboard..."
	@docker rm -f agentteams-dashboard 2>/dev/null || true
	AGENTTEAMS_NON_INTERACTIVE=1 \
		AGENTTEAMS_DASHBOARD=1 \
		AGENTTEAMS_DASHBOARD_VERSION=$(DASHBOARD_VERSION) \
		AGENTTEAMS_DASHBOARD_IMAGE=$(DASHBOARD_IMAGE) \
		AGENTTEAMS_PORT_DASHBOARD=$(AGENTTEAMS_PORT_DASHBOARD) \
		bash -c 'bash <(curl -fsSL https://agentteams.cloud/install.sh) "$${@}"' -- dashboard
	@echo "==> Dashboard updated."

.PHONY: uninstall-dashboard
uninstall-dashboard:
	@echo "==> Uninstalling agentteams-dashboard..."
	@if docker ps -a --format '{{.Names}}' 2>/dev/null | grep -q "^agentteams-dashboard$$"; then \
		docker stop agentteams-dashboard 2>/dev/null || true; \
		docker rm agentteams-dashboard 2>/dev/null || true; \
		echo "  Removed agentteams-dashboard container"; \
	else \
		echo "  Dashboard container not found (already removed)"; \
	fi
	@echo "==> Dashboard uninstalled."

.PHONY: wait-dashboard-ready
wait-dashboard-ready:
	@echo "Waiting for Dashboard to be ready..."
	@PORT=$${AGENTTEAMS_PORT_DASHBOARD:-13000}; \
	for i in $$(seq 1 30); do \
		if curl -s -o /dev/null -w "%{http_code}" "http://127.0.0.1:$$PORT/" 2>/dev/null | grep -qE "200|301|302"; then \
			echo "Dashboard ready on port $$PORT"; \
			exit 0; \
		fi; \
		sleep 2; \
	done; \
	echo "Dashboard startup timed out"; \
	exit 1
