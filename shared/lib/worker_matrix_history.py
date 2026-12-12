"""Recover one page of each outstanding Matrix history gap per sync round."""
import asyncio
from datetime import datetime, timezone
import logging
import time
from itertools import zip_longest

from task_recovery import RecoveryConflict, RecoveryUnavailable

MAX_HISTORY_EVENTS = 50
HISTORY_PAGE_TIMEOUT_SECONDS = 8
HISTORY_ROUND_TIMEOUT_SECONDS = 10
MAX_HISTORY_PAGES_PER_ROUND = 8
HISTORY_COMMIT_ATTEMPTS = 2
# Gap fields a fetched page depends on. A live ingest that only advances the
# sync cursor replaces the whole state ETag while leaving every one of them
# equal, so an unchanged projection means the page is still committable.
GAP_COMMIT_FIELDS = ("from_token", "until", "before", "boundary", "degraded", "deadline")
log = logging.getLogger(__name__)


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


def _gap_projection(gap):
    return tuple((gap or {}).get(field) for field in GAP_COMMIT_FIELDS)


def _owns_start(matrix, snapshot):
    start = snapshot["state"]["active_start"]
    return (start["instance_id"] == snapshot["instance_id"] and start["runtime"] == matrix.runtime
            and snapshot["runtime"] == matrix.runtime and start["process_id"] == matrix.recovery.process)


def _committed_elsewhere(gap, page, scanned):
    """Recognize a page Core stored before the response to that write was lost."""
    if not gap:
        return False
    if page.get("degraded"):
        return gap.get("degraded") == page["degraded"]
    return gap.get("from_token") == page["next_token"] and gap.get("scanned", 0) == scanned + page["scanned"]


async def _commit_page(matrix, snapshot, gap, round_deadline, page):
    """Commit one already fetched page across an unrelated concurrent write.

    Pagination and classification run outside every lock, so the pre-fetch
    snapshot is only a starting ETag and not a valid precondition afterwards.
    Reload and re-verify the registered start plus the whole gap projection
    before re-offering the very same page; a gap that really moved keeps its
    stale-page rejection. Retries are bounded and stay inside the round budget.
    """
    expected, scanned = _gap_projection(gap), gap.get("scanned", 0)
    for attempt in range(HISTORY_COMMIT_ATTEMPTS):
        try:
            return await asyncio.to_thread(matrix.backfill, snapshot, page)
        except RecoveryUnavailable:
            # The conditional write may have committed before its response was
            # lost. Confirm that exact page instead of replaying it.
            snapshot = await asyncio.to_thread(matrix.load)
            stored = snapshot["state"]["rooms"].get(page["room_id"], {}).get("backfill", {}).get(page["gap_id"])
            if not _committed_elsewhere(stored, page, scanned):
                raise
            return snapshot
        except RecoveryConflict as error:
            if attempt + 1 >= HISTORY_COMMIT_ATTEMPTS or time.monotonic() >= round_deadline:
                raise
            snapshot = await asyncio.to_thread(matrix.load)
            if not _owns_start(matrix, snapshot):
                raise RecoveryConflict("Worker changed during Matrix history recovery") from error
            room = snapshot["state"]["rooms"].get(page["room_id"], {})
            fresh = room.get("backfill", {}).get(page["gap_id"])
            if (page["gap_id"] not in room.get("gaps", ()) or not gap_blocks_history(room, page["gap_id"])
                    or _gap_projection(fresh) != expected
                    or MAX_HISTORY_EVENTS - (fresh or {}).get("scanned", 0) < page["scanned"]
                    or (_expired(fresh) and not page.get("degraded"))):
                raise RecoveryConflict("Matrix history gap changed while its page was in flight") from error
            log.warning("Matrix history revalidated %s %s after a concurrent state write (attempt %d)",
                        page["room_id"], page["gap_id"], attempt + 1)


async def backfill_round(matrix, fetch_page, prepare_inputs):
    """Use native decoding and policy with the Controller's pagination bounds.

    fetch_page(room, from_token, limit) returns (events, next_token) in reverse
    chronological server order. prepare_inputs(room, events, until) classifies
    those events for persistence without executing them. Cancellation propagates.
    """
    snapshot = await asyncio.to_thread(matrix.load)
    start = snapshot["state"]["active_start"]
    if not _owns_start(matrix, snapshot):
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
        return failures
    start_at = getattr(matrix, "history_round_offset", 0) % len(scheduled)
    deadline = time.monotonic() + HISTORY_ROUND_TIMEOUT_SECONDS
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
            events, next_token = await asyncio.wait_for(fetch_page(room_id, token, limit),
                                                        timeout=HISTORY_PAGE_TIMEOUT_SECONDS)
            if len(events) > limit:
                raise RecoveryConflict("Matrix history returned more rows than requested")
            if next_token is not None and not isinstance(next_token, str):
                raise ValueError("Invalid Matrix history end token")
            if next_token and next_token in {token, gap_id}:
                raise RecoveryConflict("Matrix history pagination repeated its token")
            inputs = await asyncio.wait_for(prepare_inputs(room_id, events, gap["until"]),
                timeout=max(0.001, deadline - time.monotonic()))
            snapshot = await _commit_page(matrix, snapshot, gap, deadline,
                {**page, "next_token": next_token or "", "inputs": inputs, "scanned": len(events)})
            updated = snapshot["state"]["rooms"].get(room_id, {}).get("backfill", {}).get(gap_id) or {}
            if updated.get("degraded") or updated.get("boundary"):
                log.warning("Matrix history incomplete in %s: %s", room_id,
                            updated.get("degraded") or "boundary")
        except Exception as error:
            failures.setdefault(room_id, error)
            # A stale ETag in one room must not stop subsequent rooms.
            # Recheck actual identity before making more native requests.
            snapshot = await asyncio.to_thread(matrix.load)
            if (snapshot["state"]["active_start"] != start or snapshot["instance_id"] != start["instance_id"]
                    or snapshot["runtime"] != matrix.runtime):
                raise RecoveryConflict("Worker changed during Matrix history recovery") from error
    return failures
