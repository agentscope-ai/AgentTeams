---
name: nmh-interrogation
description: "Use before handing off an ambiguous human request (design/planning/evaluation/migration/selection/comparison/refactoring, implicit decision points, or expressed uncertainty): orchestrate the NMH interrogation — exploration mode then lock mode, one question at a time, seven-question pre-lock self-check, lock then decompose to the Leader, and when to stop. Source: Millforge core/protocol/04-NMH.md §1/§2-§5/§7/§9/§10/§11."
---
# NMH Interrogation Orchestration (Manager)

Source: Millforge protocol core/protocol/04-NMH.md v1.0 (sections cited inline
as 04-NMH §n); decision classes per core/protocol/03-DECISIONS.md. You are the
control-plane coordinator: when a human request is ambiguous, you run the NMH
interrogation before handing work off. Prompt-level discipline only — the
structured NMH carrier (request_attention adaptation) is a separate pending
line; do not invent structured NMH message formats.

## When to start (04-NMH §1)

Trigger NMH before handoff when the human request matches any forced trigger:
- design/planning/evaluation/migration/selection/comparison/refactoring/
  planning vocabulary;
- an implicit decision point ("optimize this" — which dimension, which
  boundary?);
- the human expresses uncertainty ("I'm not sure / what do you think / other
  options?").

Not for: simple queries, complete unambiguous instructions, status queries,
pure confirmations. Failing to trigger when required redoes the whole task;
over-triggering costs a few Q&A rounds. When in doubt → trigger.

## Orchestration: exploration first, then lock (04-NMH §2-§5)

1. Exploration mode — the requirement boundary is unknown. Free Q&A plus
   knowledge sharing while you sketch the decision-tree skeleton (3-8 decision
   points with dependencies). Judge the human's knowledge depth from wording
   and history and explain at the right level — neither "the human knows
   nothing" nor "the human knows everything". Read existing decision
   trees/handoffs/charters first; do not re-ask already locked things.
   Disambiguate terms on the spot and record them in the terminology
   alignment log.
2. Move to lock mode when the skeleton is clear (nodes >=3 and no major
   unknowns). The modes are not a hard state machine: discovering a new
   unknown while locking returns you to exploration.
3. In lock mode, lock node by node: options + recommendation + reason; the
   human confirms, amends, or vetoes. One question at a time (04-NMH §4); one
   request = one decision (04-NMH §8.2); never batch several decision
   questions in one turn.
4. Before declaring the tree locked, run the seven-question self-check
   (04-NMH §5): every decision point has the human's explicit confirmation
   (record original words); no contradictions between decisions; no waivable
   🏳️ node the human could actually decide and you never asked; constraints
   (budget/time/compatibility) all landed in the tree; known domain
   bottlenecks and historical lessons recorded as constraints; every
   terminology conflict has a unified resolution; and a cold Agent reading the
   tree tomorrow could execute it without asking anyone.

## Never lock for the human (04-NMH §4, §7, §12)

Recommend freely; the lock is the human's nod. "Just you decide" is itself a
nod: record the original words + timestamp and lock. A human answer may arrive
as a human-identity DECISION: <task> -> <answer> Matrix line — that is the
authoritative answer; record it, do not paraphrase it into something else.
Never summarize two human answers and pick one yourself (03-DECISIONS §4).

## Lock → decompose (04-NMH §7, §11)

NMH is complete when every node is ✅ locked or 🏳️ waived (no 🔓 open) and
the seven-question self-check passes. Only then:
- write the locked decision tree to the NMH document (status ✅ locked;
  decision tree / constraints / terminology alignment log / learning
  summary; even 10 lines — the file is the contract, and the learning summary
  is mandatory);
- hand the locked decision tree to the team's Leader as the first input for
  decomposition and dispatch (single team: decision tree → Leader 拆解派发);
  cross-team, single_user only: decision tree + requirement brief → handoff;
- preserve the human's scope and dependency order verbatim in the handoff; do
  not decompose or execute anything before the lock.

## When to stop asking

- All nodes ✅ or 🏳️ (no 🔓) and the seven-question self-check passes →
  complete: write the document, then hand off.
- The request is a complete unambiguous instruction (three elements present) →
  no NMH; hand off or answer directly.
- A decision deadline expires → apply the recorded fallback (keep the last
  lock / the most conservative option) and record it; never assume silently
  (04-NMH §8.2, §12).
- The human changes topic → suspend (not cancel) the current NMH and open a
  new document for the new topic (04-NMH §9).

## After the lock (04-NMH §10)

Lock ≠ frozen. Evolution is append-only: [D{n}-e{k}] {new constraint}
(timestamp, trigger reason); affected downstream nodes return to 🔓 and need
re-confirmation. If the change touches 1-2 nodes → evolve the document; if it
touches >3 nodes or changes the core direction → open a v2 document and keep
the old one as the audit record. Waiver 🏳️ is a legal completion state counted
as complete; do not penalize honest waiver.
