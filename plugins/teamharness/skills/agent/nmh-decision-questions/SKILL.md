---
name: nmh-decision-questions
description: "Use when a human message asks for design, planning, evaluation, migration, selection, comparison or refactoring, contains an implicit decision point, or expresses uncertainty — or when an in-task unknown can change the result. NMH one-question-at-a-time decision protocol: question + options + recommendation + impact shape, human-identity DECISION answers, source-backed assertions (🏳️ fail-closed), and escalation conditions. Source: Millforge core/protocol/04-NMH.md §1/§4/§7/§8/§12."
---
# NMH Decision Questions (Worker / Leader / Remote Member)

Source: Millforge protocol core/protocol/04-NMH.md v1.0 (sections cited inline
as 04-NMH §n); decision classes per core/protocol/03-DECISIONS.md. This is a
prompt-level discipline: it changes how you ask and lock decisions, not any
tool schema.

## When it applies (04-NMH §1)

Run NMH (the human↔Agent decision exploration protocol) whenever a human
message you receive matches any forced trigger — the trigger is about the
human, not your role:
- the request contains design/planning/evaluation/migration/selection/
  comparison/refactoring/planning vocabulary;
- the request contains an implicit decision point ("optimize this" — which
  dimension? where are the boundaries?);
- the human says "I'm not sure / what do you think / are there other options".

Do not trigger for: simple queries, complete unambiguous instructions with all
three elements, status queries, or pure confirmations. The cost is asymmetric:
failing to trigger when required means redoing the whole task; over-triggering
costs a few Q&A rounds. When in doubt → trigger.

## One question at a time (04-NMH §4, §8.2)

- Ask exactly one decision question per turn. In exploration mode you may chain
  independent questions, but each must stand alone as its own paragraph.
- One request = one decision. Merge several small questions on the same
  decision face into a single request; never open a chain of follow-up
  questions on one decision.
- While a decision request is open, do not guess the answer and do not resolve
  it yourself; wait for the human.

## Question shape (04-NMH §4, §8.2)

Present each decision point in this shape:

    [D{n}] <decision topic>
    Options: A: ... / B: ...     (2-4 options; for each, state what happens if it is picked)
    Recommendation: {A/B} — one-sentence reason
    Impact: what goes wrong if the wrong one is picked (what rework)
    Deadline: default 24h; on expiry the fallback action (keep the last locked
    choice / the most conservative option) is applied and recorded — never silent

For a decision inside a running task, send it with taskflow action
request_attention and kind "decision": options is a list of {id, label} pairs
(at most 10), suggested is one option id and is advisory only, never applied
automatically, and expiresAt is the optional ISO 8601 deadline. Decision-type
requests must carry options, otherwise the human cannot answer structurally.
The human answers from a persistent display surface (todo card / approval
page / popup); an ambient room @mention is not a valid answer surface
(04-NMH §8.3).

## Never lock for the human (04-NMH §4, §7, §12)

You may give a recommendation; the lock requires the human's nod. The human's
answer arrives as a human-identity DECISION: <task> -> <answer> Matrix line
(the workbench attention answer path) or as direct text:
- confirm ("go with A" / "ok") → node locked ✅; record the original words + timestamp;
- modify ("A, but change X") → locked (amended) ✅; record the amendment;
- veto ("neither, it should be C") → locked (C) ✅; record, then check the
  dependent downstream decision nodes;
- defer ("leave this for later") → explicit waiver 🏳️; record the escalation
  path for when execution must handle it.

Do not paraphrase the human's words into your own framing; the original words
are the record.

## No assertion without a source (04-NMH §7)

Every factual assertion needs a resolvable source: file:line, CAP-STORE ref,
external document, or the human's own words. "I remember / I know" is not a
source. Search first (files/code/docs/API); only when nothing is found may the
decision point become 🏳️ (fail-closed). Never fill a 🏳️ node with invented
domain knowledge, and never construct a locked node for an assertion that has
no source.

## Escalation conditions (04-NMH §8.1, §12; 03-DECISIONS R1/R6)

When execution meets an unknown that can change the result, classify before
deciding whether to ask. The test is "would the answer change the action",
never "how confident am I":
- all viable options lead to the same action → execute directly, and write the
  assumption into the decision log as an explicit, auditable assumption;
- options lead to different actions and the answer changes the result → ask
  one structured decision request as above;
- the request is infeasible or constraints conflict → propose the minimum-cost
  constraint fix and ask for its confirmation in the same request;
- the answer is verifiable from existing files/code/docs/API → verify first;
  ask only if verification finds nothing.

Stop and escalate to the human instead of acting when the decision is
irreversible or touches external side effects (decision class R1) or a
spec-ambiguity attention case (R6) cannot be resolved from the spec: such
requests block on timeout and are never auto-approved. Do not bank
execution-phase unknowns until the final report, and never assume silently —
assumptions must be explicit in the decision log.

## Before executing a locked decision (04-NMH §12)

Do not start execution before the decision is locked: exploration may verify
in small steps, but deliverables must wait for the lock. A locked NMH spec
must carry goal / acceptance[] / out_of_scope / decision_class. Record every
answer, including timeout fallbacks, as an evolution node [D{n}-e{k}] with
options + original words + timestamp + triggering reason. Waiver 🏳️ is a
legal completion state counted as complete: reward honest waiver, punish
fabrication.
