# Qwen Code external worker bridge

Runs a local [Qwen Code](https://github.com/QwenLM/qwen-code) CLI as an
**AgentTeams external worker** instead of adding a new managed runtime
(the approach deferred in #1357). It is a local bridge only: no controller
runtime enum, image, CRD, installer or release change is introduced.

## What it does

1. Reads the binding returned by an external-agent join-code exchange
   (`bindingToken` + worker Matrix account). The binding must have
   `agent.role = "worker"`.
2. Accepts Matrix room invites for the external worker account (needed for
   Leader task-room dispatch).
3. Polls tasks assigned to the worker, claims them, runs Qwen Code in
   headless mode inside the local workspace, and submits the result.
4. Renews the claim lease while Qwen Code runs.

The bridge uses only the public external-worker task endpoints
(`/api/v1/tasks?...`, `claim`, `progress`, `renew`, `submit`) and the
worker's Matrix access token. It does not need object-storage credentials,
a controller-projected runtime config, or any managed-worker secret.

## Prerequisites

- Qwen Code CLI installed and configured for headless use
  (`qwen --version`, `qwen -p ...` works).
- A bound AgentTeams external worker with `role=worker` and its
  `binding.json` from the join-code exchange.
- A reachable AgentTeams Controller API and Matrix homeserver.

## Usage

```sh
python3 qwen-code/external_worker.py \
  --binding /path/to/binding.json \
  --api-base http://<controller>:<port> \
  --matrix-url http://<matrix>:<port> \
  --workspace /path/to/workspace \
  --qwen-bin qwen \
  --approval-mode yolo
```

Run once (useful for tests or cron):

```sh
python3 qwen-code/external_worker.py --binding ... --workspace ... --once
```

Options:

| Option | Meaning |
|---|---|
| `--binding` | binding JSON written by the join-code exchange (required) |
| `--api-base` | AgentTeams controller API base (env `AGENTTEAMS_API_BASE`) |
| `--matrix-url` | Matrix homeserver override (env `AGENTTEAMS_MATRIX_URL`) |
| `--workspace` | working directory for Qwen Code (env `AGENTTEAMS_WORKER_WORKSPACE`) |
| `--qwen-bin` | Qwen Code executable (env `QWEN_CODE_BIN`, default `qwen`) |
| `--approval-mode` | Qwen Code `--approval-mode` value (env `QWEN_CODE_APPROVAL_MODE`, default `yolo`; pass `""` to omit) |
| `--qwen-arg` | extra Qwen Code argument; repeatable |
| `--timeout` | per-task Qwen Code timeout in seconds |
| `--poll-seconds` | polling interval in seconds |
| `--claim-ttl` | task lease TTL in seconds (default 3600) |
| `--once` | run one poll cycle and exit |
| `--no-matrix` | skip Matrix invite polling |

The join-code binding may advertise a Matrix URL that is only reachable from
the controller side; pass `--matrix-url` with an address reachable from the
machine running this bridge.

## Boundaries

- **Worker role only**: the bridge refuses an `assistant` binding. The
  external worker is team-owned, can claim/start/progress/submit its assigned
  tasks, and cannot review, accept, cancel, reassign, or manage members.
- **No approval bypass beyond Qwen Code's own mode**: the default
  `--approval-mode yolo` lets Qwen Code run shell/file tools without asking
  in headless mode. Run the bridge in a dedicated workspace and review the
  Qwen Code version/config you install. Pass `--approval-mode` explicitly to
  change this.
- **Local state only**: task result text is submitted to AgentTeams; the
  worker workspace remains local. No object-storage/controller credentials
  are read or stored.
- **Leader acceptance remains manual** unless the existing AgentTeams flow
  does it: the bridge submits; review/accept/complete stay with the Leader.
- **Polling scope**: `status=assigned` tasks are claimed and run, and
  `status=in_progress` tasks assigned to this worker are resumed after a
  bridge crash. Claim remains authoritative: a lease held by another worker
  returns 409 and is skipped. Terminal or other-assignee tasks are ignored.
- **One task at a time / single instance**: after claiming, the bridge runs
  Qwen Code to completion before polling the next task. A binding-level file
  lock (`<binding>.lock`) prevents two bridge processes from consuming the
  same binding; the kernel releases it after a crash.
- **Recovery semantics**: a task is re-run from its prompt if the bridge dies
  while it is `in_progress`; tasks already submitted are no longer selected.

## Tests

```sh
python3 -m unittest discover -s qwen-code/tests -p 'test_external_worker.py' -v
```

The tests use a local fake AgentTeams/Matrix server and a fake `qwen`
executable; they cover claim → run → submit (success and failure), Matrix
invite acceptance, worker-role enforcement and binding expiry.
