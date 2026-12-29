#!/usr/bin/env ruby
# frozen_string_literal: true

require "pathname"
require "yaml"

repo_root = Pathname.new(__dir__).join("../../..").expand_path
plugin_root = repo_root / "plugins/teamharness"
manifest_path = plugin_root / "plugin.yaml"
boundary_doc = repo_root / "docs/design/teamharness/boundary-and-contracts.md"
runtime_design_doc = repo_root / "docs/design/teamharness/project-task-runtime-design.md"

def fail!(message)
  warn "ERROR: #{message}"
  exit 1
end

def assert(condition, message)
  fail!(message) unless condition
end

def assert_file(path)
  assert(path.file?, "missing file: #{path}")
end

def read(path)
  path.read(encoding: "utf-8")
end

def normalized(text)
  text.gsub(/\s+/, " ")
end

def skill_frontmatter(path)
  text = read(path)
  match = text.match(/\A---\n(.*?)\n---\n/m)
  fail!("skill missing YAML front matter: #{path}") unless match
  YAML.safe_load(match[1]) || {}
end

manifest = YAML.load_file(manifest_path)

assert_file(boundary_doc)
doc = read(boundary_doc)
[
  "TeamHarness v0.1",
  "does not own worker lifecycle",
  "desired.agentPackage",
  "AgentTeams AgentSpec package"
].each do |needle|
  assert(doc.include?(needle), "boundary doc must describe #{needle.inspect}")
end

assert_file(runtime_design_doc)

# Builtin Leader guidance must agree with Controller resource authorization.
leader_guidance = [plugin_root / "prompts/agent/leader.md", plugin_root / "prompts/agent/leader-heartbeat.md", plugin_root / "skills/team/organization/SKILL.md"].map { |path| read(path) }.join("\n")
assert(!leader_guidance.match?(/^\s*agt worker (wake|sleep|ensure-ready)\b/), "Leader guidance must not prescribe resource lifecycle writes")
assert(leader_guidance.include?("Manager or platform Admin"), "Leader runtime blockers must name the resource authority")

task_skill = normalized(read(plugin_root / "skills/team/task-management/SKILL.md"))
assert(task_skill.include?("Your own package bootstrap, onboarding, configuration and readiness checks are runtime administration") &&
       task_skill.include?("Do not delegate them to another Worker or create a business Task for them"),
       "Leader intake must distinguish its own runtime administration from business delivery")
assert(task_skill.include?("distinct Worker identities") && task_skill.include?("every required upstream result"),
       "Leader planning must preserve explicit independent assignees and all required inputs to aggregation")

runtime_design = read(runtime_design_doc)
assert(runtime_design.include?("submission_id") && runtime_design.include?("submitted_at") && runtime_design.include?("不透明、不可变提交身份"), "runtime design must define opaque immutable submission identity")
assert(runtime_design.include?("teamharness.task-result.v1") && runtime_design.include?("canonical_json"), "runtime design must define the cross-runtime result digest domain and canonical payload")
assert(runtime_design.include?("notes") && runtime_design.include?("不参与摘要") && runtime_design.include?("保持调用方给出的顺序"), "runtime design must define digest exclusions and deliverable ordering")
assert(runtime_design.include?("result-submitted:v1") && runtime_design.include?("project_id || NUL || task_id || NUL || submission_id"), "runtime design must define the continuation delivery id formula")
assert(runtime_design.include?('"status": "pending"') && runtime_design.include?('"status": "resolved"') && runtime_design.include?('"resolution": "completed"'), "runtime design must define pending and resolved continuation markers")
assert(runtime_design.include?("compare-and-swap (CAS)") && runtime_design.include?("single-writer"), "runtime design must state its single-writer and cross-process CAS boundary")
assert(runtime_design.include?("project projection") && runtime_design.include?("statePersisted: true") && runtime_design.include?("可检测、可重试、可修复"), "runtime design must define retry repair for project and task remote projections")
assert(runtime_design.include?("同一 submission 与同一决定的重试是幂等的"), "runtime design must define idempotent result acceptance")
assert(runtime_design.include?("可信 Leader") && runtime_design.include?("Worker runtime") && runtime_design.include?("不得调用 accept、cancel"), "runtime design must reserve continuation decisions for the trusted Leader")
assert(runtime_design.include?("submissionId") && runtime_design.include?("布尔值 `accepted`") && runtime_design.include?("过期 identity"), "runtime design must fence explicit Leader decisions")
assert(%w[cancel_reason replacement_task_id cancelled_at].all? { |field| runtime_design.include?(field) }, "runtime design must define durable cancellation fields")
assert(runtime_design.include?("standalone MCP 的 `accept_task_result`") && runtime_design.include?("CoPaw 原生 `projectflow`") && runtime_design.include?("不凭空创建 `requester_report`") && runtime_design.include?("不能据此省略"), "runtime design must distinguish requester report projections without dropping report responsibility")
assert(runtime_design.include?("经 Controller 授权的调用方") && runtime_design.include?("POST /api/v1/projects/{id}/tasks/{taskId}/cancel") && runtime_design.include?("不得自动验收"), "runtime design must define authorized Controller cancellation without automatic acceptance")
assert(runtime_design.include?("tasks[].cancellation") && runtime_design.include?("ProjectMeta-first") && runtime_design.include?("cancellation` envelope"), "runtime design must define durable Controller cancellation retry fencing")
assert(runtime_design.include?("plan_dag` / `plan_loop`") && runtime_design.include?("不能原地改回非终态") && runtime_design.include?("不能从计划删除"), "runtime design must preserve cancellation decisions across replans")
assert(runtime_design.include?("TaskMeta.status == submitted") && runtime_design.include?("continuation.status == pending") && runtime_design.include?('submission_id != ""') && runtime_design.include?('delivery_id != ""'), "runtime design must define fail-closed PR2 continuation eligibility")
assert(runtime_design.include?("Controller 周期调度") && runtime_design.include?("Matrix 唤醒") && runtime_design.include?("明确 deferred"), "runtime design must defer Controller scheduling and Matrix wake delivery")
assert(runtime_design.include?("不能声称任务已恢复") && !runtime_design.include?("TASK_CONTINUE") && !runtime_design.include?("QwenPaw plugin"), "runtime design must not claim that wake scheduling or recovery is implemented")

