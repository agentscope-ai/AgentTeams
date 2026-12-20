"""Recover one page of each outstanding Matrix history gap per sync round."""
import asyncio
from datetime import datetime, timezone
import logging
import time
import urllib.error
from itertools import zip_longest

from task_recovery import RecoveryConflict, RecoveryUnavailable

MAX_HISTORY_EVENTS = 50
HISTORY_PAGE_TIMEOUT_SECONDS = 8
HISTORY_ROUND_TIMEOUT_SECONDS = 10
MAX_HISTORY_PAGES_PER_ROUND = 8
HISTORY_COMMIT_ATTEMPTS = 2
log = logging.getLogger(__name__)


def history_round_deadline():
    return time.monotonic() + HISTORY_ROUND_TIMEOUT_SECONDS


def _remaining(deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise asyncio.TimeoutError("Matrix history round exhausted")
    return remaining


def history_page_timeout(deadline):
    return min(HISTORY_PAGE_TIMEOUT_SECONDS, _remaining(deadline))


def gap_blocks_history(room, gap_id):
    gap = room.get("backfill", {}).get(gap_id) or {}
    return bool(gap.get("from_token") and not (gap.get("boundary") or gap.get("degraded")))


def history_blocking(snapshot, room_id, record=None):
    """Only active gaps block new inference; saved replies use delivery authority."""
    if record and record.get("intent") == "message":
        checkpoint = (record.get("execution") or {}).get("checkpoint") or {}
        operation = checkpoint.get("operation") or {}
        if (checkpoint.get("delivery") == "pending" and checkpoint.get("result")
                and not checkpoint.get("remaining_steps")
                and (not operation or operation.get("state") == "verified")):
            return False
    room = snapshot["state"]["rooms"].get(room_id, {})
    return any(gap_blocks_history(room, gap_id) for gap_id in room.get("gaps", ()))


def history_incomplete(snapshot, room_id):
    """Historical context is incomplete even when the room can dispatch again."""
    room = snapshot["state"]["rooms"].get(room_id, {})
    return any(not gap_blocks_history(room, gap_id) for gap_id in room.get("gaps", ()))


def history_scan_blocking(snapshot):
    return any(history_blocking(snapshot, room) for room in snapshot["state"]["rooms"])


def _expired(gap):
    deadline = gap.get("deadline")
    return bool(deadline and datetime.fromisoformat(deadline.replace("Z", "+00:00")) <= datetime.now(timezone.utc))


def _same_start(snapshot, start):
    return (snapshot["state"]["active_start"] == start and snapshot["instance_id"] == start["instance_id"]
            and snapshot["runtime"] == start["runtime"])


def _page_applied(room, gap, page):
    """Match the progress or terminal state written by WorkerMatrixStore.Backfill."""
    if room is None:
        return False
    gap_id = page["gap_id"]
    stored = room.get("backfill", {}).get(gap_id)
    if gap_id not in room.get("gaps", ()):
        # Core removes the gap at the known anchor or the end of an initial scan.
        reached = (any(item.get("event_id") == gap["until"] for item in page["inputs"])
                   if gap["until"] else not page["next_token"])
        return stored is None and not page.get("degraded") and reached
    if not stored or stored["until"] != gap["until"]:
        return False
    if page.get("degraded"):
        return stored == {**gap, "degraded": page["degraded"]}
    if stored.get("scanned", 0) != gap.get("scanned", 0) + page["scanned"]:
        return False
    if page["next_token"]:
        return stored["from_token"] == page["next_token"]
    # A visibility boundary preserves the old cursor and the incomplete gap.
    return (stored["from_token"] == gap["from_token"] and stored.get("boundary")
            and stored.get("degraded") == "boundary")


async def _commit_page(matrix, snapshot, gap, round_deadline, page):
    """Retry only a conditional conflict on an unchanged gap and Worker start."""
    start = snapshot["state"]["active_start"]
    # A decoder can finish late despite cancellation. Do not start a new
    # write then, or cancel an in-flight conditional write with unknown outcome.
    _remaining(round_deadline)
    for attempt in range(HISTORY_COMMIT_ATTEMPTS):
        try:
            return await asyncio.to_thread(matrix.backfill, snapshot, page)
        except (RecoveryConflict, RecoveryUnavailable) as error:
            cause = error.__cause__
            if isinstance(cause, urllib.error.HTTPError) and cause.code in (403, 404):
                raise
            uncertain = isinstance(error, RecoveryUnavailable)
            if not uncertain and (attempt + 1 >= HISTORY_COMMIT_ATTEMPTS or time.monotonic() >= round_deadline):
                raise
            fresh = await asyncio.to_thread(matrix.load)
            if not _same_start(fresh, start):
                raise RecoveryConflict("Worker changed during Matrix history recovery") from error
            if fresh["etag"] == snapshot["etag"]:
                raise
            room = fresh["state"]["rooms"].get(page["room_id"])
            if uncertain:
                # Never replay a write with an unknown outcome.
                if not _page_applied(room, gap, page):
                    raise
                return fresh
            if (not room or page["gap_id"] not in room.get("gaps", ())
                    or room.get("backfill", {}).get(page["gap_id"]) != gap
                    or (_expired(gap) and not page.get("degraded")) or time.monotonic() >= round_deadline):
                raise RecoveryConflict("Matrix history gap changed or expired while fetching its page") from error
            snapshot = fresh


async def backfill_round(matrix, fetch_page, prepare_inputs, *, deadline=None):
    """Use native decoding and policy with the Controller's pagination bounds.

    fetch_page(room, from_token, limit) returns (events, next_token) in reverse
    chronological server order. prepare_inputs(room, events, until) classifies
    those events for persistence without executing them. Cancellation propagates.
    """
    failures, _ = await _run_backfill(matrix, fetch_page, prepare_inputs, deadline)
    return failures


async def backfill_for_dispatch(matrix, fetch_page, prepare_inputs, *, deadline=None):
    """Return a fresh dispatch snapshot and per-room failures."""
    failures, fresh = await _run_backfill(matrix, fetch_page, prepare_inputs, deadline)
    if fresh is None:
        fresh = await asyncio.to_thread(matrix.load)
    return fresh, failures


async def _run_backfill(matrix, fetch_page, prepare_inputs, deadline):
    snapshot = await asyncio.to_thread(matrix.load)
    start = snapshot["state"]["active_start"]
    if (not _same_start(snapshot, start) or start["runtime"] != matrix.runtime
            or start["process_id"] != matrix.recovery.process):
        raise RecoveryConflict("Matrix history requires the registered Worker start")
    batches = [[(room_id, gap_id) for gap_id in room.get("gaps", ())]
               for room_id, room in snapshot["state"]["rooms"].items() if room.get("gaps")]
    failures = {}
    # Round-robin between rooms and across poll cycles. A Worker with many slow
    # gaps still returns to live dispatch and does not keep retrying only the
    # first gaps in dictionary order. Durable position/budget lives in Core.
    scheduled = [candidate for group in zip_longest(*batches) for candidate in group
                 if candidate is not None]
    if not scheduled:
        return failures, None
    start_at = getattr(matrix, "history_round_offset", 0) % len(scheduled)
    if deadline is None:
        deadline = history_round_deadline()
    attempts = 0
    for index in range(len(scheduled)):
        if attempts >= MAX_HISTORY_PAGES_PER_ROUND or time.monotonic() >= deadline:
            break
        offset = (start_at + index) % len(scheduled)
        room_id, gap_id = scheduled[offset]
        matrix.history_round_offset = offset + 1
        try:
            room = snapshot["state"]["rooms"].get(room_id, {})
            if gap_id not in room.get("gaps", ()):
                continue
            gap = room.get("backfill", {}).get(gap_id)
            if not gap_blocks_history(room, gap_id):
                continue
            attempts += 1
            token = gap["from_token"]
            page = {"room_id": room_id, "gap_id": gap_id, "from_token": token}
            if _expired(gap):
                snapshot = await _commit_page(matrix, snapshot, gap, deadline,
                    {**page, "next_token": "", "inputs": [], "scanned": 0, "degraded": "timeout"})
                log.warning("Matrix history incomplete in %s: recovery deadline reached", room_id)
                continue
            limit = MAX_HISTORY_EVENTS - gap.get("scanned", 0)
            if limit <= 0:
                raise RecoveryConflict("Exhausted history gap must be marked degraded by the Controller")
            timeout = history_page_timeout(deadline)
            events, next_token = await asyncio.wait_for(fetch_page(room_id, token, limit), timeout=timeout)
            if len(events) > limit:
                raise RecoveryConflict("Matrix history returned more rows than requested")
            if next_token is not None and not isinstance(next_token, str):
                raise ValueError("Invalid Matrix history end token")
            if next_token and next_token in {token, gap_id}:
                raise RecoveryConflict("Matrix history pagination repeated its token")
            remaining = _remaining(deadline)
            inputs = await asyncio.wait_for(prepare_inputs(room_id, events, gap["until"]), timeout=remaining)
            snapshot = await _commit_page(matrix, snapshot, gap, deadline,
                {**page, "next_token": next_token or "", "inputs": inputs, "scanned": len(events)})
            updated = snapshot["state"]["rooms"].get(room_id, {}).get("backfill", {}).get(gap_id) or {}
            if updated.get("degraded") or updated.get("boundary"):
                log.warning("Matrix history incomplete in %s: %s", room_id,
                            updated.get("degraded") or "boundary")
        except Exception as error:
            # A fixed stride can give the same rooms a short budget every
            # round. Let the interrupted gap start next time, but always
            # rotate past a gap that already had the first attempt.
            if isinstance(error, asyncio.TimeoutError) and attempts > 1 and time.monotonic() >= deadline:
                matrix.history_round_offset = offset
            failures.setdefault(room_id, error)
            # A stale ETag in one room must not stop subsequent rooms.
            # Recheck actual identity before making more native requests.
            snapshot = await asyncio.to_thread(matrix.load)
            if not _same_start(snapshot, start):
                raise RecoveryConflict("Worker changed during Matrix history recovery") from error
            # Once the round expires there can be no intervening page.
            # Dispatch can use this identity-checked read directly.
            if time.monotonic() >= deadline:
                return failures, snapshot
    return failures, None
