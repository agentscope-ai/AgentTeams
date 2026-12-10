# Worker autonomous checks

OpenClaw, QwenPaw, Codex, Hermes, Claude Code and DeepSeek Harness can
periodically call their configured model to inspect pending work. Autonomous
checks consume model tokens. Ordinary Workers start with checks disabled.

In Dashboard, open an agent and use **自主巡检**. Only the Manager or a
platform administrator can change this setting. A managed Harness reports
availability after it is ready and has a configured model route. Upgrade the
Harness image when the Dashboard indicates the capability is unavailable.

You can also set the switch with:

```bash
agt update worker --name alice --autonomous-checks-enabled=true
agt update worker --name alice --autonomous-checks-enabled=false
```

Worker API requests and responses use `autonomousChecksEnabled`. The older
`llmHeartbeatEnabled` API field and CLI flag remain compatible. An omitted
setting preserves the previous value. An explicit `false` disables checks.

An enabled standalone Worker uses a 30-minute interval. A Team Leader
inherits the team's existing interval unless you override the switch on the
agent. The Dashboard's team settings edit the Leader interval. Clearing
that interval disables inherited checks. If a team already has an interval,
its Leader starts checking when you upgrade to a compatible Harness.

A change takes effect after the running Harness refreshes its configuration.
The shared Harness checker skips a check when a native turn is active and
starts a new interval after a restart. It reads task state with the agent's
existing permissions and sends the model only task IDs and state. Confirmed
alerts appear in runtime events. The check runs independently of Matrix
conversations and does not mutate task state.

OpenClaw uses its native heartbeat set by Controller. An explicit disable
projects `agents.defaults.heartbeat.every: "0m"`. Health reports, Matrix
connectivity and independent schedules such as Memory Dreaming continue when
autonomous checks are disabled.

## Creating Workers with fewer model turns

The bundled worker-management skill uses one `agt create worker` call with a
bounded readiness wait. The CLI polls in code. For an existing Worker, use
`agt worker wait-ready --name alice --timeout 45s -o json`. A timeout leaves the
Worker intact. Model conversation probes are a separate verification step.
