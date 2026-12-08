"""Recover one page of each outstanding Matrix history gap per sync round."""
import asyncio
from datetime import datetime, timezone
import logging
from itertools import zip_longest

from task_recovery import RecoveryConflict

MAX_HISTORY_EVENTS = 50
HISTORY_PAGE_TIMEOUT_SECONDS = 8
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


async def backfill_round(matrix, fetch_page, prepare_inputs):
    """Use native decoding and policy with the Controller's pagination bounds.

    fetch_page(room, from_token, limit) returns (events, next_token) in reverse
    chronological server order. prepare_inputs(room, events, until) classifies
    those events for persistence without executing them. Cancellation propagates.
    """
    snapshot = await asyncio.to_thread(matrix.load)
    start = snapshot["state"]["active_start"]
    if (start["instance_id"] != snapshot["instance_id"] or start["runtime"] != matrix.runtime
            or snapshot["runtime"] != matrix.runtime or start["process_id"] != matrix.recovery.process):
        raise RecoveryConflict("Matrix history requires the registered Worker start")
    batches = [[(room_id, gap_id) for gap_id in room.get("gaps", ())]
               for room_id, room in snapshot["state"]["rooms"].items() if room.get("gaps")]
    failures = {}
    for group in zip_longest(*batches):
        for candidate in group:
            if candidate is None:
                continue
            room_id, gap_id = candidate
            try:
                room = snapshot["state"]["rooms"].get(room_id, {})
                if gap_id not in room.get("gaps", ()):
                    continue
                gap = room.get("backfill", {}).get(gap_id)
                if not gap_blocks_history(room, gap_id):
                    continue
                token = gap["from_token"]
                page = {"room_id": room_id, "gap_id": gap_id, "from_token": token}
                if _expired(gap):
                    snapshot = await asyncio.to_thread(matrix.backfill, snapshot,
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
                inputs = await prepare_inputs(room_id, events, gap["until"])
                snapshot = await asyncio.to_thread(matrix.backfill, snapshot,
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
