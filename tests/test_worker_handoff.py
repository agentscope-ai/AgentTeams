"""Replacement startup readiness is independent of source progress."""
from pathlib import Path
import sys
from types import SimpleNamespace
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from worker_handoff import SupervisorHandoff, recovery_scanned


def setup_monitor(tmp_path, monkeypatch):
    marker = tmp_path / "native-scanned"
    monkeypatch.setenv("AGENTTEAMS_SUPERVISOR_READY_FILE", str(marker))
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "this-start")
    return SupervisorHandoff("hermes", SimpleNamespace(), marker)


def test_source_does_not_acknowledge_or_freeze(tmp_path, monkeypatch):
    monitor = setup_monitor(tmp_path, monkeypatch)
    recovery_scanned()
    for phase in ("draining", "stopping"):
        source = {"runtime": "hermes", "instance_id": "old", "process_id": "this-start"}
        monitor.recovery.request = Mock(return_value=({"handoff": {"id": "A", "phase": phase, "source": source}}, '"etag"'))
        monitor.check()
        monitor.recovery.request.assert_called_once_with("GET", "runtime/handoff", response_etag=True)


def test_recovery_ack_only_from_scanned_target_start(tmp_path, monkeypatch):
    monitor = setup_monitor(tmp_path, monkeypatch)
    op = {"id":"A", "phase":"recovering","source":{},
          "target":{"runtime":"hermes","instance_id":"new","process_id":"foreign-start"}}
    monitor.recovery.request = Mock(return_value=({"handoff":op},'"e"'))
    recovery_scanned()
    monitor.check()
    assert monitor.recovery.request.call_count == 1
    op["target"]["process_id"] = "this-start"
    monitor.check()
    monitor.recovery.request.assert_called_with("POST","runtime/handoff/recovered",
        {"request_id":"A","instance_id":"new","process_id":"this-start"}, '"e"')


def test_leader_poll_only_after_ready_and_no_native_duplicate(tmp_path, monkeypatch):
    monitor = setup_monitor(tmp_path, monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    assert not monitor.needs_leader_scan()
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "team_leader")
    assert monitor.needs_leader_scan()
    recovery_scanned(native_leader_checks=True)
    assert not monitor.needs_leader_scan()
    monitor.recovery.process = "another-start"
    assert monitor.needs_leader_scan()


def test_scan_interval_and_silent_idle(tmp_path, monkeypatch):
    monitor = setup_monitor(tmp_path, monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "team_leader")
    monitor.check = Mock(side_effect=[False, True])
    check = {"task_id": "current", "reply_event": "$done"}
    monitor.recovery.discover = Mock(side_effect=[{}, {"leader_checks": [check]}])
    monitor.recovery.request = Mock()
    monitor.child.poll = Mock(side_effect=[None, None, None, None, 0])
    sleeps = []
    monkeypatch.setattr("worker_handoff.time.sleep", sleeps.append)
    monitor.monitor()
    assert sleeps == [5, 15, 15]
    monitor.recovery.request.assert_called_once_with("POST", "tasks/submission-check", check)


def test_one_unavailable_submission_does_not_starve_other_tasks(tmp_path, monkeypatch):
    import pytest
    from task_recovery import RecoveryConflict, RecoveryUnavailable

    monitor = setup_monitor(tmp_path, monkeypatch)
    checks = [{"task_id": key} for key in ("stale", "unavailable", "ready")]
    monitor.child.poll = Mock(return_value=None)
    monitor.recovery.discover = Mock(return_value={"leader_checks": checks})
    monitor.recovery.request = Mock(side_effect=[RecoveryConflict(), RecoveryUnavailable(), {}])
    with pytest.raises(RecoveryUnavailable):
        monitor.scan_pending()
    assert [call.args[2] for call in monitor.recovery.request.call_args_list] == checks
