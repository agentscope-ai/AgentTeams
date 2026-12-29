"""Verify existing review and approval evidence for Project acceptance."""
from __future__ import annotations

from typing import Any

from mcp.common.config import _protocol_enforce_enabled
from mcp.common.constants import DEFAULT_DECISION_CLASS
from mcp.common.identity import _canonical_account
from mcp.common.payload import _first_text

_HUMAN_RESOLVE_CHANNELS = {"im_reply", "im_command", "dashboard"}


class ProtocolGuardError(Exception):
    """Structured W2 protocol rejection: a stable error_code plus the
    stable message. Deliberately NOT a ValueError subclass so the
    dispatch layers return the {ok, error_code, message} surface instead
    of a bare error string."""

    def __init__(self, error_code: str, message: str) -> None:
        super().__init__(message)
        self.error_code = error_code
        self.message = message


def _decision_class_of(task: dict[str, Any]) -> str:
    """Read the task's decision class; an absent field reads as the r4
    default (compat rule: pre-W2 tasks have no decision class)."""
    return _first_text(task.get("decision_class"), task.get("decisionClass")) or DEFAULT_DECISION_CLASS


def _decider_identity(decider: str) -> tuple[str, str]:
    """Parse a recorded decider into (role, account): the leading role
    prefix up to the first colon, plus the account behind it (colons
    preserved — Matrix identities @user:server). A decider without a
    colon is a bare claim with no identity and parses to (text, "")."""
    text = str(decider or "").strip()
    role, sep, account = text.partition(":")
    if not sep or not account:
        return (text, "")
    return (role, account)


def _has_approval_record(task: dict[str, Any], submitter_account: str = "") -> bool:
    """An approval record is a RESOLVED attention record of kind
    'approval' that carries the trusted-authority marker: the
    server-written resolvedRole must be "human" (only the authorized
    close path writes it — a payload-supplied resolvedRole is never
    copied), the close went through a human channel or the Controller's
    submission-bound task API, and the server-written
    decider (resolvedActor) carries an account that, when the
    submitter's account is known, differs from it: self-approval never
    counts. The role is read from the marker only — never inferred from
    the decider strings (#1467 round 4: the marker is the authority;
    record presence alone is not an approval).

    The decider is the server-written marker ONLY (#1467 round 8):
    resolvedBy is display provenance written from the caller's payload
    and must never influence the decision. A record without the
    server-written resolvedActor marker is not an approval — fail
    closed, whatever its display fields claim. The identity comparison
    canonicalizes one way on both sides (the shared _canonical_account):
    the MXID localpart and the runtimeName of the same member are the
    same identity, so the display spelling can no longer decide whether
    the decider is the submitter."""
    attention = task.get("attention")
    if not isinstance(attention, list):
        return False
    submission = task.get("submission_id")
    bound = [record for record in attention if isinstance(record, dict)
             and record.get("kind") == "approval" and submission and record.get("submissionId") == submission]
    for record in bound or attention:
        if not isinstance(record, dict):
            continue
        if str(record.get("kind") or "") != "approval":
            continue
        if not record.get("resolved"):
            continue
        if record.get("resolvedRole") != "human":
            continue
        via = record.get("resolvedVia")
        if record.get("submissionId") and not bound:
            continue
        if record.get("decision") not in (None, "approved"):
            continue
        if via == "task_api":
            if not bound or record.get("decision") != "approved":
                continue
        elif str(via or "") not in _HUMAN_RESOLVE_CHANNELS:
            continue
        elif bound and via == "im_reply" and not record.get("decision"):
            # Older drafts recorded both decisions as resolved.
            notices = task.get("task_notifications")
            notice = notices.get("submitted") if isinstance(notices, dict) else None
            card = notice.get("review_card") if isinstance(notice, dict) else None
            if not isinstance(card, dict) or card.get("submission_id") != submission or card.get("decision") != "approved":
                continue
        # The decider is the server-written marker only (#1467 round
        # 8): resolvedBy is display provenance and never decides — a
        # record without the server marker is not an approval (fail
        # closed).
        _decider_role, account = _decider_identity(
            str(record.get("resolvedActor") or "")
        )
        if not account:
            continue
        if submitter_account and _canonical_account(
            account
        ) == _canonical_account(submitter_account):
            continue
        return True
    return False


def _protocol_guard_for_accept(task: dict[str, Any], accepted: bool) -> None:
    """W2 acceptance gates for projectflow accept_task_result (skipped
    entirely with the protocol switch off). The gate applies to a
    POSITIVE acceptance only: a rejection / return-for-revision
    (accepted=False) must always be possible, so it returns immediately
    for those. With accepted=True:
    - a missing or malformed review record blocks the acceptance
      (review_missing);
    - a review record with a non-passing verdict blocks the acceptance
      (review_not_passed);
    - an r1 task result (task_result_acceptance class; an absent
      decision_class reads as r4) cannot be decided without a resolved
      approval record carrying the trusted-authority marker
      (approval_required): the record must have been closed by the
      authorized path (server-written resolvedRole "human") through a
      human channel by a decider — the server-written resolvedActor
      only; the display field resolvedBy never decides (#1467 round 8)
      — whose account differs from the task's assignee (self-approval
      never counts; the role is never inferred from the decider
      strings, and record presence alone is not an approval).
    """
    if not _protocol_enforce_enabled():
        return
    if not accepted:
        return
    review = task.get("review")
    verdict = ""
    if isinstance(review, dict):
        verdict = str(review.get("verdict") or "").strip().lower()
    if verdict not in {"pass", "fail"}:
        raise ProtocolGuardError(
            "review_missing",
            "accept_task_result requires a review record before accepting a result "
            "(missing or malformed)",
        )
    if verdict != "pass":
        raise ProtocolGuardError(
            "review_not_passed",
            f"accept_task_result requires a passing review verdict "
            f"(current verdict: '{review.get('verdict')}')",
        )
    if _decision_class_of(task) == "r1" and not _has_approval_record(
        task, submitter_account=_account_of(task.get("assigned_to") or "")
    ):
        raise ProtocolGuardError(
            "approval_required",
            "r1 task result requires a resolved approval record before it can be decided",
        )


# The role prefix a transition actor can carry (see _transition_actor:
# the canonical _normalize_role output, plus its "unknown" fallback).
_ACTOR_ROLE_PREFIXES = {
    "leader",
    "worker",
    "critic",
    "remote-member",
    "human",
    "unknown",
}


def _account_of(actor: str) -> str:
    """The account identity behind a ``role:account`` actor string.

    Strips only a leading known role prefix; everything after the first
    colon is the account, including any further colons. An actor whose
    prefix is not a known role is returned unchanged."""
    text = str(actor)
    prefix, sep, rest = text.partition(":")
    if sep and rest and prefix in _ACTOR_ROLE_PREFIXES:
        return rest
    return text