assert(manifest.dig("metadata", "name") == "teamharness", "metadata.name must be teamharness")

prompts = manifest.fetch("prompts")
assert_file(plugin_root / prompts.fetch("team"))
agent_prompts = prompts.fetch("agent")
expected_agent_prompts = {
  "leader" => "prompts/agent/leader.md",
  "worker" => "prompts/agent/worker.md",
  "remoteMember" => "prompts/agent/remote-member.md"
}
assert(agent_prompts == expected_agent_prompts, "unexpected agent prompts: #{agent_prompts.inspect}")
manager_prompts = prompts.fetch("manager")
expected_manager_prompts = {
  "agents" => "prompts/manager/AGENTS.md",
  "tools" => "prompts/manager/TOOLS.md",
  "heartbeat" => "prompts/manager/HEARTBEAT.md"
}
assert(manager_prompts == expected_manager_prompts, "unexpected manager prompts: #{manager_prompts.inspect}")

[
  prompts.fetch("team"),
  *agent_prompts.values,
  *manager_prompts.values
].each { |path| assert_file(plugin_root / path) }

team_prompt = read(plugin_root / prompts.fetch("team"))
assert(team_prompt.include?("stable collaboration"), "team prompt must define stable collaboration rules")
assert(normalized(team_prompt).include?("room-join notices, duplicate acknowledgements") &&
       normalized(team_prompt).include?('a plain name without a leading `@`'),
       "Managed task-room guidance must prevent passive messages from waking Workers")
assert(team_prompt.include?("Request Modes"), "team prompt must define request modes")
assert(team_prompt.include?("Direct Reply"), "team prompt must allow ordinary direct replies")
assert(!team_prompt.include?("Lightweight Action"), "team prompt must not keep the old lightweight action mode")
assert(team_prompt.include?("### Task Work"), "team prompt must define Task Work")
assert(team_prompt.include?("Project Work"), "team prompt must reserve project/task flow for project work")
assert(team_prompt.include?("Request Modes And Standard Flow"), "team prompt must merge request modes and standard flow")
assert(!team_prompt.include?("Project Wake-Up Recovery"), "team prompt must not keep project wake-up as a standalone chapter")
assert(normalized(team_prompt).include?('For a verified `task/v1` event, use the common `task` tool'),
       "team prompt must route managed delegation to the common task tool")
assert(!team_prompt.match?(/\b(?:create_project|start_project|plan_dag|plan_loop)\b/),
       "Project operations belong in the Leader skill, outside shared Worker context")
