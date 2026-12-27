"""Read registered public identities once for native Task context binding."""
import importlib.util
from pathlib import Path
import re
from urllib.parse import quote


# QwenPaw loads this file by absolute filename, without a Python package.
# Load the sibling config module in that case, not an unrelated top-level module.
if __package__:
    from .config import _load_runtime_config, _section
else:
    _spec = importlib.util.spec_from_file_location("_teamharness_roster_config", Path(__file__).with_name("config.py"))
    _config = importlib.util.module_from_spec(_spec)
    _spec.loader.exec_module(_config)
    _load_runtime_config, _section = _config._load_runtime_config, _config._section


def _leader_resource_name(legacy_team):
    team = _section(_load_runtime_config(), "team")
    # Older Controllers do not emit resourceName. Keep the old lookup in
    # that case only; never retry an invalid projected resource as a display name.
    return team.get("resourceName", legacy_team)


def _rows(payload, key):
    if not isinstance(payload, dict) or not isinstance(payload.get(key), list):
        raise ValueError("public " + key + " roster unavailable")
    rows = payload[key]
    if any(not isinstance(row, dict) or not isinstance(row.get("name"), str) or not row["name"] for row in rows):
        raise ValueError("public " + key + " roster has invalid registered identities")
    if len({row["name"] for row in rows}) != len(rows):
        raise ValueError("public " + key + " roster has duplicate registered identities")
    return rows


def _matrix_id(member):
    value = member.get("matrixUserID") or member.get("matrixUserId") or None
    if value is not None and (not isinstance(value, str) or not value.startswith("@")):
        raise ValueError("registered Matrix identity is invalid")
    return value


def roster(role, get_json, team=None):
    """Project public API data; native bindings, not model args, supply scope.

    Missing Matrix identities remain explicit for unready registered resources.
    API/shape errors propagate instead of pretending the roster is empty.
    """
    role = "leader" if role == "team_leader" else role
    if role == "manager":
        if team is not None:
            raise ValueError("Manager roster does not accept a Team override")
        teams = _rows(get_json("teams"), "teams")
        workers = _rows(get_json("workers"), "workers")
        identities = {worker["name"]: _matrix_id(worker) for worker in workers}
        return {"role": role, "teams": [
            {"team": item["name"], "description": item.get("description"),
             "leader": item.get("leaderName") or None,
             "matrix_id": identities.get(item.get("leaderName")), "phase": item.get("phase")}
            for item in teams]}
    if role == "leader":
        team = _leader_resource_name(team)
    if role != "leader" or not isinstance(team, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", team):
        raise ValueError("registered Leader Team scope required")
    record = get_json("teams/" + quote(team, safe=""))
    if not isinstance(record, dict) or record.get("name") != team:
        raise ValueError("Leader roster does not match its registered Team")
    if ("members" not in record and "workerMembers" in record
            and (record["workerMembers"] is None or record["workerMembers"] == [])):
        record = {**record, "members": []}
    members = _rows(record, "members")
    return {"role": role, "team": team, "members": [
        {"name": member["name"], "role": member.get("role"), "matrix_id": _matrix_id(member),
         **{key: member[key] for key in ("phase", "state", "runtime") if key in member}}
        for member in members]}
