#!/bin/bash
# upgrade-builtins.sh - Upgrade Manager workspace builtin files and sync Worker builtins to MinIO
#
# Called by start-manager-agent.sh on first boot or when image version changes.
# Strategy:
#   - .md files: merge (replace builtin section, preserve user content below end marker)
#   - scripts/ and references/ dirs: always overwrite from image
#   - Worker builtins: publish templates for controller-managed Worker workspaces
#   - Workers no longer need to pull from shared/builtins/worker/ on startup

set -e

AGENT_SRC="/opt/agentteams/agent"
WORKSPACE="/root/manager-workspace"
IMAGE_VERSION=$(cat "${AGENT_SRC}/.builtin-version" 2>/dev/null || echo "unknown")
MANAGER_RUNTIME="${AGENTTEAMS_MANAGER_RUNTIME:-qwenpaw}"

source /opt/agentteams/scripts/lib/agentteams-env.sh
source /opt/agentteams/scripts/lib/builtin-merge.sh

log() {
    echo "[upgrade-builtins $(date '+%Y-%m-%d %H:%M:%S')] $1"
}

# ============================================================
# Step 1: Upgrade Manager workspace .md files (14 files)
# ============================================================
log "Step 1: Upgrading Manager workspace .md files..."

update_builtin_section "${WORKSPACE}/SOUL.md" "${AGENT_SRC}/SOUL.md"
# Use runtime-specific HEARTBEAT.md for CoPaw
if [ "${MANAGER_RUNTIME}" = "copaw" ] && [ -f "${AGENT_SRC}/copaw-manager-agent/HEARTBEAT.md" ]; then
    update_builtin_section "${WORKSPACE}/HEARTBEAT.md" "${AGENT_SRC}/copaw-manager-agent/HEARTBEAT.md"
else
    update_builtin_section "${WORKSPACE}/HEARTBEAT.md" "${AGENT_SRC}/HEARTBEAT.md"
fi
# Use runtime-specific AGENTS.md for CoPaw
if [ "${MANAGER_RUNTIME}" = "copaw" ] && [ -f "${AGENT_SRC}/copaw-manager-agent/AGENTS.md" ]; then
    update_builtin_section "${WORKSPACE}/AGENTS.md" "${AGENT_SRC}/copaw-manager-agent/AGENTS.md"
else
    update_builtin_section "${WORKSPACE}/AGENTS.md" "${AGENT_SRC}/AGENTS.md"
fi
update_builtin_section "${WORKSPACE}/TOOLS.md" "${AGENT_SRC}/TOOLS.md"

# Retire only the shipped skill. Keep local additions outside skill discovery.
legacy_skill="${WORKSPACE}/skills/project-management"
if [ -f "${legacy_skill}/SKILL.md" ] && grep -q 'Use when admin asks to start a multi-worker project' "${legacy_skill}/SKILL.md"; then
    archive="$(mktemp -d "${WORKSPACE}/.retired-skills.XXXXXXXX")" || exit 1
    mv "${legacy_skill}" "${archive}/" || exit 1
fi

# SKILL.md upgrade strategy depends on runtime:
#   - CoPaw: direct copy (YAML front matter must be at byte 0; markers would break parsing)
#   - OpenClaw: marker-based merge (preserves user content after builtin-end marker)
_upgrade_skill_md() {
    local src="$1" dst="$2"
    [ -f "${src}" ] || return 0
    mkdir -p "$(dirname "${dst}")"
    if [ "${MANAGER_RUNTIME}" = "copaw" ]; then
        cp "${src}" "${dst}"
    else
        update_builtin_section "${dst}" "${src}"
    fi
}

for skill_dir in "${AGENT_SRC}/skills"/*/; do
    skill_name=$(basename "${skill_dir}")
    _upgrade_skill_md "${skill_dir}SKILL.md" "${WORKSPACE}/skills/${skill_name}/SKILL.md"
    log "  Upgraded: skills/${skill_name}/SKILL.md"
done

for skill_dir in "${AGENT_SRC}/worker-skills"/*/; do
    skill_name=$(basename "${skill_dir}")
    _upgrade_skill_md "${skill_dir}SKILL.md" "${WORKSPACE}/worker-skills/${skill_name}/SKILL.md"
    log "  Upgraded: worker-skills/${skill_name}/SKILL.md"
done

# ============================================================
# Step 2: Always overwrite scripts/ and references/ from image
# ============================================================
log "Step 2: Syncing scripts and references..."

