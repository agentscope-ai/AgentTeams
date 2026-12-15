import asyncio
import copy
from pathlib import Path
import sys
import urllib.error
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from task_recovery import RecoveryConflict, RecoveryUnavailable
from worker_matrix_history import (HISTORY_COMMIT_ATTEMPTS, backfill_round, history_blocking, history_incomplete,
                                   history_scan_blocking)


def room(*ids):
    return {"gaps": ids, "backfill": {key: {"from_token": key, "until": "$known"} for key in ids}}


def fixture(rooms):
    start = {"instance_id": "actual", "runtime": "hermes", "process_id": "boot"}
    state = {"active_start": start, "rooms": rooms}
    snapshot = {"instance_id": "actual", "runtime": "hermes", "state": state, "etag": 1}
    def save(previous, page):
        assert previous["etag"] == snapshot["etag"]
        gap = rooms[page["room_id"]]["backfill"][page["gap_id"]]
        assert gap["from_token"] == page["from_token"]
        gap["from_token"] = page["next_token"]
        gap["scanned"] = gap.get("scanned", 0) + page.get("scanned", 0)
        if page.get("degraded"):
            gap["degraded"] = page["degraded"]
        elif gap["scanned"] >= 50:
            gap["degraded"] = "budget"
        snapshot["etag"] += 1
        return copy.deepcopy(snapshot)
    return SimpleNamespace(runtime="hermes", recovery=SimpleNamespace(process="boot"),
        load=Mock(side_effect=lambda: copy.deepcopy(snapshot)), backfill=Mock(side_effect=save)), snapshot


def test_each_gap_advances_one_page_per_round_in_server_order_and_resumes():
    other, main = "!other:test", "!main:test"
    matrix, snapshot = fixture({main: room("first", "second"), other: room("older")})
    cursor_requests = []
    async def fetch(room_id, token, limit):
        cursor_requests.append((room_id, token))
        return ["$z", "$a"], token + "-next"
    prepare = AsyncMock(side_effect=lambda room_id, events, until: [{"event_id": event} for event in events])
    expected = [(main, "first"), (other, "older"), (main, "second")]
    assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    assert cursor_requests == expected
    assert matrix.backfill.call_args_list[0].args[1]["inputs"] == [{"event_id": "$z"}, {"event_id": "$a"}]
    assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    assert cursor_requests[3:] == [(r, t + "-next") for r, t in expected]
    assert snapshot["etag"] == 7


def test_inaccessible_boundary_and_decode_error_do_not_consume_or_starve_other_rooms():
    boundary, blocked, ready = "!boundary:test", "!blocked:test", "!ready:test"
    matrix, snapshot = fixture({boundary: room("end"), blocked: room("encrypted"), ready: room("ok")})
    snapshot["state"]["rooms"][boundary]["backfill"]["end"]["boundary"] = True
    async def prepare(room_id, events, until):
        if room_id == blocked:
            raise RuntimeError("decryption key missing")
        return events
    fetch = AsyncMock(return_value=([], None))
    failures = asyncio.run(backfill_round(matrix, fetch, prepare))
    assert set(failures) == {blocked}
    assert [call.args for call in fetch.await_args_list] == [(blocked, "encrypted", 50), (ready, "ok", 50)]
    assert snapshot["state"]["rooms"][blocked]["backfill"]["encrypted"]["from_token"] == "encrypted"
    page = matrix.backfill.call_args.args[1]
    assert page["room_id"] == ready and page["next_token"] == "" and page["inputs"] == []


@pytest.mark.parametrize("end", ["same", "first", 7])
def test_invalid_or_cyclic_pages_never_commit(end):
    matrix, snapshot = fixture({"!room:test": room("first")})
    snapshot["state"]["rooms"]["!room:test"]["backfill"]["first"]["from_token"] = "same"
    prepare = AsyncMock()
    failures = asyncio.run(backfill_round(matrix, AsyncMock(return_value=([], end)), prepare))
    assert "!room:test" in failures
    matrix.backfill.assert_not_called()
    prepare.assert_not_awaited()