assert(!team_prompt.include?("Load `teamharness-team-coordination` if the boundary is unclear"), "team prompt quick task flow must not re-run mode selection")
assert(team_prompt.include?("Rooms and Channels"), "team prompt must define rooms and channels")
assert(team_prompt.include?("Source channel / requester room"), "team prompt must define source/requester channels")
assert(team_prompt.include?("DingTalk") && team_prompt.include?("DM or Team room"), "team prompt must describe requester/source intake channels")
assert(team_prompt.include?("Task room: a Matrix room"), "team prompt must define Matrix task rooms")
assert(team_prompt.include?("verified runtime Task binding"), "shared guidance must require a verified binding")
assert(!team_prompt.match?(/roomflow|projectflow/), "Leader-only tools must stay out of shared guidance")
assert(team_prompt.include?("DingTalk") && team_prompt.include?("external channel"), "team prompt must use one requester/source model across source channels")
assert(!team_prompt.include?("Event Resume Flow"), "team prompt must not expose a standalone event resume flow")
assert(!team_prompt.include?("check_active_tasks"), "team prompt must not mention cancelled hook recovery checks")
assert(team_prompt.include?("DAG") && team_prompt.include?("Loop"), "team prompt must retain DAG and Loop project modes")
assert(team_prompt.include?("prepared output directory"), "team prompt must respect prepared output paths")
assert(team_prompt.include?("non-overridable"), "team prompt must make credential safety non-overridable")
assert(team_prompt.include?("authorization headers"), "team prompt must forbid credential disclosure")
assert(team_prompt.include?("Team Worker Coordination"), "team prompt must define TeamHarness Worker coordination")
assert(team_prompt.include?("Workers in the team roster"), "team prompt must make TeamHarness Worker roster authoritative")
assert(team_prompt.include?("chat_with_agent"), "team prompt must mention internal agent tools")
assert(team_prompt.include?("Do not use internal agent tools"), "team prompt must forbid internal agent tools for Worker coordination")
assert(team_prompt.include?("Matrix Mentions"), "team prompt must define Matrix mention rules")
assert(team_prompt.include?("m.mentions") && team_prompt.include?("full member Matrix user id"), "team prompt must require resolvable Matrix mentions")
assert(team_prompt.include?("wrong") && team_prompt.include?("@name"), "team prompt must reject wrong Matrix @ names")
assert(team_prompt.include?("Direct Reply And NO_REPLY"), "team prompt must define direct reply and NO_REPLY rules")
assert(team_prompt.include?("Long Matrix Messages"), "team prompt must limit long Matrix messages")
assert(team_prompt.include?("Artifacts And Documents"), "team prompt must define artifact publication")
assert(team_prompt.include?("artifact publish_file"), "team prompt must use artifact publish_file for artifacts")
assert(team_prompt.include?("only for Matrix rooms") && team_prompt.include?("non-Matrix requester channels"), "team prompt must not imply artifact publish_file works for external requester channels")
assert(team_prompt.include?("Leader Cross-Room Communication"), "team prompt must define leader cross-room communication")
assert(team_prompt.include?("teamharness-communication") && team_prompt.include?("message-tool payloads"), "team prompt must route detailed cross-room messaging to communication skill")

worker_prompt = read(plugin_root / agent_prompts.fetch("worker"))
assert(worker_prompt.include?("NO_REPLY") && worker_prompt.include?("ping-pong"), "worker prompt must suppress ping-pong")
assert(worker_prompt.include?("Direct Checks"), "worker prompt must define direct checks")
assert(!worker_prompt.include?("taskflow"), "worker prompt must avoid taskflow for direct checks")
remote_prompt = read(plugin_root / agent_prompts.fetch("remoteMember"))
assert(
  remote_prompt.include?("not") && remote_prompt.include?("AgentTeams-managed Worker"),
  "remote prompt must define remote worker boundary"
)
assert(remote_prompt.include?("current room/session"), "remote prompt must avoid message tool for current-session reports")
assert(remote_prompt.include?("ask your Leader to route it"), "remote members must use their Leader for cross-room reports")
leader_prompt = read(plugin_root / agent_prompts.fetch("leader"))
assert(normalized(leader_prompt).include?("`accept` or `reject` the exact submission ID") &&
       normalized(leader_prompt).include?("`complete` the main Task"), "leader prompt must fence subtask acceptance and explicit main completion")
assert(normalized(leader_prompt).include?("saved nodes") &&
       normalized(leader_prompt).include?("completion receipt"), "leader must distinguish planning and completion from chat replies")
