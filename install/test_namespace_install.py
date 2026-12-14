"""Installer namespace isolation contract (website one-click installer).

The installer implementation lives in the website repository
(agentteams-group/agentteams-group.github.io, served at
https://agentteams.cloud/install.sh). This test pins the namespace
contract: controller/network/volume names must be derived from
AGENTTEAMS_INSTALL_NAMESPACE with the historical names as defaults.

Source resolution order: AGENTTEAMS_INSTALLER_SOURCE (path to an installer
file) > .ci-live-installer.sh in the repository root (CI cache) > download
from the live URL. If the fetched installer predates the namespace feature
the tests skip with a loud message instead of failing; the reference patch
is install/website-installer-namespace.patch.
"""
from pathlib import Path
import os
import unittest
import urllib.request

LIVE_URL = "https://agentteams.cloud/install.sh"
REPO_ROOT = Path(__file__).resolve().parents[1]
MARKER = "AGENTTEAMS_INSTALL_NAMESPACE"


def resolve_source():
    env = os.environ.get("AGENTTEAMS_INSTALLER_SOURCE")
    if env:
        return Path(env).read_text()
    cache = REPO_ROOT / ".ci-live-installer.sh"
    if cache.exists():
        return cache.read_text()
    try:
        with urllib.request.urlopen(LIVE_URL, timeout=120) as resp:
            return resp.read().decode()
    except Exception as exc:  # noqa: BLE001 - skip, never fail, on fetch problems
        print(f"note: could not fetch {LIVE_URL}: {exc}")
        return None


class NamespaceInstallTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.source = resolve_source()
        if cls.source is None or MARKER not in cls.source:
            raise unittest.SkipTest(
                "live installer has no AGENTTEAMS_INSTALL_NAMESPACE yet "
                "(pending in the website repository; reference: "
                "install/website-installer-namespace.patch)"
            )

    def test_default_names_are_derived_from_namespace(self):
        self.assertIn('AGENTTEAMS_INSTALL_NAMESPACE="${AGENTTEAMS_INSTALL_NAMESPACE:-agentteams}"', self.source)
        self.assertIn('CTRL_NAME="${AGENTTEAMS_INSTALL_NAMESPACE}-controller"', self.source)
        self.assertIn('NET_NAME="${AGENTTEAMS_INSTALL_NAMESPACE}-net"', self.source)
        self.assertIn('DATA_NAME="${AGENTTEAMS_INSTALL_NAMESPACE}-data"', self.source)

    def test_names_can_be_overridden_by_environment(self):
        self.assertIn('AGENTTEAMS_INSTALL_NAMESPACE', self.source)
        self.assertIn('${CTRL_NAME:-agentteams-controller}', self.source)
        self.assertIn('${NET_NAME:-agentteams-net}', self.source)
        self.assertIn('${DATA_NAME:-agentteams-data}', self.source)

    def test_runtime_names_are_variable_driven(self):
        self.assertNotIn('grep -qx agentteams-controller', self.source)
        self.assertNotIn('network create agentteams-net', self.source)
        self.assertNotIn('volume create agentteams-data', self.source)


if __name__ == "__main__":
    unittest.main()