def test_conflicting_old_page_cannot_be_relabelled_with_the_next_etag():
    matrix, snapshot = fixture({"!conflict:test": room("older"), "!valid:test": room("valid")})
    raced = snapshot["state"]["rooms"]["!conflict:test"]["backfill"]["older"]
    save = matrix.backfill.side_effect
    def conflict_once(previous, page):
        if page["room_id"] == "!conflict:test":
            # A competing writer really advanced this gap, it did not only move
            # an unrelated cursor. The fetched page is therefore stale.
            raced["from_token"] = "raced"
            snapshot["etag"] += 1
            raise RecoveryConflict("competing page")
        return save(previous, page)
    matrix.backfill.side_effect = conflict_once
    fetch, prepare = AsyncMock(return_value=([], "next")), AsyncMock(return_value=[])
    failures = asyncio.run(backfill_round(matrix, fetch, prepare))
    assert set(failures) == {"!conflict:test"}
    assert isinstance(failures["!conflict:test"], RecoveryConflict)
    assert [call.args[1]["room_id"] for call in matrix.backfill.call_args_list] == ["!conflict:test", "!valid:test"]
    assert matrix.backfill.call_args.args[0]["etag"] == 2
    assert raced["from_token"] == "raced"


def test_cursor_only_conflict_is_revalidated_and_commits_the_same_page():
    """A live ingest that only moves the sync cursor must not lose the page."""
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    save = matrix.backfill.side_effect
    def conditional(previous, page):
        if previous["etag"] != snapshot["etag"]:
            raise RecoveryConflict("worker runtime state changed")
        return save(previous, page)
    matrix.backfill.side_effect = conditional
    tokens = []
    async def fetch(room_id, token, limit):
        snapshot["etag"] += 1  # live ingest: cursor only, the gap is untouched
        tokens.append(token)
        return ["$a"], token + "-next"
    prepare = AsyncMock(side_effect=lambda room_id, events, until: [{"event_id": event} for event in events])
    for _ in range(5):
        assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    gap = snapshot["state"]["rooms"][key]["backfill"][gap_id]
    assert tokens == ["first" + "-next" * round for round in range(5)]
    assert gap["from_token"] == "first" + "-next" * 5 and gap["scanned"] == 5
    assert matrix.backfill.call_count == 10  # one bounded retry per overlapping round
    assert history_blocking(snapshot, key)


@pytest.mark.parametrize("status", [403, 404])
def test_cursor_change_cannot_turn_access_errors_into_retries(status):
    key = "!main:test"
    matrix, snapshot = fixture({key: room("first")})

    def denied(previous, page):
        snapshot["etag"] += 1
        raise RecoveryConflict("denied") from urllib.error.HTTPError("url", status, "denied", {}, None)

    matrix.backfill.side_effect = denied
    failures = asyncio.run(backfill_round(matrix, AsyncMock(return_value=([], "next")), AsyncMock(return_value=[])))
    assert isinstance(failures[key], RecoveryConflict)
    matrix.backfill.assert_called_once()


def test_repeated_conflicts_stay_bounded_and_never_repaginate():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    def always_conflict(previous, page):
        snapshot["etag"] += 1  # every attempt races with another state write
        raise RecoveryConflict("worker runtime state changed")
    matrix.backfill.side_effect = always_conflict
    fetch, prepare = AsyncMock(return_value=(["$a"], "next")), AsyncMock(return_value=[])
    failures = asyncio.run(backfill_round(matrix, fetch, prepare))
    assert isinstance(failures[key], RecoveryConflict)
    assert matrix.backfill.call_count == HISTORY_COMMIT_ATTEMPTS
    fetch.assert_awaited_once_with(key, gap_id, 50)
    assert snapshot["state"]["rooms"][key]["backfill"][gap_id]["from_token"] == gap_id


def test_replaced_worker_is_detected_while_the_page_is_revalidated():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    def competing_start(previous, page):
        snapshot["state"]["active_start"]["process_id"] = "other"
        snapshot["etag"] += 1
        raise RecoveryConflict("worker runtime state changed")
    matrix.backfill.side_effect = competing_start
    fetch, prepare = AsyncMock(return_value=(["$a"], "next")), AsyncMock(return_value=[])
    with pytest.raises(RecoveryConflict):
        asyncio.run(backfill_round(matrix, fetch, prepare))
    assert matrix.backfill.call_count == 1
    assert snapshot["state"]["rooms"][key]["backfill"][gap_id]["from_token"] == gap_id


