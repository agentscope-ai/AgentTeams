#!/usr/bin/env ruby
# frozen_string_literal: true

require "pathname"
require "yaml"

repo_root = Pathname.new(__dir__).join("../../..").expand_path
plugin_root = repo_root / "plugins/teamharness"
manifest_path = plugin_root / "plugin.yaml"
boundary_doc = repo_root / "docs/design/teamharness/boundary-and-contracts.md"
coordination_doc = repo_root / "docs/design/task-api-coordination.md"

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

assert_file(coordination_doc)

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

# Check the public documentation against the shipped tools and Controller routes.
coordination = read(coordination_doc)
http = read(repo_root / "agentteams-controller/internal/server/http.go")
actions = read(plugin_root / "mcp/common/task_cli.py")
%w[create plan begin submit accept reject amend rework complete persist cancel].each do |action|
  assert(coordination.include?("`#{action}`"), "missing Task operation #{action} in coordination guide")
  assert(actions.match?(/^\s*"#{action}"\s*:/), "unknown Task operation #{action}")
end
%w[task_assigned task_submitted main_task_ready main_task_completed].each do |event|
  assert(coordination.include?("`#{event}`"), "missing coordination receipt #{event}")
end
%w[docs docs/zh-cn].each do |root|
  boundary = read(repo_root / root / "design/teamharness/boundary-and-contracts.md")
  manifest.fetch("skills").values.flatten.each do |skill|
    assert(boundary.include?("`#{skill.fetch('id')}`"), "missing skill in #{root}: #{skill.fetch('id')}")
  end
  tools = manifest.fetch("mcp").fetch("servers").first.fetch("tools")
  assert(boundary.scan(/^- `([a-z_]+)`$/).flatten.sort == tools.sort, "MCP tool list differs from manifest in #{root}")
  guide = read(repo_root / root / "usage/task-api.md")
  %w[tasks tasks/{id} tasks/{id}/files tasks/{id}/traces teams/{name}/attention].each do |path|
    route = "GET /api/v1/#{path}"
    assert(guide.include?(route) && http.include?(%Q("#{route}")), "missing or unsupported route in #{root}: #{route}")
  end
  [guide, boundary, coordination].each do |page|
    assert(!page.match?(%r{\b(?:taskflow|projectflow)\b|/api/v1/projects\b}i), "retired execution protocol in #{root}")
  end
end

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
assert(normalized(leader_prompt).include?("without creating a Task or assignment"), "leader prompt must avoid durable state for direct replies")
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
    "gateway-management" => %w[manager],
    "nmh-interrogation" => %w[manager]
  },
  "agent" => {
    "task-diagnosis" => %w[leader manager],
    "mcporter" => %w[leader worker manager remote-member],
    "find-skills" => %w[leader worker manager remote-member],
    "nmh-decision-questions" => %w[leader worker remote-member]
  },
  "team" => {
    "communication" => %w[leader worker manager remote-member],
    "repository-changes" => %w[leader worker remote-member],
    "file-sharing" => %w[leader worker manager remote-member],
    "roomflow" => %w[leader],
    "team-coordination" => %w[leader],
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
[team_prompt, leader_prompt, worker_prompt, remote_prompt, manager_prompt, task_skill].each do |content|
  assert(!content.match?(/\b(?:projectflow|taskflow|task-execution|task-delegation|ack_task|submit_task|delegate_task|start_task|start_project|create_quick_project)\b/i),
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
assert(communication_skill.include?("Do not use Matrix mention syntax") && communication_skill.include?("descriptive owners"), "communication skill must prevent requester-report display mentions")
assert(normalized(communication_skill).include?("do not describe workspace files as chat attachments") && communication_skill.include?("platform object-storage view"), "communication skill must describe external-channel artifact paths without fake file attachments")
assert(communication_skill.include?("replyRoute") && communication_skill.include?("targetSession"), "communication skill must show requester report delivery payload")
assert(roomflow_skill.include?("roomflow describe_room"), "roomflow skill must document room description")
assert(roomflow_skill.include?("roomflow create_task_room"), "roomflow skill must document task-room creation")
assert(roomflow_skill.include?("TASK：<taskId>"), "roomflow skill must document project-id task-room name normalization")
assert(normalized(roomflow_skill).include?("Different tasks from the same DingTalk group or same person still get different task rooms"), "roomflow skill must document project-scoped task-room reuse")
assert(coordination_skill.include?("Use Persist"), "coordination skill must retain Loop mode")
assert(coordination_skill.include?("Do not pre-expand repeated rounds"), "coordination skill must avoid flattening Loop into a large DAG")
assert(communication_skill.include?("matrix:!roomid:domain"), "communication skill must support legacy Matrix requester routing")
assert(communication_skill.include?("Matrix DM requester reports") && communication_skill.include?("targetSession"), "communication skill must document Matrix DM reply routes")
assert(communication_skill.include?("requester report") && communication_skill.include?("mandatory"), "communication skill must require requester reports after accepted state changes")
assert(normalized(communication_skill).include?("recorded requester route is exactly"), "communication skill must own requester route exclusion rules")
assert(task_skill.include?("outputDirectory") && task_skill.include?("`action: submit`"), "Workers must submit from the prepared workspace")

server = manifest.fetch("mcp").fetch("servers").fetch(0)
assert(server.fetch("id") == "teamharness", "MCP server id must be teamharness")
assert(server.fetch("transport") == "stdio", "TeamHarness MCP must use stdio")
assert(
  server.fetch("tools") == %w[health message roomflow filesync artifact task],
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
