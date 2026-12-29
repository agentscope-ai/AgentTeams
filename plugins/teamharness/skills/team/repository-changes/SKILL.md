---
name: teamharness-repository-changes
description: "Use when your assigned Task requires a repository change or branch handoff. Skip this for helper scripts used to produce other deliverables."
---

# Repository changes in your execution Task

Use the execution ID and output directory from your prepared Task. Never
infer access to a repository or permission to publish from the assignment alone.

## Register your checkout

Verify your authorized repository and source commit. Use a dedicated checkout
directly inside your prepared output directory. From the active execution,
register it before edits and refresh after tracked changes and each commit.

```sh
agt task branch <execution-id> --repo <owner/name> --directory <checkout-name> --base <source-branch> --base-sha <full-sha>
```

Check the returned task, worker, branch and HEAD against your assignment. Stop
and report a mismatch.

## Share only authorized changes

You share tracked change counts and a dirty flag by
default. Add `--include-diff <relative-file>` only for a reviewed, non-sensitive
change authorized for the team. Keep credentials and unreviewed content private.

For an editing session, start the same command with `--watch-for 15m` before
editing. Keep it running alongside your edits, monitor failures, stop it before
handoff and verify a final one-shot report. It refreshes changed observations
every five seconds. Only when the team explicitly permits **all subsequent
edits** to a specific baseline file, add `--watch-diff <relative-file>`.
Never convert one-time review permission into ongoing sharing.

## Hand off a reviewed commit

This observation does not transfer commits. For handoff, use the approved Git
remote and have the receiver independently verify the exact reviewed SHA.
If you lack that access, report the block before QA or publication. Never
substitute a workspace archive, chat message or status file for a branch.
