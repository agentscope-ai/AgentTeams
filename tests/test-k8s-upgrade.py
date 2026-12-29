"""Offline upgrade regression tests plus a Helm contract check in helm-lint."""
import argparse
import contextlib
import io
import json
import shutil
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import yaml

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "install"))
import k8s_upgrade as upgrade

CHART = ROOT / "helm" / "agentteams"
CTRL = "agentteams-controller"
NS = "agentteams-system"


def deployment(version):
    env = {
        "AGENTTEAMS_WORKER_BACKEND": "k8s",
        "AGENTTEAMS_MANAGER_ENABLED": "true",
        "AGENTTEAMS_MANAGER_SPEC": json.dumps({"runtime": "qwenpaw", "image": "manager:" + version}),
        "AGENTTEAMS_DEFAULT_WORKER_RUNTIME": "codex",
        "AGENTTEAMS_CODEX_WORKER_IMAGE": "codex:" + version,
        "AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE": "deepseek:" + version,
        "AGENTTEAMS_WORKER_IMAGE": "openclaw:compat",
    }
    return {
        "metadata": {"uid": "release-uid", "name": CTRL, "namespace": NS,
                     "labels": {"app.kubernetes.io/version": version},
                     "annotations": {"meta.helm.sh/release-name": "agentteams",
                                     "meta.helm.sh/release-namespace": NS}},
        "spec": {"template": {"spec": {"containers": [
            {"name": "controller", "image": "controller:" + version,
             "env": [{"name": key, "value": value} for key, value in env.items()]}]}}},
    }


def agent(kind, name, **spec):
    return {"kind": kind, "metadata": {"name": name, "uid": name, "resourceVersion": "42",
            "generation": 1, "labels": {upgrade.CONTROLLER: CTRL}}, "spec": spec}


def pod(owner, image, ready=True):
    return {"metadata": {"name": owner + "-pod", "uid": owner + "-pod-id",
                         "labels": {upgrade.CONTROLLER: CTRL, upgrade.RUNTIME: "codex"},
                         "ownerReferences": [{"controller": True, "uid": owner}]},
            "spec": {"containers": [{"name": "worker", "image": image}]},
            "status": {"conditions": [{"type": "Ready", "status": str(ready)}]}}