assert(normalized(leader_prompt).include?("without creating a Task, Project or assignment"), "leader prompt must avoid durable state for direct replies")
assert(normalized(leader_prompt).include?("original Task ID, spec, requester and reply route"), "leader prompt must preserve existing requester routing")
assert(normalized(leader_prompt).include?("no submission ID") &&
       normalized(leader_prompt).include?("one reminder") &&
       normalized(leader_prompt).include?("does not prove that a tool or model is still running") &&
       normalized(leader_prompt).include?("full Matrix user ID") &&
       normalized(leader_prompt).include?("original execution ID"),
       "leader must verify a missing submission and direct one reminder to the assigned Worker")
manager_prompt = read(plugin_root / manager_prompts.fetch("agents"))
assert(manager_prompt.include?("control-plane"), "manager prompt must state the control-plane boundary")

skills = manifest.fetch("skills")
expected_skills = {
  "manager" => {
    "resource-management" => %w[manager],
    "gateway-management" => %w[manager]
  },
  "agent" => {
    "task-diagnosis" => %w[leader manager],
    "mcporter" => %w[leader worker manager remote-member],
    "find-skills" => %w[leader worker manager remote-member]
  },
  "team" => {
    "communication" => %w[leader worker manager remote-member],
    "repository-changes" => %w[leader worker remote-member],
    "file-sharing" => %w[leader worker manager remote-member],
    "roomflow" => %w[leader],
    "team-coordination" => %w[leader],
    "project-management" => %w[leader],
    "task-management" => %w[leader worker manager remote-member]
  }
}
assert(skills.keys.sort == expected_skills.keys.sort, "unexpected skill groups: #{skills.keys.inspect}")
expected_skills.each do |group, expected|
  entries = skills.fetch(group)
  actual = entries.to_h { |entry| [entry.fetch("id"), Array(entry.fetch("roles"))] }
  assert(actual == expected, "unexpected #{group} skills: #{actual.inspect}")
  entries.each do |entry|
    assert(!entry.fetch("id").start_with?("teamharness-"), "skill id must be unprefixed: #{entry.fetch("id")}")
    skill_path = plugin_root / entry.fetch("path") / "SKILL.md"
    assert_file(skill_path)
    frontmatter = skill_frontmatter(skill_path)
    expected_name = group == "team" ? "teamharness-#{entry.fetch("id")}" : entry.fetch("id")
    assert(frontmatter.fetch("name", nil) == expected_name, "skill #{entry.fetch("id")} front matter name must be #{expected_name}")
    description = frontmatter.fetch("description", "").to_s.strip
    assert(!description.empty?, "skill #{entry.fetch("id")} front matter description must be present")
  end
end

team_skill_dir = plugin_root / "skills/team"
communication_skill = read(team_skill_dir / "communication/SKILL.md")
roomflow_skill = read(team_skill_dir / "roomflow/SKILL.md")
coordination_skill = read(team_skill_dir / "team-coordination/SKILL.md")
project_skill = read(team_skill_dir / "project-management/SKILL.md")
project_description = skill_frontmatter(team_skill_dir / "project-management/SKILL.md").fetch("description")
assert(project_description.include?("explicitly requested Projects"), "Project discovery must be scoped")
[team_prompt, leader_prompt, worker_prompt, remote_prompt, manager_prompt, task_skill, project_skill].each do |content|
  assert(!content.match?(/\b(?:taskflow|task-execution|task-delegation|ack_task|submit_task|delegate_task|start_task|start_project|create_quick_project)\b/i),
         "retired Task operations must not enter the agent context")
end
[leader_prompt, worker_prompt, remote_prompt, manager_prompt].each do |content|
  assert(content.include?("teamharness-task-management"), "all roles must use the common Task skill")
