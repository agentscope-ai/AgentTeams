"""Read a Worker request on stdin. Supply scope only from your trusted task assignment."""
import json
from pathlib import Path
import re
import shlex
import subprocess
import sys


def require(condition, message):
    if not condition:
        raise ValueError(message)


def git(*args, cwd):
    return subprocess.run(
        ["git", "-c", "core.hooksPath=/dev/null", "-c", "submodule.recurse=false", *args],
        cwd=cwd, check=True, stdin=subprocess.DEVNULL, capture_output=True, text=True,
    ).stdout.strip()


def delegate(task, remote, base, branch, request):
    require(re.fullmatch(r"task-[A-Za-z0-9_-]+", task), "Invalid task ID")
    require(re.fullmatch(r"(?:https://|ssh://|git@|/root/git-repos/)[A-Za-z0-9_./:@-]+", remote)
            and ".." not in remote, "Invalid task remote")
    repo = Path(remote).name.removesuffix(".git")
    require(re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*", repo), "Invalid repository name")
    for ref in (base, branch):
        require(re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_./-]*", ref), "Invalid task ref")
        git("check-ref-format", "--branch", ref, cwd="/")
    require(branch not in ("main", "master"), "Use a task branch")

    workspace = Path("/root/agentteams-fs/shared/tasks") / task / "workspace" / repo
    require(request.get("workspace") == str(workspace) and workspace.resolve() == workspace,
            "Use the exact task repository path without symlinks")
    require(not (workspace / ".git").exists() and not (workspace / ".git").is_symlink(),
            "Shared Git metadata is not allowed")

    # Validate the complete batch before touching the remote or workspace.
    operations = request.get("operations")
    require(isinstance(operations, list) and operations, "Missing operations")
    allowed = [["git", "checkout", "-b", branch], ["git", "checkout", branch],
               ["git", "add", "."], ["git", "push", "origin", branch]]
    commands = []
    for op in operations:
        require(isinstance(op, str) and "\n" not in op, "Expected one operation per line")
        args = shlex.split(op)
        require(args in allowed or (not commands and args == ["git", "clone", remote])
                or (len(args) == 4 and args[:3] == ["git", "commit", "-m"] and args[3].strip()),
                "Operation outside the task scope")
        commands.append(args[1:])

    # Keep the config, hooks, index and refs outside Worker-writable storage.
    private = Path("/data/delegated-git") / task / repo
    if commands[0][0] == "clone":
        require(not workspace.exists() and not private.exists(), "Task checkout already exists")
        private.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        git("clone", "--no-checkout", "--branch", base, "--", remote, str(private), cwd="/")
        workspace.mkdir(parents=True)
        commands[0] = ["checkout", base, "--"]
    require((private / ".git").is_dir() and workspace.is_dir(), "Clone the task repository first")

    def run(*args):
        return git("--git-dir", str(private / ".git"), "--work-tree", str(workspace), *args, cwd=private)

    require(run("remote", "get-url", "--all", "origin") == remote
            and run("remote", "get-url", "--push", "--all", "origin") == remote,
            "Task remote mismatch")
    for args in commands:
        if args[0] != "checkout":
            require(run("branch", "--show-current") == branch, "Task branch mismatch")
        if args[0] == "push":
            run("push", "--no-follow-tags", "--recurse-submodules=no", "origin", f"HEAD:refs/heads/{branch}")
        else:
            run(*args)
    print("Completed delegated Git operations", run("rev-parse", "--short", "HEAD"))


if __name__ == "__main__":
    try:
        request = json.load(sys.stdin)
        require(len(sys.argv) == 5 and isinstance(request, dict), "Expected task, remote, base, branch and JSON request")
        delegate(*sys.argv[1:], request)
    except (ValueError, OSError, RuntimeError) as error:
        sys.exit(str(error))
    except subprocess.CalledProcessError:
        sys.exit("Git operation failed. Verify the task scope and repository state.")
