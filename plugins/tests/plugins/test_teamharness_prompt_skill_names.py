"""Guard TeamHarness skill references against the names the SDK registers.

AgentScope indexes a loaded skill by the ``name`` in its SKILL.md front matter
and the Skill viewer looks that key up exactly. The TeamHarness packaging keeps
that front matter while exposing the skill directory under the short skill id,
so a prompt that tells a model to load a short id such as ``task-management``
resolves to ``SkillNotFoundError`` even though the skill is enabled (#1961).

The prompts and skills must therefore reference team skills by the registered
front-matter name (``teamharness-...``) whenever that name differs from the id.
"""

from __future__ import annotations

import re
from pathlib import Path

import pytest

yaml = pytest.importorskip("yaml")

REPO_ROOT = Path(__file__).resolve().parents[3]
TEAMHARNESS_ROOT = REPO_ROOT / "plugins" / "teamharness"
MANIFEST_PATH = TEAMHARNESS_ROOT / "plugin.yaml"
BACKTICKED_TOKEN = re.compile(r"`([a-z0-9][a-z0-9-]*)`")
FRONT_MATTER_NAME = re.compile(r"^name:\s*(\S+)\s*$", re.MULTILINE)
PREFIX = "teamharness-"


def _registered_skill_names() -> dict[str, str]:
    """Map every manifest skill id to the front-matter name it registers."""
    manifest = yaml.safe_load(MANIFEST_PATH.read_text(encoding="utf-8"))
    names: dict[str, str] = {}
    for entries in manifest["skills"].values():
        for entry in entries:
            skill_md = TEAMHARNESS_ROOT / entry["path"] / "SKILL.md"
            match = FRONT_MATTER_NAME.search(skill_md.read_text(encoding="utf-8"))
            assert match, f"{skill_md} has no front-matter name"
            names[entry["id"]] = match.group(1)
    return names


def _instruction_files() -> list[Path]:
    files = sorted((TEAMHARNESS_ROOT / "prompts").rglob("*.md"))
    files += sorted((TEAMHARNESS_ROOT / "skills").rglob("*.md"))
    return files


def _token_usages(skills: dict[str, str]) -> list[tuple[Path, int, str]]:
    """Return ``(file, line number, backticked token)`` for skill-like tokens."""
    known = set(skills) | set(skills.values())
    usages: list[tuple[Path, int, str]] = []
    for path in _instruction_files():
        for lineno, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
            for match in BACKTICKED_TOKEN.finditer(line):
                token = match.group(1)
                if token in known or token.startswith(PREFIX):
                    usages.append((path, lineno, token))
    return usages


def test_instruction_files_use_registered_skill_names() -> None:
    skills = _registered_skill_names()
    stale: list[str] = []
    for path, lineno, token in _token_usages(skills):
        if token in skills and skills[token] != token:
            stale.append(
                f"{path.relative_to(REPO_ROOT)}:{lineno}: `{token}` is registered as "
                f"`{skills[token]}`"
            )
    assert not stale, (
        "TeamHarness guidance must load skills by their registered front-matter name; "
        "short ids resolve to SkillNotFoundError:\n" + "\n".join(stale)
    )


def test_teamharness_prefixed_references_resolve() -> None:
    skills = _registered_skill_names()
    registered = set(skills.values())
    unresolved = [
        f"{path.relative_to(REPO_ROOT)}:{lineno}: `{token}`"
        for path, lineno, token in _token_usages(skills)
        if token.startswith(PREFIX) and token not in registered
    ]
    assert not unresolved, (
        "TeamHarness guidance references skill names that no SKILL.md registers:\n"
        + "\n".join(unresolved)
    )