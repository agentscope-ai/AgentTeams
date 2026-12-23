---
name: find-skills
description: Discover and install agent skills from the open ecosystem. Use when you encounter an unfamiliar domain, framework, or workflow that you lack specialized knowledge about, or when your coordinator suggests searching for skills before starting a task.
---

# Find Skills

Use this skill to search the market. Install only when the user explicitly requests a market import into your own runtime. A local import neither assigns a managed Worker skill nor publishes to the deployment catalog.

If you are missing a managed skill, stop here. Report the affected Worker, skill name and error to your Leader or Manager. If you are the Manager, follow the Worker Skills guide in worker-management instead.

## Registry Skill Trust

Worker isolation limits what a third-party skill can affect. It does not make skills from public or private registries safe. A skill can give you instructions or run code with access to the same files, tools, and services you can reach.

Prefer known, trusted publishers. Before installing or enabling any skill, check its source and review its `SKILL.md`, other files, and the commands and scripts it asks you to run. If you cannot review the contents, do not install it. This also applies when the user asks for a skill by name.

## When to Use This Skill

Use this skill when the user:

- Asks "how do I do X" where X might be a common task with an existing skill
- Says "find a skill for X" or "is there a skill for X"
- Says "import xxx skill from market", "install xxx skill from market", or otherwise explicitly asks you to import a skill from the market
- Asks "can you do X" where X is a specialized capability
- Expresses interest in extending agent capabilities
- Wants to search for tools, templates, or workflows
- Mentions they wish they had help with a specific domain (design, testing, deployment, etc.)

## What is the Skills CLI?

The Skills CLI (`skills`) is the package manager for the open agent skills ecosystem. Skills are modular packages that extend agent capabilities with specialized knowledge, workflows, and tools.

If a required market tool is missing, report it to your coordinator. Do not install global tooling to repair a missing dependency.

Resolve the script from local skill paths. Do not hardcode container absolute paths in chat or task outputs:

```bash
FIND_SKILLS_SCRIPT=""
for candidate in \
  "./skills/find-skills/scripts/agentteams-find-skill.sh" \
  "./active_skills/find-skills/scripts/agentteams-find-skill.sh" \
  "./find-skills/scripts/agentteams-find-skill.sh"; do
  if [ -x "$candidate" ]; then
    FIND_SKILLS_SCRIPT="$candidate"
    break
  fi
done
test -n "$FIND_SKILLS_SCRIPT" || { echo "find-skills script not found" >&2; exit 1; }
```

**Key commands:**

- `"${FIND_SKILLS_SCRIPT}" find [query]` - Search for relevant skills
- `"${FIND_SKILLS_SCRIPT}" install <skill>` - Import a reviewed market skill into your own runtime on explicit request

**Browse skills at:** https://skills.sh/

## Environment Variables

```bash
SKILLS_API_URL  # Skills registry API endpoint (default: nacos://market.agentteams.io:80/public)
```

Can be configured by admin to point to an enterprise-private registry.

## How to Help Users Find Skills

### Step 1: Understand What They Need

When a user asks for help with something, identify:

1. The domain (e.g., React, testing, design, deployment)
2. The specific task (e.g., writing tests, creating animations, reviewing PRs)
3. Whether this is a common enough task that a skill likely exists

### Step 2: Search for Skills

Run the find command with a relevant query:

```bash
"${FIND_SKILLS_SCRIPT}" find [query]
```

For example:

- User asks "how do I make my React app faster?" → `"${FIND_SKILLS_SCRIPT}" find react performance`
- User asks "can you help me with PR reviews?" → `"${FIND_SKILLS_SCRIPT}" find pr review`
- User asks "I need to create a changelog" → `"${FIND_SKILLS_SCRIPT}" find changelog`

The command will return results like:

```
Install with ./skills/find-skills/scripts/agentteams-find-skill.sh install <skill>

vercel-react-best-practices
└ React and Next.js performance guidance
```

> **Critical**: Always use the exact install command shown in search results.
> Never guess or shorten the package name or command, because that may fail.

### Step 2A: Direct Market Import Requests

If the user already gave you a concrete skill name and asked to import it from the market, you can skip the search, but review the skill before running the install command:

```bash
"${FIND_SKILLS_SCRIPT}" install <skill>
```

For example:

- User says "import remotion-best-practices skill from market" → `"${FIND_SKILLS_SCRIPT}" install remotion-best-practices`
- User says "install github-operations from market" → `"${FIND_SKILLS_SCRIPT}" install github-operations`

If the provided name looks ambiguous or you are not sure about the exact package name, search first and then copy the exact install command from the results.

### Step 3: Present Options to the User

When you find relevant skills, present them to the user with:

1. The skill name and what it does
2. The install command they can run (copy exactly from search results)
3. A link to learn more at skills.sh

Example response:

```
I found a skill that might help! The "remotion-best-practices" skill provides
best practices for Remotion video creation in React.

To install it:
"${FIND_SKILLS_SCRIPT}" install remotion-best-practices
```

### Step 4: Offer to Install

If the user wants to proceed, you can install the skill for them:

```bash
"${FIND_SKILLS_SCRIPT}" install <skill>
```

You install into your own runtime. Do not distribute installed files through file sharing.

## Common Skill Categories

When searching, consider these common categories:

| Category        | Example Queries                          |
| --------------- | ---------------------------------------- |
| Web Development | react, nextjs, typescript, css, tailwind |
| Testing         | testing, jest, playwright, e2e           |
| DevOps          | deploy, docker, kubernetes, ci-cd        |
| Documentation   | docs, readme, changelog, api-docs        |
| Code Quality    | review, lint, refactor, best-practices   |
| Design          | ui, ux, design-system, accessibility     |
| Productivity    | workflow, automation, git                |

## Tips for Effective Searches

1. **Use specific keywords**: "react testing" is better than just "testing"
2. **Try alternative terms**: If "deploy" doesn't work, try "deployment" or "ci-cd"
3. **Check popular sources**: Many skills come from `vercel-labs/agent-skills` or `ComposioHQ/awesome-claude-skills`

## When No Skills Are Found

If no relevant skills exist:

1. Acknowledge that no existing skill was found
2. Offer to help with the task directly using your general capabilities
3. Suggest the user could create their own skill with `skills init`

Example:

```
I searched for skills related to "xyz" but didn't find any matches.
I can still help you with this task directly! Would you like me to proceed?

If this is something you do often, you could create your own skill:
skills init my-xyz-skill
```

## Skill Resources

`agentteams-find-skill.sh` is the resource that belongs to this skill. Resolve it into `FIND_SKILLS_SCRIPT` first so your command does not depend on hidden runtime paths.