end
assert(communication_skill.include?("ordinary direct replies"), "communication skill must cover ordinary direct replies")
assert(communication_skill.include?("lightweight one-off"), "communication skill must cover lightweight one-off routing")
assert(communication_skill.include?("current room/session"), "communication skill must avoid message tool for current-session replies")
assert(communication_skill.include?("cross-session"), "communication skill must cover cross-session message routing")
assert(communication_skill.include?("mentionSender"), "communication skill must document DingTalk sender mentions for requester reports")
assert(communication_skill.include?("Task room") && !communication_skill.include?("Team Room"), "communication skill must use task-room terminology")
assert(communication_skill.include?("Task Room Request Message"), "communication skill must define task-room request message shape")
assert(communication_skill.include?("PROJECT_REQUESTED: <short task or project title>"), "communication skill must give PROJECT_REQUESTED task-room request example")
assert(communication_skill.include?('"target": "room:!task-room:matrix.local"'), "communication skill PROJECT_REQUESTED example must use string Matrix room target")
assert(communication_skill.include?("@prod-observe-oncall-bot:at-cn-rpg4um9o601"), "communication skill PROJECT_REQUESTED example must use a full Matrix user id")
assert(!communication_skill.include?('"agent": "leader"') && !communication_skill.include?('"agentId": "leader"'), "communication skill PROJECT_REQUESTED example must not use role names as trigger identity")
assert(communication_skill.include?("Do not use role names") && communication_skill.include?("default"), "communication skill must reject role/workspace names for trigger identity")
assert(communication_skill.include?("Requester Report Message"), "communication skill must define requester report delivery")
assert(communication_skill.include?("teamharness-project-management") && communication_skill.include?("<project-management requester report markdown>"), "communication skill must defer requester report content to project-management")
assert(communication_skill.include?("Do not use Matrix mention syntax") && communication_skill.include?("descriptive owners"), "communication skill must prevent requester-report display mentions")
assert(normalized(communication_skill).include?("do not describe workspace files as chat attachments") && communication_skill.include?("platform object-storage view"), "communication skill must describe external-channel artifact paths without fake file attachments")
assert(communication_skill.include?("return to `teamharness-project-management`") && communication_skill.include?("mark_requester_report_sent"), "communication skill must leave requester report state updates to project-management")
assert(communication_skill.include?("replyRoute") && communication_skill.include?("targetSession"), "communication skill must show requester report delivery payload")
assert(communication_skill.include?("manual Project Work handoff"), "communication skill self-trigger must cover manual Project Work")
assert(roomflow_skill.include?("roomflow describe_room"), "roomflow skill must document room description")
assert(roomflow_skill.include?("roomflow create_task_room"), "roomflow skill must document task-room creation")
assert(roomflow_skill.include?("TASK：<projectId>"), "roomflow skill must document project-id task-room name normalization")
assert(normalized(roomflow_skill).include?("Different projects from the same DingTalk group or same person still get different task rooms"), "roomflow skill must document project-scoped task-room reuse")
assert(coordination_skill.include?("Choose Loop"), "coordination skill must retain Loop mode")
assert(coordination_skill.include?("Do not pre-expand repeated Loop rounds"), "coordination skill must avoid flattening Loop into a large DAG")
assert(project_skill.include?("ordinary direct replies"), "project skill must exclude ordinary direct replies")
assert(project_skill.include?("meta.json"), "project skill must use CoPaw meta.json state")
assert(project_skill.include?("resolve_project"), "project skill must document project context resume")
assert(project_skill.include?("accept_task_result"), "project skill must document explicit task result acceptance")
assert(project_skill.include?("trusted Leader") && project_skill.include?('"accepted": true') && project_skill.include?("task.submission_id from resolve_project"), "project skill must document trusted fenced acceptance")
assert(project_skill.include?("same `submissionId` and `accepted` decision"), "require fenced acceptance retries")
assert(project_skill.include?("standalone MCP") && project_skill.include?("Native CoPaw `projectflow`") && project_skill.include?("does not invent a\n`requester_report`") && project_skill.include?("permission to omit the report"), "project skill must preserve requester reporting across runtime projections")
assert(!project_skill.include?("check_active_tasks"), "project skill must not document cancelled hook recovery checks")
assert(!project_skill.include?("Hook Recovery Checks"), "project skill must not expose cancelled hook recovery checks")
assert(project_skill.include?("mark_requester_report_sent"), "project skill must document requester report clearing")
assert(project_skill.include?("plan_loop"), "project skill must document Loop planning")
assert(project_skill.include?("ready_loop_nodes"), "project skill must document Loop ready-node resolution")
assert(project_skill.include?("record_loop_iteration"), "project skill must document Loop iteration recording")
assert(project_skill.include?("`teamharness-roomflow` owns task-room creation"), "project skill must leave room setup details to roomflow")
assert(!project_skill.include?("roomBindingScope: \"sender\""), "project skill must not duplicate roomflow sender binding details")
assert(normalized(project_skill).include?("Do not call `create_project` in the source session"), "Project creation belongs in the Task room")
assert(project_skill.include?("Project Status Reports"), "project skill must include requester status report template")
assert(project_skill.include?("owner or executor cells are descriptive text") && project_skill.include?("Do not prefix them with `@`"), "project report template must avoid display-only Matrix mentions")
assert(normalized(project_skill).include?("Keep intermediate results in the Task room; they do not trigger a Manager report") && project_skill.include?("once at final completion"), "project skill must retain intermediate progress in the task room and deliver the final requester report")
assert(project_skill.include?("publishArtifacts: true") && project_skill.include?("parentEventId"), "project skill must document explicit project artifact publish after requester report")
assert(project_skill.include?("non-Matrix channel") && project_skill.include?("do not claim that a file was attached") && project_skill.include?("platform object-storage view"), "project requester report template must avoid fake external-channel file attachment claims")
assert(project_skill.include?("Task room coordination") && project_skill.include?("do not count as the requester report"), "project skill must not count task-room coordination as requester reporting")
assert(!project_skill.include?("Loop planning, pause/resume/complete"), "project skill must not mark Loop planning as future")
assert(communication_skill.include?("matrix:!roomid:domain"), "communication skill must support legacy Matrix requester routing")
assert(communication_skill.include?("Matrix DM requester reports") && communication_skill.include?("targetSession"), "communication skill must document Matrix DM reply routes")
assert(communication_skill.include?("requester report") && communication_skill.include?("mandatory"), "communication skill must require requester reports after accepted state changes")
assert(communication_skill.include?("PROJECT_REQUESTED Self Trigger") && communication_skill.include?("matrix_self_trigger"), "communication skill must document PROJECT_REQUESTED trigger result")
assert(communication_skill.include?("same-agent manual Project Work handoff"), "communication skill must own PROJECT_REQUESTED handoff details")
assert(communication_skill.include?("same-agent") && communication_skill.include?("current runtime Matrix user id"), "communication skill must describe self-trigger identity as the runtime Matrix account")
assert(normalized(communication_skill).include?("role names such as `leader`") && communication_skill.include?("workspace names such as"), "communication skill must reject role/workspace names for self-trigger identity")
assert(normalized(communication_skill).include?("recorded requester route is exactly"), "communication skill must own requester route exclusion rules")
assert(task_skill.include?("outputDirectory") && task_skill.include?("`action: submit`"), "Workers must submit from the prepared workspace")

