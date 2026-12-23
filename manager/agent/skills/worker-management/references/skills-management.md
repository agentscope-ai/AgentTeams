# Worker Skills

Run `agt skill install` in your Manager runtime for one named Worker. You install into `agents/<worker>/skills/<skill>/` in Worker storage. This is the common source for every standard Harness of that Worker. Each Harness syncs from there and loads the Skill in its native way. When switching Harnesses, keep the same source and assignment. Do not target a native directory, repeat the installation per Harness or use a deployment-wide directory.

Choose exactly one source.

```bash
# A single Skill ZIP from a chat attachment, download or squad role
agt skill install --worker NAME -f FILE.zip

# An existing shared catalog Skill or a locally available Worker Skill
agt skill install --worker NAME --name SKILL
```

For an attachment use the actual FileContent path. For a squad use each complete role ZIP, including scripts and references. Prefer the configured HOME for storage access. Do not execute a host installer such as `install.py`, manually copy storage files or bind an unverified name. Use `--replace` only for an explicitly requested ZIP replacement. Explicit assignments do not require `assign_when`.

## Keep the scopes separate

- Use `agt skill list` to inspect visible catalog entries. You cannot infer local installation or loading from this list.
- Use `agt skill publish` only for an explicit deployment-wide catalog request. You still need a separate assignment for a Worker.
- With `agt create worker --skills` you select existing names at creation. With `agt update worker --skills` you replace the entire desired list. Neither accepts a ZIP. Never use a list replacement to add one Skill.
- Use market import only for your own runtime when explicitly requested. Never ask a Worker to install a missing assignment itself.

Do not publish a private ZIP to resolve a failed installation. If a team-only publication is required and unavailable, report the scope limitation.

Check the receipt for the expected Worker, Skill and assignment. A nonzero exit or warnings require investigation. Report the failed stage and do not declare the squad ready. On a pending load, check `agt get workers NAME -o json` for `skills`, `skillWarnings` and `message`. Running, Ready and `runtimeLoad: unconfirmed` do not prove loading. Report only assignment until you verify the runtime can use the Skill.

## Maintenance

For an explicit removal use `bash /opt/agentteams/agent/skills/worker-management/scripts/push-worker-skills.sh --worker NAME --remove-skill SKILL`. For a requested resync of existing assignments use the same script with only `--worker NAME`.
