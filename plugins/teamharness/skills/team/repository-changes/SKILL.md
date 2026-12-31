---
name: teamharness-repository-changes
description: "Use when your assigned Task requires a repository change or branch handoff. Skip this for helper scripts used to produce other deliverables."
---

# Repository changes in your execution Task

Use the execution ID and output directory from your prepared Task. Never
infer access to a repository or permission to publish from the assignment alone.

## Verify the local checkout

Verify the repository, source commit and intended target. Use a dedicated
checkout in your prepared task workspace. Choose or create the branches you
need for each repository. You can switch branches, split changes or continue
a verified commit across tasks. Protect uncommitted changes before switching.
Record the repository path, actual branch, full base and HEAD commit IDs,
change summary and test results using local Git.

## Optional branch reporting

Branch reporting is optional. A missing tool or registration receipt does
not block local edits, commits or delivery. When the reporting tool is
available and sharing is authorized, you can report a supported checkout
from the active execution and refresh the report after changes.

```sh
agt task branch <execution-id> --repo <owner/name> --directory <checkout-name> --base <source-branch> --base-sha <full-sha>
```

Check the returned task, worker, branch and HEAD against local Git. Resolve
any mismatch before relying on the report.

## Share only authorized changes

You share tracked change counts and a dirty flag by
default. Add `--include-diff <relative-file>` only for a reviewed, non-sensitive
change authorized for the team. Keep credentials and unreviewed content private.

For optional live reporting, start the same command with `--watch-for 15m` before
editing. Keep it running alongside your edits, monitor failures, stop it before
handoff and verify a final one-shot report. It refreshes changed observations
every five seconds. Only when the team explicitly permits **all subsequent
edits** to a specific baseline file, add `--watch-diff <relative-file>`.
Never convert one-time review permission into ongoing sharing.

## Hand off a reviewed commit

For local delivery, provide the checkout and exact commit IDs. For handoff
between environments, transfer the commits through an authorized Git bundle
or approved remote. Have the receiver verify the reviewed SHA independently.
Keep publication and merging within the permissions you were given.