server = manifest.fetch("mcp").fetch("servers").fetch(0)
assert(server.fetch("id") == "teamharness", "MCP server id must be teamharness")
assert(server.fetch("transport") == "stdio", "TeamHarness MCP must use stdio")
assert(
  server.fetch("tools") == %w[health message roomflow filesync artifact projectflow task],
  "unexpected MCP tools: #{server.fetch("tools").inspect}"
)

assert(!manifest.key?("hooks"), "TeamHarness v0.1 must not define runtime-neutral top-level hooks")

adapters = manifest.fetch("adapters", []).to_h { |adapter| [adapter.fetch("id"), adapter.fetch("path")] }
assert(adapters.empty?, "unexpected adapters: #{adapters.inspect}")

plugin_files = Dir.glob((plugin_root / "**/*").to_s, File::FNM_DOTMATCH)
  .map { |path| Pathname.new(path) }
  .select(&:file?)
  .reject { |path| path.to_s.start_with?((plugin_root / "remote").to_s + "/") }
  .reject { |path| path.extname == ".pyc" || path.to_s.include?("/.ruff_cache/") }

combined = plugin_files.map { |path| read(path) }.join("\n")
assert(!combined.match?(%r{/api/agentteam(?:/|\b)}), "forbidden legacy API path /api/agentteam")
[
  "AGENTTEAM_",
  "teamharness_periodic_sync",
  "AGENTTEAM_SYNC_INTERVAL_SECONDS",
  "agentteam-qwenpaw",
  "project.json",
  "task.json"
].each do |needle|
  assert(!combined.include?(needle), "forbidden legacy/runtime ownership marker #{needle.inspect}")
end

puts "ok: teamharness contracts"

# The two shipped bundle trees must stay byte-identical for team skills.
def tree_files(root)
  Dir.glob((root / "**/*").to_s)
     .select { |path| File.file?(path) }
     .map { |path| Pathname.new(path).relative_path_from(root).to_s }
     .sort
end

team_tree = repo_root / "plugins/teamharness/skills/team"
agentteams_tree = repo_root / "plugins/agentteams-teamharness/skills/team"
left = tree_files(team_tree)
right = tree_files(agentteams_tree)
assert(left == right, "team skill trees diverge: #{(left - right).inspect} / #{(right - left).inspect}")
left.each do |rel|
  assert(read(team_tree / rel) == read(agentteams_tree / rel), "team skill twin differs: #{rel}")
end
