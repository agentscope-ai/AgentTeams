"""Exercise Manager plugin registration without importing a full runtime."""
from pathlib import Path
import runpy
import sys
from types import ModuleType
from unittest.mock import Mock, patch


def test_manager_plugin_exposes_only_current_tools():
    plugin = Path(__file__).resolve().parents[1] / "agentteams-manager-tools/plugin.py"
    names = {"projectflow", "message", "filesync"}
    modules = {}
    for name in names:
        path = f"agentteams_manager.tools.{name}"
        modules[path] = ModuleType(path)
        setattr(modules[path], name, Mock())
    api = Mock()
    with patch.dict(sys.modules, modules):
        runpy.run_path(str(plugin))["plugin"].register(api)
    registered = [call.kwargs["tool_name"] for call in api.register_tool.call_args_list]
    assert sorted(registered) == sorted(names)