class UpgradeTest(unittest.TestCase):
    def setUp(self):
        self.old = deployment("1.2.9")
        self.new = deployment("1.3.0")
        self.live = self.old
        self.manager = agent("Manager", "default", image="manager:1.2.9", runtime="qwenpaw")
        self.worker = agent("Worker", "dev")
        self.agents = [self.manager, self.worker, agent("Worker", "custom", image="private:1")]
        self.pods = {"default": pod("default", "manager:1.2.9"), "dev": pod("dev", "codex:1.2.9")}
        self.args = argparse.Namespace(release="agentteams", namespace=NS, version="1.3.0",
                                       timeout=30, apply=True, values=None, previous=None)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.work = Path(tmp.name)
        self.writes = []

    def command(self, binary, *cmd, stdin=None):
        if cmd == ("config", "current-context"):
            return "test"
        self.assertEqual(cmd[1:4], ("test", "-n", NS))
        action, *rest = cmd[4:]
        if action == "pull":
            self.assertEqual(rest[:3], ["agentteams", "--repo", "https://agentteams.cloud/helm-charts"])
            with tarfile.open(self.work / f"agentteams-{self.args.version}.tgz", "w:gz") as package:
                package.add(CHART / "crds", "agentteams/crds")
                package.add(CHART / "crds", "agentteams/charts/other/crds")
            return ""
        if action == "template":
            self.assertEqual(json.loads((self.work / "values.json").read_text()), {"key": "private"})
            return json.dumps(self.new)
        if action == "get":
            key = rest[0]
            if key == "values":
                return '{"key":"private"}'
            if key.startswith("deployment/"):
                return json.dumps(self.live)
            if key == "crd":
                return "{}"
            if "," in key:
                self.assertIn("agentteams.io/controller=" + CTRL, rest)
                return json.dumps({"items": self.agents})
            if key == "pods":
                name = rest[2].split("=")[-1]
                return json.dumps({"items": [self.pods[name]]})
            return json.dumps(next(a for a in self.agents if a["metadata"]["name"] == key.split("/")[1]))
        self.writes.append(action)
        if action == "apply":
            docs = list(yaml.safe_load_all(stdin))
            self.assertEqual(len(docs), len(list((CHART / "crds").glob("*.yaml"))))
            self.assertTrue(all(d["spec"]["group"] == "agentteams.io" for d in docs))
            self.assertIn("--server-side", rest)
            if len(self.writes) == 1:
                self.assertIn("--dry-run=server", rest)
        elif action == "upgrade":
            self.assertIn("--reset-values", rest)
            self.assertIn(self.work / "agentteams-1.3.0.tgz", rest)
            self.live = self.new
        elif action == "patch":
            self.assertEqual(rest[0], "managers.agentteams.io/default")
            self.assertEqual(json.loads(rest[-1]), {"metadata": {"resourceVersion": "42"},
                                                  "spec": {"image": "manager:1.3.0"}})
            self.pods["default"] = pod("default", "manager:1.3.0")
        elif action == "create":
            self.assertIn(f"/api/v1/namespaces/{NS}/pods/dev-pod/eviction", rest)
            self.assertEqual(json.loads(stdin)["deleteOptions"]["preconditions"]["uid"], "dev-pod-id")
            self.pods["dev"] = pod("dev", "codex:1.3.0")
        elif action not in ("wait", "rollout"):
            self.fail(cmd)
        return ""

    def execute(self):
        output = io.StringIO()
        with patch.object(upgrade, "run", self.command), patch.object(Path, "home", return_value=self.work), \
                contextlib.redirect_stdout(output):
            upgrade.upgrade(self.args, self.work)
        self.assertNotIn("private", output.getvalue())

    def test_upgrade_order_and_backup(self):
        self.execute()
        self.assertEqual(self.writes, ["apply", "apply", "wait", "upgrade", "rollout", "patch", "create"])
        backup, = self.work.glob("agentteams-backup-*")
        self.assertEqual(backup.stat().st_mode & 0o077, 0)
        self.assertTrue((backup / "agents.json").is_file())

    def test_preview(self):
        self.args.apply = False
        self.execute()
        self.assertFalse(self.writes)

    def test_busy_worker_blocks_before_crds(self):
        for status in ({"runningTaskCount": 1}, {"agentStatus": "running"}):
            self.worker["status"] = status
            with self.assertRaisesRegex(ValueError, "drain"):
                self.execute()
        self.assertFalse(self.writes)

    def test_ownership_and_readiness(self):
        self.assertFalse(upgrade.owned(pod("other", "image"), self.worker, CTRL))
        self.assertFalse(upgrade.owned(pod("dev", "image"), self.worker, "other"))
        self.assertFalse(upgrade.ready(pod("dev", "old"), "new"))
        self.assertFalse(upgrade.ready(pod("dev", "new", False), "new"))

    def test_custom_manager_and_current_worker_untouched(self):
        self.manager["spec"]["image"] = "custom:1"
        self.pods["dev"] = pod("dev", "codex:1.3.0")
        self.execute()
        self.assertNotIn("patch", self.writes)
        self.assertNotIn("create", self.writes)

    def test_skip_pins_and_external_workers(self):
        for spec in ({"deployMode": "Edge"}, {"deployMode": "Remote"}, {"containerManaged": False},
                     {"backendRuntime": "sandbox"}, {"image": "codex:1.2.9"}, {"state": "Sleeping"}):
            self.assertIsNone(upgrade.target_image(agent("Worker", "dev", **spec), {}, {}))

    def test_downgrade_refused(self):
        self.args.version = "1.2.8"
        with self.assertRaisesRegex(ValueError, "downgrade"):
            self.execute()
        self.assertFalse(self.writes)

    def test_unrelated_release(self):
        self.old["metadata"]["annotations"]["meta.helm.sh/release-name"] = "other"
        with self.assertRaisesRegex(ValueError, "another release"):
            self.execute()
        self.assertFalse(self.writes)

    def test_runtime_defaults(self):
        new = upgrade.defaults(self.new)
        self.assertEqual(upgrade.worker_image(new, "deepseek-harness"), "deepseek:1.3.0")
        self.assertEqual(upgrade.worker_image(new, "openclaw"), "openclaw:compat")

    def test_stop_before_next_agent_on_timeout(self):
        self.args.timeout = 0
        with self.assertRaisesRegex(ValueError, "Timeout"):
            self.execute()
        self.assertNotIn("create", self.writes)

    def test_retry_after_helm(self):
        self.args.timeout = 0
        with self.assertRaises(ValueError):
            self.execute()
        self.args.previous, = self.work.glob("agentteams-backup-*")
        self.args.timeout = 30
        self.writes.clear()
        self.execute()
        self.assertIn("patch", self.writes)

    @unittest.skipUnless(shutil.which("helm"), "Helm installed in helm-lint CI")
    def test_real_chart(self):
        rendered = upgrade.run("helm", "template", "agentteams", CHART, "--is-upgrade",
                               "--show-only", "templates/controller/deployment.yaml",
                               "--set", "credentials.llmApiKey=test,gateway.publicURL=http://localhost:18080",
                               "--set", "global.imageTag=v9.9.9")
        config = upgrade.defaults(yaml.safe_load(rendered))
        self.assertTrue(config["manager"].endswith(":v9.9.9"))
        for runtime in ("codex", "qwenpaw", "deepseek-harness", "hermes", "claudecode", "openhuman"):
            self.assertTrue(upgrade.worker_image(config, runtime).endswith(":v9.9.9"))
        upgrade.run("helm", "package", CHART, "--destination", self.work, "--version", "9.9.9")
        names = upgrade.crds(self.work / "agentteams-9.9.9.tgz")[1]
        self.assertEqual(names, sorted(p.stem for p in (CHART / "crds").glob("*.yaml")))


if __name__ == "__main__":
    unittest.main()
