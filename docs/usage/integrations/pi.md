# Pi Harness members

Pi is an opt-in runtime, packaged independently in
[agentteams-harness-pi](https://github.com/agentteams-group/agentteams-harness-pi).
The image carries the Pi coding agent (`@earendil-works/pi-coding-agent`,
pinned `PI_VERSION`) behind the TeamHarness RPC bridge: the Controller
projects the same member `runtime.yaml` contract used by the other shared
Harnesses, and the bridge runs one Pi RPC room process per Matrix room.

Select `runtime: pi`; you do not need to provide an image. The Controller
defaults to `AGENTTEAMS_PI_WORKER_IMAGE`
(`agentteams/agentteams-harness-pi:latest` unless overridden); Helm sets it
with `worker.defaultImage.pi.repository` / `worker.defaultImage.pi.tag`.
`spec.image` overrides the image for a single Worker.

```yaml
apiVersion: agentteams.io/v1beta1
kind: Worker
metadata:
  name: pi-dev
spec:
  runtime: pi
  model: qwen3.6-27b-fp8
```

A Pi Team Leader is a Worker with `role: team_leader` in the projected member
config, exactly like the other shared Harnesses; the runtime decides what it
is from that role contract, not from a separate image.

## Model route

The bridge is gateway-native. At boot the entrypoint writes the Pi
`models.json` for the TeamHarness provider against the Controller-projected
gateway (`AGENTTEAMS_AI_GATEWAY_URL`, credential from the worker gateway key),
and reads `TEAMHARNESS_RUNTIME_CONFIG` per turn for model changes. The route
must speak the OpenAI chat-completions API; any model the gateway exposes to
the team gateway key works.

## Package management

Embedded stacks expose the Controller-side proxy
`GET|POST /api/v1/workers/{name}/packages{,/{install,remove,update,enable,disable}}`
to admins and managers. The proxy forwards to the worker bridge
`/v1/packages` surface, which runs `pi install|remove|update` against the
worker's own agent dir. `enable`/`disable` have no Pi CLI verb: they rewrite
the package declaration in the personal `settings.json` (installed files stay
on disk = present but not loaded) and take effect at room-process restart.

## Sessions and restart recovery

Room processes keep Pi JSONL session files in the worker agent dir and resume
them by `--session-id`. The entrypoint mirrors `.pi-sessions/` from the
worker's object-storage prefix at boot, so a recreated Worker container
continues the same rooms with the same sessions.

## Scope and limits

- Matrix E2EE is rejected at startup (the Pi bridge is plain Matrix); unset
  `AGENTTEAMS_MATRIX_E2EE` or choose another runtime.
- AgentSpec packages and DingTalk transport are not part of this runtime; use
  the shared Harness entrypoints for those integrations.
- Approval policy, Task protocol and the file plane are the shared member
  contract, not Pi-specific behavior.
- The adapter repository owns supported controls, sandbox configuration,
  current limitations and acceptance evidence.
