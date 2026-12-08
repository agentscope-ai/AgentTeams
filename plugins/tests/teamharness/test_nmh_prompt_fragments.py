# -*- coding: utf-8 -*-
"""NMH prompt fragment delivery (branch feat/nmh-prompt-fragment).

Verifies that the NMH fragments are loadable by the existing TeamHarness
mechanisms and carry the 04-NMH semantic anchors, item by item. Pure
standard library: runs under the directory pytest suite or standalone:

    python3 plugins/tests/teamharness/test_nmh_prompt_fragments.py
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

TESTS_DIR = Path(__file__).resolve().parent          # plugins/tests/teamharness
PLUGINS_DIR = TESTS_DIR.parents[1]                   # plugins
TH = PLUGINS_DIR / "teamharness"

WORKER_FRAGMENT = TH / "prompts" / "agent" / "nmh-decision-questions.md"
MANAGER_FRAGMENT = TH / "prompts" / "manager" / "nmh-interrogation.md"
AGENT_SKILL = TH / "skills" / "agent" / "nmh-decision-questions" / "SKILL.md"
MANAGER_SKILL = TH / "skills" / "manager" / "nmh-interrogation" / "SKILL.md"
PLUGIN_YAMLS = [
    PLUGINS_DIR / "teamharness" / "plugin.yaml",
    PLUGINS_DIR / "agentteams-teamharness" / "plugin.yaml",
]


def _read(path: Path) -> str:
    assert path.is_file(), f"missing file: {path}"
    return path.read_text(encoding="utf-8")


def _skill_parts(skill: Path) -> tuple[dict, str]:
    """Split frontmatter (flat key: value) from body. Stdlib only."""
    text = _read(skill)
    m = re.match(r"^---\n(.*?)\n---\n", text, re.DOTALL)
    assert m, f"{skill} must start with YAML frontmatter"
    fm: dict[str, str] = {}
    for line in m.group(1).splitlines():
        key, _, value = line.partition(":")
        fm[key.strip()] = value.strip().strip('"')
    return fm, text[m.end():]


def _parse_skill_entries(yaml_text: str) -> dict[str, dict]:
    entries: dict[str, dict] = {}
    for m in re.finditer(r"- id: ([\w-]+)\n\s+path: (\S+)\n\s+roles: \[(.*?)\]", yaml_text):
        entries[m.group(1)] = {
            "path": m.group(2),
            "roles": [r.strip() for r in m.group(3).split(",") if r.strip()],
        }
    return entries


def _citations(text: str) -> set[str]:
    # Citations appear as "04-NMH §n" and as lists "(04-NMH §n, §m)" —
    # collect every §n on any line that names 04-NMH.
    cites: set[str] = set()
    for line in text.splitlines():
        if "04-NMH" in line:
            for n in re.findall(r"§(\d+)", line):
                cites.add(f"04-NMH §{n}")
    return cites


def test_fragment_files_exist():
    for path in (WORKER_FRAGMENT, MANAGER_FRAGMENT):
        text = _read(path)
        assert text.startswith("# "), f"{path} must start with a markdown title"
        assert len(text) > 1000, f"{path} looks too small to be the fragment"


def test_worker_fragment_semantic_anchors():
    text = _read(WORKER_FRAGMENT).lower()
    anchors = [
        "one question at a time",          # 04-NMH §4 discipline
        "[d{n}]",                          # decision point marker (question shape)
        "options", "recommendation", "impact", "deadline",  # 04-NMH §4/§8.2 shape
        "decision:",                       # human-identity DECISION answer line
        "do not paraphrase",               # original words are the record
        "i remember / i know",             # not a source (04-NMH §7)
        "🏳️",                             # waiver / fail-closed
        "escalation",                      # escalation conditions
        "request_attention",               # structured in-task channel
        'kind "decision"',               # decision-type requests carry options
        "goal / acceptance[] / out_of_scope / decision_class",  # §12 spec fields
        "do not start execution before",   # §12: deliverables wait for the lock
        "never assume silently",           # §12: assumptions explicit
    ]
    missing = [a for a in anchors if a not in text]
    assert not missing, f"worker fragment missing anchors: {missing}"


def test_manager_fragment_semantic_anchors():
    text = _read(MANAGER_FRAGMENT).lower()
    anchors = [
        "when in doubt → trigger",         # 04-NMH §1 cost asymmetry
        "exploration mode", "lock mode",   # 04-NMH §2 dual mode
        "decision-tree skeleton",          # §3 phase 1
        "terminology alignment log",       # §3 term disambiguation
        "one question at a time",          # §4 discipline
        "seven-question self-check",       # §5 pre-lock
        "decision:",                       # human-identity DECISION answer line
        "never summarize two human answers",  # 03-DECISIONS §4
        "拆解",                              # §11 decision tree → Leader 拆解派发
        "suspend (not cancel)",            # §9 concurrent NMH
        "append-only",                     # §10 evolution
        "[d{n}-e{k}]",                     # evolution node
        "most conservative option",        # §8.2 timeout fallback
        "never assume silently",           # §12
    ]
    missing = [a for a in anchors if a not in text]
    assert not missing, f"manager fragment missing anchors: {missing}"


def test_traceability_citations():
    for path in (WORKER_FRAGMENT, MANAGER_FRAGMENT, AGENT_SKILL, MANAGER_SKILL):
        cites = _citations(_read(path))
        assert len(cites) >= 5, f"{path} has too few 04-NMH § citations: {sorted(cites)}"
    worker_cites = _citations(_read(WORKER_FRAGMENT))
    assert {"04-NMH §1", "04-NMH §4", "04-NMH §7", "04-NMH §8", "04-NMH §12"} <= worker_cites
    manager_cites = _citations(_read(MANAGER_FRAGMENT))
    assert {"04-NMH §1", "04-NMH §2", "04-NMH §5", "04-NMH §7", "04-NMH §10", "04-NMH §11"} <= manager_cites


def test_skill_frontmatter_and_body_matches_fragment():
    fm, body = _skill_parts(AGENT_SKILL)
    assert fm.get("name") == "nmh-decision-questions", fm
    assert "04-NMH" in fm.get("description", "")
    assert body == _read(WORKER_FRAGMENT), "agent SKILL.md body must equal the prompt fragment"
    fm, body = _skill_parts(MANAGER_SKILL)
    assert fm.get("name") == "nmh-interrogation", fm
    assert "04-NMH" in fm.get("description", "")
    assert body == _read(MANAGER_FRAGMENT), "manager SKILL.md body must equal the prompt fragment"


def test_plugin_yaml_registration_and_sync():
    # The two tracked manifests are distinct plugins (teamharness vs
    # agentteams-teamharness) and were never byte-identical; the NMH
    # registration must be consistent across both.
    parsed = [_parse_skill_entries(_read(y)) for y in PLUGIN_YAMLS]
    for sid in ("nmh-decision-questions", "nmh-interrogation"):
        assert parsed[0].get(sid) == parsed[1].get(sid), (
            f"NMH registration diverges between plugin.yaml copies for {sid}: "
            f"{parsed[0].get(sid)} vs {parsed[1].get(sid)}"
        )
    entries = parsed[0]
    worker_skill = entries.get("nmh-decision-questions")
    assert worker_skill, "nmh-decision-questions not registered in plugin.yaml"
    assert worker_skill["path"] == "skills/agent/nmh-decision-questions"
    for role in ("leader", "worker", "remote-member"):
        assert role in worker_skill["roles"], worker_skill
    manager_skill = entries.get("nmh-interrogation")
    assert manager_skill, "nmh-interrogation not registered in plugin.yaml"
    assert manager_skill["path"] == "skills/manager/nmh-interrogation"
    assert manager_skill["roles"] == ["manager"], manager_skill
    # Loadability through the declarative manifest (prepare-skills.js selects
    # manifest entries per role and materializes the path directory): each
    # registered NMH skill must have an existing directory with SKILL.md.
    for sid in ("nmh-decision-questions", "nmh-interrogation"):
        skill_md = TH / entries[sid]["path"] / "SKILL.md"
        assert skill_md.is_file(), f"manifest path has no SKILL.md: {skill_md}"


def test_package_includes_cover_fragments():
    text = _read(PLUGIN_YAMLS[0])
    include = text.split("package:", 1)[1].split("skills:", 1)[0]
    assert "prompts/" in include and "skills/" in include, (
        "package.include must cover prompts/ and skills/ so the fragments ship"
    )


if __name__ == "__main__":
    failures = 0
    for name in sorted(n for n in globals() if n.startswith("test_")):
        fn = globals()[name]
        try:
            fn()
            print(f"PASS {name}")
        except AssertionError as exc:
            failures += 1
            print(f"FAIL {name}: {exc}")
    sys.exit(1 if failures else 0)