for skill_dir in "${AGENT_SRC}/skills"/*/; do
    skill_name=$(basename "${skill_dir}")
    if [ -d "${skill_dir}scripts" ]; then
        mkdir -p "${WORKSPACE}/skills/${skill_name}/scripts"
        cp -r "${skill_dir}scripts/." "${WORKSPACE}/skills/${skill_name}/scripts/"
        find "${WORKSPACE}/skills/${skill_name}/scripts" -name '*.sh' -exec chmod +x {} + 2>/dev/null || true
        log "  Synced scripts: skills/${skill_name}/scripts/"
    fi
    if [ -d "${skill_dir}references" ]; then
        mkdir -p "${WORKSPACE}/skills/${skill_name}/references"
        cp -r "${skill_dir}references/." "${WORKSPACE}/skills/${skill_name}/references/"
        log "  Synced references: skills/${skill_name}/references/"
    fi
done

for skill_dir in "${AGENT_SRC}/worker-skills"/*/; do
    skill_name=$(basename "${skill_dir}")
    if [ -d "${skill_dir}scripts" ]; then
        mkdir -p "${WORKSPACE}/worker-skills/${skill_name}/scripts"
        cp -r "${skill_dir}scripts/." "${WORKSPACE}/worker-skills/${skill_name}/scripts/"
        find "${WORKSPACE}/worker-skills/${skill_name}/scripts" -name '*.sh' -exec chmod +x {} + 2>/dev/null || true
        log "  Synced scripts: worker-skills/${skill_name}/scripts/"
    fi
done

# Sync state.json template if not yet present (never overwrite user data)
if [ ! -f "${WORKSPACE}/state.json" ]; then
    if [ -f "${AGENT_SRC}/state.json" ]; then
        cp "${AGENT_SRC}/state.json" "${WORKSPACE}/state.json"
        log "  Initialized state.json"
    fi
fi

# ============================================================
# Step 3: Publish Worker builtin templates to MinIO shared/builtins/worker/
# ============================================================
log "Step 3: Publishing Worker builtins to MinIO..."

WORKER_AGENT_SRC="${AGENT_SRC}/worker-agent"

if [ -d "${WORKER_AGENT_SRC}" ] && mc alias ls "${AGENTTEAMS_STORAGE_ALIAS}" > /dev/null 2>&1; then
    ensure_mc_credentials 2>/dev/null || true
    # Publish AGENTS.md (pure builtin content without markers, for comparison)
    # We publish the marker-wrapped version so Workers can update their copy directly
    mc cp "${WORKER_AGENT_SRC}/AGENTS.md" \
        "${AGENTTEAMS_STORAGE_PREFIX}/shared/builtins/worker/AGENTS.md" 2>/dev/null \
        && log "  Published: shared/builtins/worker/AGENTS.md" \
        || log "  WARNING: Failed to publish AGENTS.md to MinIO (MinIO may not be ready yet)"

    # Publish all builtin skills from worker-agent/skills/
    if [ -d "${WORKER_AGENT_SRC}/skills" ]; then
        for _skill_dir in "${WORKER_AGENT_SRC}/skills"/*/; do
            [ ! -d "${_skill_dir}" ] && continue
            _skill_name=$(basename "${_skill_dir}")
            mc mirror "${_skill_dir}" \
                "${AGENTTEAMS_STORAGE_PREFIX}/shared/builtins/worker/skills/${_skill_name}/" --overwrite 2>/dev/null \
                && log "  Published: shared/builtins/worker/skills/${_skill_name}/" \
                || log "  WARNING: Failed to publish builtin skill ${_skill_name} to MinIO"
        done
    fi

    # Publish all worker-skills directories to builtins so Workers can refresh assigned skills
    for _skill_dir in "${AGENT_SRC}/worker-skills"/*/; do
        _skill_name=$(basename "${_skill_dir}")
        mc mirror "${_skill_dir}" \
            "${AGENTTEAMS_STORAGE_PREFIX}/shared/builtins/worker/skills/${_skill_name}/" --overwrite 2>/dev/null \
            && log "  Published: shared/builtins/worker/skills/${_skill_name}/" \
            || log "  WARNING: Failed to publish worker-skill ${_skill_name} to MinIO"
    done
else
    log "  Skipping MinIO publish (worker-agent dir not found or mc not configured)"
fi

# ============================================================
# Step 4: Sync builtins to all Worker CR workspaces
# This ensures workers get builtin updates directly in their workspace,
# eliminating the need for workers to pull from shared/builtins/worker/ on startup.
# ============================================================
log "Step 4: Syncing builtins to Worker CR workspaces..."