def test_lost_commit_response_is_confirmed_without_replaying_the_page():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    save = matrix.backfill.side_effect
    def lost_response(previous, page):
        saved = save(previous, page)  # Core stores the page...
        if matrix.backfill.call_count == 1:
            raise RecoveryUnavailable("connection reset")  # ...then the response is lost
        return saved
    matrix.backfill.side_effect = lost_response
    fetch = AsyncMock(return_value=(["$a"], "next"))
    prepare = AsyncMock(side_effect=lambda room_id, events, until: [{"event_id": event} for event in events])
    assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    assert matrix.backfill.call_count == 1
    gap = snapshot["state"]["rooms"][key]["backfill"][gap_id]
    assert gap["from_token"] == "next" and gap["scanned"] == 1


@pytest.mark.parametrize("outcome", ["anchor", "initial", "boundary", "unrelated", "missing_room"])
def test_lost_final_response_requires_matching_room_and_terminal_state(outcome):
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    current = snapshot["state"]["rooms"][key]
    gap = current["backfill"][gap_id]
    if outcome == "initial":
        gap["until"] = ""

    def lose_response(previous, page):
        snapshot["etag"] += 1
        if outcome == "missing_room":
            del snapshot["state"]["rooms"][key]
        elif outcome == "boundary":
            gap.update(boundary=True, degraded="boundary", scanned=1)
        else:
            # Core omits empty gaps and backfill maps when the last gap closes.
            current.clear()
        raise RecoveryUnavailable("lost response")

    matrix.backfill.side_effect = lose_response
    event = "$known" if outcome in ("anchor", "missing_room") else "$visible"
    fetch = AsyncMock(return_value=([event], "older" if outcome == "anchor" else None))
    failures = asyncio.run(backfill_round(matrix, fetch, AsyncMock(return_value=[{"event_id": event}])))
    if outcome in ("missing_room", "unrelated"):
        assert isinstance(failures[key], RecoveryUnavailable)
    else:
        assert failures == {}
        assert not history_blocking(snapshot, key)
        assert history_incomplete(snapshot, key) == (outcome == "boundary")
    matrix.backfill.assert_called_once()


@pytest.mark.parametrize("failure", [RecoveryConflict, RecoveryUnavailable])
def test_replacement_instance_with_same_process_cannot_inherit_page(failure):
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})

    def replace(previous, page):
        snapshot["etag"] += 1
        snapshot["instance_id"] = snapshot["state"]["active_start"]["instance_id"] = "replacement"
        if failure is RecoveryUnavailable:
            snapshot["state"]["rooms"][key]["backfill"][gap_id].update(from_token="next", scanned=1)
        raise failure("worker replaced")

    matrix.backfill.side_effect = replace
    with pytest.raises(RecoveryConflict):
        asyncio.run(backfill_round(matrix, AsyncMock(return_value=(["$a"], "next")), AsyncMock(return_value=[])))
    matrix.backfill.assert_called_once()


@pytest.mark.parametrize("change", [{"scanned": 1}, {"before": "other"}, {"until": "$other"}])
def test_changed_gap_cannot_reuse_prepared_inputs(change):
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})

    def conflict(previous, page):
        snapshot["etag"] += 1
        snapshot["state"]["rooms"][key]["backfill"][gap_id].update(change)
        raise RecoveryConflict("gap changed")

    matrix.backfill.side_effect = conflict
    failures = asyncio.run(backfill_round(matrix, AsyncMock(return_value=(["$a"], "next")), AsyncMock(return_value=[])))
    assert isinstance(failures[key], RecoveryConflict)
    matrix.backfill.assert_called_once()


