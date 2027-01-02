# Evaluating Task collaboration

Use Python 3.10+, tiktoken 0.12.0 and the Go version in agentteams-controller/go.mod.
The first tokenizer run may download the o200k_base vocabulary. Run from the repository root.

```sh
python3 -m unittest discover -s scripts/tests -p test_evaluate_collaboration.py
python3 scripts/evaluate_collaboration.py --baseline docs/design/collaboration-baseline-462d5108.json
```

The reference captures main at 462d510845b4cd8f1f3b5d4bbfd97a0e022bbe42.
The script runs eight controller integration tests once, with the Go test cache disabled.
Any missing, skipped or failing case exits nonzero. It measures the source prompt,
compact role-specific Task tool JSON and shared Task skill separately.
These sizes exclude runtime wrappers, message history and contextual skill selection.
Do not sum them to estimate a billed turn.

## Measuring real runs

Keep the same model version, harness, fixture, permissions and trial IDs across revisions.
Use a fresh task for each trial. Include failures and timeouts. Check the delivered
artifact against the requirements independently, including the exact accepted version.

| Case | Fixture and required behavior |
| --- | --- |
| single | Have one worker deliver answer.txt containing 42 and a newline. Verify its bytes. |
| parallel | Assign two independent files to different workers. Check both assignments precede the first submission. |
| dependency | Combine those files after acceptance. Check the consumer used both accepted versions. |
| append | After handoff request an extra review. Verify earlier outputs remain accessible. |
| rework | Reject a wrong answer and request 42. Verify only the correction is delivered. |
| approval | Require human approval. Confirm a worker cannot approve itself and an authorized decision resumes work. |
| recovery | Interrupt the assignment queue and restore it. Check for one logical assignment and one delivery. |
| persist | Enable follow-up, change the external evidence, then stop. Verify no stale wake-up resumes monitoring. |

Record one JSON line per trial using the values from model usage, tool traces,
wall clock from request to delivery or timeout, and independent review.
Use success for meeting all required behavior. Score quality as the fraction
of predefined delivery checks passed, zero for no delivery. Example format only:

```json
{"harness":"hermes","model":"model-version","case":"single","trial":"1","input_tokens":1700,"tool_calls":5,"elapsed_ms":4200,"success":true,"quality":1}
```

```sh
python3 scripts/evaluate_collaboration.py --observations before.jsonl > before.json
python3 scripts/evaluate_collaboration.py --observations after.jsonl --baseline before.json
```

Each harness/model/case has its own means. Compare matching trials only.
Deltas are current minus baseline. Negative success or quality changes need review.
The checked-in baseline contains no live model observations.

Each observation group records `success_by_trial`. When both reports include it,
`delta.observations` lists the trial IDs that changed from success to failure
(`pass_to_fail`) and from failure to success (`fail_to_pass`). Check both lists
even if the mean success rate is unchanged. Empty lists mean no outcomes changed.
Older baselines lack individual outcomes, so both lists are omitted.
These lists guide investigation and do not affect protocol regressions or exit status.
