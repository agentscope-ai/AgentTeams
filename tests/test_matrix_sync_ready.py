"""Matrix sync readiness reports are bounded to one successful POST per start."""
from pathlib import Path
import sys
from types import SimpleNamespace
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
import matrix_sync_ready


def _child(alive=True):
    return SimpleNamespace(poll=lambda: None if alive else 0)


def test_reports_once_when_supervisor_marker_matches(tmp_path, monkeypatch):
    marker = tmp_path / "native-scanned"
    marker.write_text("this-start")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "this-start")
    monkeypatch.delenv("AGENTTEAMS_MATRIX_CHANNEL_READY_FILE", raising=False)
    report = Mock(return_value=True)
    monkeypatch.setattr(matrix_sync_ready, "_report", report)
    matrix_sync_ready.monitor(_child(), marker, "worker-a", attempts=2, interval=0)
    report.assert_called_once_with("worker-a", "this-start")


def test_stale_marker_from_other_process_is_ignored(tmp_path, monkeypatch):
    marker = tmp_path / "native-scanned"
    marker.write_text("previous-start")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "this-start")
    monkeypatch.delenv("AGENTTEAMS_MATRIX_CHANNEL_READY_FILE", raising=False)
    report = Mock(return_value=True)
    monkeypatch.setattr(matrix_sync_ready, "_report", report)
    matrix_sync_ready.monitor(_child(), marker, "worker-a", attempts=2, interval=0)
    report.assert_not_called()


def test_channel_marker_falls_back_to_matrix_sync(tmp_path, monkeypatch):
    channel = tmp_path / "matrix-channel-ready"
    channel.write_text("ready\n")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "this-start")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_CHANNEL_READY_FILE", str(channel))
    report = Mock(return_value=True)
    monkeypatch.setattr(matrix_sync_ready, "_report", report)
    matrix_sync_ready.monitor(_child(), tmp_path / "absent", "worker-a", attempts=2, interval=0)
    report.assert_called_once_with("worker-a", "this-start")


def test_dead_child_stops_reporting(tmp_path, monkeypatch):
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "this-start")
    report = Mock(return_value=True)
    monkeypatch.setattr(matrix_sync_ready, "_report", report)
    matrix_sync_ready.monitor(_child(alive=False), tmp_path / "absent", "worker-a", attempts=5, interval=0)
    report.assert_not_called()
