---
name: worker-model-switch
description: Switch a Worker Agent's LLM model via agt CLI. Use when the human admin requests changing a Worker's model.
---

## Switch an existing Worker's model

Before changing a Worker (including a Leader), read the current binding with
`agt get workers NAME -o json`. Preserve the exact requested model ID, including
any version and suffix. Resolve it with `agt gateway models list`. If it is
missing or ambiguous, ask for the intended connection or explicit permission
to add the mapping. Never substitute a similar ID or edit a connection silently.

For each distinct requested connection and alias, run
`agt gateway models verify CONNECTION --model ALIAS` before the first change.
Require a successful generation for the exact binding. On failure, timeout,
or missing proof, stop before changing any Worker. For a batch, check all
requested bindings first. Keep the prior model and connection for each Worker.

If the saved pair differs, use
`agt gateway models bind --worker NAME --provider CONNECTION --model ALIAS`.
The Manager CLI checks the connection on a switch and the Controller checks
the route before saving. Do not bypass a failed check via another update,
raw API, or configuration file. For an unchanged pair, skip the write.

After reconciliation, read back both fields and run
`agt gateway models verify --worker NAME`. Require the matching result with
`status=ok` and `success=true` for each Worker before reporting it usable.
If verification fails, stop further changes. Report which Workers changed,
which remained unchanged and which need recovery. Distinguish a saved but
unverified binding from a failed write. Never report a whole batch as ready
based on one Worker or a successful configuration response.
