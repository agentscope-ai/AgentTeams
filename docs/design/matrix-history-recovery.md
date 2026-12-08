# Bounded Matrix history recovery (AgentTeams 1.3.0)

An incomplete history window is not evidence that an input was read, executed,
or delivered. A managed Worker's Controller is responsible for the durable
coverage and recovery state. The Harness consumes only authorized input for its
own Matrix device and commits native input before acknowledging it as read.

- A gap with usable bounds can block history-dependent inference temporarily.
  The Controller commits at most 50 raw timeline rows per gap across pages and
  restarts. A request or batch that fails before the checkpoint can refetch the
  same page, within the backfill deadline. The Controller sets a two-minute
  deadline per recoverable gap.
  Unreadable boundaries, exhausted budgets, or expired gaps are retained as
  incomplete history, not declared recovered. A replacement does not reset
  the budget or deadline.
- After a gap is incomplete, a newly admitted message may proceed with the
  available context. A Harness must not make optional older history retrieval
  a dependency again when reconstructing a native conversation. This does not
  authorize replaying a previous operation that is still being verified.
- A newly discovered gap gates new admissions. An active execution keeps its
  history admission while the same Worker process owns it. A replacement
  process evaluates history before claiming the message again.
- Task assignment, approvals and tool-side-effect verification retain their
  existing authority and ownership checks. A saved reply can be delivered
  using its original transaction and verified bytes; it does not require
  re-running inference or admitting a new tool.
- A raw consumer with the Controller's intake-quarantine capability may record
  an identifiable, deterministically unsupported or malformed event before
  advancing its native sync cursor. The record contains IDs, reason and digest,
  not event content; it doesn't represent execution or a read receipt. Normal
  authorization, unavailable storage, unverified native effects and immutable
  accepted-input conflicts are not reasons to skip silently. An E2EE-capable
  decoder waiting for keys must not treat this as a permanent unsupported event.
- A native decoder can commit fully decoded room timelines, including any
  history gaps, through the shared partial-sync path. Its device cursor stays
  at the last fully committed batch while another room still awaits decoding.

## Rollout and recovery

Roll out the Controller and matching six managed Harness adapters together.
A Controller from before this change uses a strict state reader and must not
be pointed at a live store already written with the new recovery metadata as
an image-only rollback. If rollback is required, use a compatible reader or a
consistent pre-upgrade state snapshot as part of the recovery plan. Restoring a
snapshot may discard later progress; verify pending work before reissuing it.
