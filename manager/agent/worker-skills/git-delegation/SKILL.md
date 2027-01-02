---
name: git-delegation
description: "Use when you need to request a scoped Git checkout or commit and push for your assigned task."
assign_when: You need Git delegation for a task repository and branch.
---

# Git Delegation

Use this workflow only for the repository and branch approved for your task. If your assignment requires GitHub MCP for publishing, follow `github-operations`. Never request credentials.

## Request a checkout

Replace `<MANAGER_MXID>` with Teami's actual Matrix ID from your coordination context. Send the task ID and `git-request:` followed by one JSON object. Use the exact repository path under your task's workspace, including the repository name without `.git`, even for a clone.

```text
<MANAGER_MXID> task-20260225 git-request:
{
  "workspace": "/root/agentteams-fs/shared/tasks/task-20260225/workspace/repo",
  "operations": [
    "git clone https://github.com/org/repo.git",
    "git checkout -b feature/auth"
  ],
  "context": "Start the authentication task"
}
```

You can request `git clone <approved-url>` first to get the approved base. Request `git checkout -b <task-branch>` for a new branch or `git checkout <task-branch>` for an existing one. Keep optional `context` descriptive. Never include shell commands, extra flags, configuration changes or other Git operations.

## Sync and edit

Wait for `git-result:` before editing. Run `agentteams-sync` and check for a `.processing` marker in your task directory. Wait while the marker exists. Edit and test your files in the shared repository directory. Your checkout has no shared `.git` metadata. Never add a `.git` file or directory.

Sync your changes before requesting a commit. For the example above, run

```bash
mc mirror /root/agentteams-fs/shared/tasks/task-20260225/workspace/repo/ \
  "${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/task-20260225/workspace/repo/" --overwrite
```

## Request a commit and push

Check that only intended changes are present. Use only the following operations on your task branch. Never request a force push or a push to a protected branch.

```text
<MANAGER_MXID> task-20260225 git-request:
{
  "workspace": "/root/agentteams-fs/shared/tasks/task-20260225/workspace/repo",
  "operations": [
    "git add .",
    "git commit -m \"feat: implement authentication\"",
    "git push origin feature/auth"
  ],
  "context": "Publish the tested changes"
}
```

Wait for the reply without sending duplicate requests. On `git-result:`, sync, verify the outcome and report completion. On `git-failed:`, resolve the reported issue or ask for clarification before retrying.
