"""Persisted notification gaps remain readable after retiring the sender."""
from pathlib import Path


def test_gap_vocabulary_is_frozen(monkeypatch) -> None:
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[2] / 'teamharness'))
    import mcp.room.notify as notify_module

    assert notify_module.NOTIFICATION_GAP_REASONS == (
        "leader_not_in_room",
        "human_not_in_room",
        "no_room_id",
        "no_leader_mxid",
        "matrix_env_missing",
        "room_send_failed",
    )