def test_gap_expiring_during_pagination_is_reported_degraded_not_committed():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    save = matrix.backfill.side_effect
    storage = snapshot["state"]["rooms"][key]["backfill"][gap_id]
    def competing_deadline(previous, page):
        if not page.get("degraded"):
            storage["deadline"] = "2000-01-01T00:00:00Z"
            snapshot["etag"] += 1
            raise RecoveryConflict("worker runtime state changed")
        return save(previous, page)
    matrix.backfill.side_effect = competing_deadline
    fetch, prepare = AsyncMock(return_value=(["$a"], "next")), AsyncMock(return_value=[])
    assert set(asyncio.run(backfill_round(matrix, fetch, prepare))) == {key}
    assert storage["from_token"] == gap_id and "degraded" not in storage
    # The next round reports the deadline instead of replaying the stale page.
    assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    fetch.assert_awaited_once()
    page = matrix.backfill.call_args.args[1]
    assert page["degraded"] == "timeout" and page["next_token"] == "" and page["scanned"] == 0
    assert not history_blocking(snapshot, key)


def test_cancelled_pagination_or_replaced_worker_cannot_write():
    matrix, snapshot = fixture({"!room:test": room("first")})
    with pytest.raises(asyncio.CancelledError):
        asyncio.run(backfill_round(matrix, AsyncMock(side_effect=asyncio.CancelledError), AsyncMock()))
    matrix.backfill.assert_not_called()
    snapshot["state"]["active_start"]["process_id"] = "other"
    fetch = AsyncMock()
    with pytest.raises(RecoveryConflict):
        asyncio.run(backfill_round(matrix, fetch, AsyncMock()))
    fetch.assert_not_awaited()


def test_budget_counts_raw_rows_across_restarts_not_just_decoded_inputs():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    storage = snapshot["state"]["rooms"][key]["backfill"][gap_id]
    storage["scanned"] = 49
    fetch = AsyncMock(return_value=(["$filtered"], "remaining"))
    assert asyncio.run(backfill_round(matrix, fetch, AsyncMock(return_value=[]))) == {}
    fetch.assert_awaited_once_with(key, gap_id, 1)
    assert storage["scanned"] == 50 and storage["degraded"] == "budget"
    assert not history_blocking(snapshot, key)
    assert not history_scan_blocking(snapshot)
    assert asyncio.run(backfill_round(matrix, fetch, AsyncMock(return_value=[]))) == {}
    assert fetch.await_count == 1


def test_deadline_records_degraded_state_without_mutating_cursor_or_replaying_input():
    key, gap_id = "!main:test", "first"
    matrix, snapshot = fixture({key: room(gap_id)})
    snapshot["state"]["rooms"][key]["backfill"][gap_id]["deadline"] = "2000-01-01T00:00:00Z"
    fetch, prepare = AsyncMock(), AsyncMock()
    assert asyncio.run(backfill_round(matrix, fetch, prepare)) == {}
    fetch.assert_not_awaited()
    prepare.assert_not_awaited()
    page = matrix.backfill.call_args.args[1]
    assert page == {"room_id": key, "gap_id": gap_id, "from_token": gap_id, "next_token": "",
                    "inputs": [], "scanned": 0, "degraded": "timeout"}
    assert not history_blocking(snapshot, key)


def test_reply_bypasses_active_gap_but_uncertain_operation_does_not():
    key = "!main:test"
    _, snapshot = fixture({key: room("gap")})
    assert history_blocking(snapshot, key)
    cp = {"delivery": "pending", "result": {"sha256": "marker"}}
    record = {"intent": "message", "execution": {"checkpoint": cp}}
    assert not history_blocking(snapshot, key, record)
    cp["operation"] = {"state": "unknown"}
    assert history_blocking(snapshot, key, record)
    assert history_scan_blocking(snapshot)
    snapshot["state"]["rooms"][key]["backfill"]["gap"]["boundary"] = True
    assert not history_blocking(snapshot, key)


def test_history_round_budget_rotates_to_unvisited_rooms(monkeypatch):
    import worker_matrix_history as history
    monkeypatch.setattr(history, "MAX_HISTORY_PAGES_PER_ROUND", 2)
    matrix, _ = fixture({f"!room{i}:test": room(f"g{i}") for i in range(4)})
    calls = []
    async def fetch(room, token, limit):
        calls.append(room)
        return [], token + "-next"
    assert asyncio.run(backfill_round(matrix, fetch, AsyncMock(return_value=[]))) == {}
    assert calls == ["!room0:test", "!room1:test"]
    assert asyncio.run(backfill_round(matrix, fetch, AsyncMock(return_value=[]))) == {}
    assert calls[2:] == ["!room2:test", "!room3:test"]