if [ -d "${WORKER_AGENT_SRC}" ] && mc alias ls "${AGENTTEAMS_STORAGE_ALIAS}" > /dev/null 2>&1; then
    ensure_mc_credentials 2>/dev/null || true
    WORKERS_JSON=$(agt get workers -o json 2>/dev/null || echo '{"workers":[]}')
    REGISTERED_WORKERS=$(printf '%s' "${WORKERS_JSON}" | jq -r '.workers[]?.name')

    if [ -n "${REGISTERED_WORKERS}" ]; then
        for _worker_name in ${REGISTERED_WORKERS}; do
            [ -z "${_worker_name}" ] && continue
            log "  Syncing builtins to worker: ${_worker_name}"

            # Determine agent source based on role and runtime
            _worker_role=$(printf '%s' "${WORKERS_JSON}" | jq -r --arg w "${_worker_name}" '.workers[] | select(.name == $w) | .role // "worker"')
            _worker_runtime=$(printf '%s' "${WORKERS_JSON}" | jq -r --arg w "${_worker_name}" '.workers[] | select(.name == $w) | .runtime // "qwenpaw"')
            if [ "${_worker_role}" = "team_leader" ] && [ -d "${AGENT_SRC}/team-leader-agent" ]; then
                _worker_agent_src="${AGENT_SRC}/team-leader-agent"
            elif [ "${_worker_runtime}" = "copaw" ]; then
                _worker_agent_src="${AGENT_SRC}/copaw-worker-agent"
            elif [ "${_worker_runtime}" = "hermes" ]; then
                _worker_agent_src="${AGENT_SRC}/hermes-worker-agent"
            else
                _worker_agent_src="${WORKER_AGENT_SRC}"
            fi

            _prompt_source=$(printf '%s' "${WORKERS_JSON}" | jq -r --arg w "${_worker_name}" '.workers[] | select(.name == $w) | .promptSource // ""')
            if [ "${_prompt_source}" != "workspace-v1" ]; then
                update_builtin_section_minio \
                    "${AGENTTEAMS_STORAGE_PREFIX}/agents/${_worker_name}/AGENTS.md" \
                    "${_worker_agent_src}/AGENTS.md" \
                    && log "    Merged AGENTS.md" \
                    || log "    WARNING: Failed to merge AGENTS.md"
            fi

            if [ -f "${_worker_agent_src}/HEARTBEAT.md" ]; then
                mc cp "${_worker_agent_src}/HEARTBEAT.md" \
                    "${AGENTTEAMS_STORAGE_PREFIX}/agents/${_worker_name}/HEARTBEAT.md" 2>/dev/null \
                    && log "    Updated HEARTBEAT.md" \
                    || log "    WARNING: Failed to sync HEARTBEAT.md"
            fi

            # Push all builtin skills from runtime-specific agent dir
            if [ -d "${_worker_agent_src}/skills" ]; then
                for _skill_dir in "${_worker_agent_src}/skills"/*/; do
                    [ ! -d "${_skill_dir}" ] && continue
                    _skill_name=$(basename "${_skill_dir}")
                    mc mirror "${_skill_dir}" \
                        "${AGENTTEAMS_STORAGE_PREFIX}/agents/${_worker_name}/skills/${_skill_name}/" --overwrite 2>/dev/null \
                        && log "    Updated builtin skill: ${_skill_name}" \
                        || log "    WARNING: Failed to sync builtin skill ${_skill_name}"
                done
            fi

            # Push assigned on-demand skills from Worker.spec.skills.
            for _skill_name in $(printf '%s' "${WORKERS_JSON}" | jq -r --arg w "${_worker_name}" \
                '.workers[] | select(.name == $w) | .skills[]?'); do
                [ -z "${_skill_name}" ] && continue

                _skill_src="${WORKSPACE}/worker-skills/${_skill_name}"
                if [ -d "${_skill_src}" ]; then
                    mc mirror "${_skill_src}/" \
                        "${AGENTTEAMS_STORAGE_PREFIX}/agents/${_worker_name}/skills/${_skill_name}/" --overwrite 2>/dev/null \
                        && log "    Updated assigned skill: ${_skill_name}" \
                        || log "    WARNING: Failed to sync assigned skill ${_skill_name}"
                fi
            done
        done
        log "  Synced builtins to $(echo "${REGISTERED_WORKERS}" | wc -w) worker(s)"
    else
        log "  No workers registered, skipping sync"
    fi
else
    log "  Skipping worker sync (worker-agent dir not found or mc not configured)"
fi

# ============================================================
# Step 5: Write installed version
# ============================================================
echo "${IMAGE_VERSION}" > "${WORKSPACE}/.builtin-version"
log "Step 5: Installed version: ${IMAGE_VERSION}"

# ============================================================
# Step 6: Mark that workers need builtin update notification
# ============================================================
# Check the authoritative Worker API; if any Workers exist, mark for post-startup notification.
WORKERS_JSON=$(agt get workers -o json 2>/dev/null || echo '{"workers":[]}')
if printf '%s' "${WORKERS_JSON}" | jq -e '.workers | length > 0' > /dev/null 2>&1; then
    touch "${WORKSPACE}/.upgrade-pending-worker-notify"
    log "Step 6: Marked for worker skill notification (workers registered)"
else
    log "Step 6: No workers registered, skipping notification mark"
fi

log "Upgrade complete (version: ${IMAGE_VERSION})"
