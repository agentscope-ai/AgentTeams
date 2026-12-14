"""Handoff requester-route propagation (Phase B chain finding, 2026-11-17) - RETIRED.

The function under test (_handoff_requester_route in
plugins/agentteams-teamharness/adapters/qwenpaw/plugin.py) was deleted
with the whole bundle qwenpaw adapter by upstream #1693 (028ccfce6,
2026-11-23); the file it loads no longer exists, so these four
assertions failed with FileNotFoundError.

The route semantics survive in a different mechanism: the handoff's
requester route now travels inside the Matrix event content as
org.agentteams.requester_route, is lifted into the event meta as
teamharness_requester_route by
qwenpaw/adapters/matrix/agentteams_matrix/channel.py (payload meta
construction, line ~3351), and is bound into the teamharness adapter's
_requester_route ContextVar by qwenpaw/adapters/teamharness/plugin.py
(line ~1138). The agentteams-matrix suite already asserts the new
mechanism (test_stage_packets.py checks
meta["teamharness_requester_route"]["target_session"];
test_qwenpaw_reload_delivery.py checks the round-trip).

This module is skipped (not deleted) so the Phase B chain finding and
its original assertions stay visible in-tree; deleting this tracked
file is part of the tracked-source cleanup batch pending user
confirmation.
"""

import pytest

pytest.skip(
    "superseded by upstream #1693 (028ccfce6): the bundle qwenpaw adapter "
    "and its _handoff_requester_route function were deleted; the requester "
    "route now travels as org.agentteams.requester_route in the event "
    "content (see module docstring for the new mechanism and its coverage)",
    allow_module_level=True,
)
