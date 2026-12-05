#!/usr/bin/env python3
"""Exercise publishing orchestration without building or contacting a registry."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import yaml

SCRIPT = Path(__file__).resolve().parents[1] / 'scripts/release/build-harness-platform.sh'

class HarnessPublicationTest(unittest.TestCase):
    def test_standard_release_uses_eight_selected_harnesses(self):
        workflow = yaml.safe_load((SCRIPT.parents[2] / '.github/workflows/publish-harnesses.yml').read_text())
        script = workflow['jobs']['prepare']['steps'][0]['run']
        expected = ['qwenpaw', 'hermes', 'deepseek', 'openhuman', 'codex', 'claudecode', 'antigravity', 'qoder', 'pi']
        self.assertIn("runtimes='" + json.dumps(expected, separators=(',', ':')) + "'", script)
        options = workflow[True]['workflow_dispatch']['inputs']['runtime']['options']
        self.assertIn('antigravity', options)
        self.assertRegex(workflow['env']['ANTIGRAVITY_REF'], r'^[a-f0-9]{40}$')
        self.assertNotIn('opencode', options)
        self.assertIn('qoder', options)
        self.assertRegex(workflow['env']['QODER_REF'], r'^[a-f0-9]{40}$')
        self.assertEqual(options[-1], 'openclaw')

    def test_docker_manifest_list_uses_verified_child_labels(self):
        workflow = yaml.safe_load((SCRIPT.parents[2] / '.github/workflows/publish-harnesses.yml').read_text())
        script = next(step['run'] for step in workflow['jobs']['publish']['steps'] if 'run' in step)
        self.assertNotIn('--annotation', script)
        verify = script.index('verify-harness-image.sh "$locked" "$GITHUB_SHA" "$VERSION"')
        publish = script.index('imagetools create -t "$final" "$locked"')
        self.assertLess(verify, publish)
        self.assertIn('verify-harness-image.sh "$final"', script[publish:])

    def test_staging_only_build_cannot_publish_release_tags(self):
        workflow = yaml.safe_load((SCRIPT.parents[2] / '.github/workflows/publish-harnesses.yml').read_text())
        inputs = workflow[True]['workflow_dispatch']['inputs']
        self.assertEqual(inputs['publish']['type'], 'boolean')
        self.assertTrue(inputs['publish']['default'])
        self.assertEqual(workflow['jobs']['publish']['if'], 'inputs.publish')

    def exercise(self, runtime, fail_smoke=False, fail_harness_smoke=False, bwrap=False):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            log = root / 'calls.jsonl'
            tool = '#!' + sys.executable + '''
import json, os, sys
with open(os.environ['CALL_LOG'], 'a') as out:
    out.write(json.dumps([os.path.basename(sys.argv[0]), *sys.argv[1:]]) + '\\n')
if os.path.basename(sys.argv[0]) == 'git': print('candidate-sha')
if '/usr/bin/bwrap' in ' '.join(sys.argv) and sys.argv[1:2] == ['run']: print(os.environ.get('BWRAP', '0'))
if 'QODER_MODEL_ROUTE=gateway' in sys.argv: sys.exit(64)
if sys.argv[1:3] == ['run', '-d']: print('offline-test-container')
if '/opt/at/account.py' in sys.argv: print(json.dumps({'authenticated': False}))
if os.environ.get('FAIL_SMOKE') == '1' and sys.argv[1:2] == ['run']: sys.exit(9)
if os.environ.get('FAIL_HARNESS_SMOKE') == '1' and sys.argv[1:4] == ['-C', 'deepseek-harness', 'smoke']: sys.exit(10)
'''
            for name in ['docker', 'make', 'git']:
                (root / name).write_text(tool)
                (root / name).chmod(0o755)
            if runtime == 'qoder':
                (root / 'qoder-harness/tests').mkdir(parents=True)
                (root / 'qoder-harness/tests/test_account.py').touch()
                (root / 'scripts').symlink_to(SCRIPT.parents[1], target_is_directory=True)
            if runtime == 'antigravity':
                (root / 'antigravity-harness').mkdir()
                (root / 'antigravity-harness/test_startup.sh').write_text('docker run "$1" startup\n')
            env = {**os.environ, 'PATH': str(root) + ':' + os.environ['PATH'],
                   'BWRAP': str(int(bwrap)), 'CALL_LOG': str(log), 'REGISTRY': 'registry.test',
                   'RELEASE_VERSION': 'v1.2.7', 'FAIL_SMOKE': str(int(fail_smoke)),
                   'FAIL_HARNESS_SMOKE': str(int(fail_harness_smoke))}
            result = subprocess.run(['bash', str(SCRIPT), runtime, 'candidate-arm64',
                                     'linux/arm64', 'registry.test/controller@sha256:123'],
                                    env=env, capture_output=True, text=True,
                                    cwd=root if runtime in ('antigravity', 'qoder') else None)
            calls = [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []
            return result.returncode, calls

    def test_qoder_uses_bundled_cli_offline(self):
        code, calls = self.exercise('qoder')
        self.assertEqual(code, 0)
        self.assertTrue(any(call[-1] == 'qoder-harness' and 'at=.' in call for call in calls))
        self.assertTrue(any('none' in call and '/opt/at/qodercli' in call for call in calls))
        self.assertTrue(any('QODER_MODEL_ROUTE=gateway' in call and 'none' in call for call in calls))
        actions = [call[-2] for call in calls if '/opt/at/account.py' in call]
        self.assertEqual(actions, ['status', 'cancel', 'logout', 'status'])
        self.assertTrue(any('10301:10301' in call and '/run/qoder-account.sock' in call[-1] for call in calls))

    def test_antigravity_uses_isolated_cli_smoke(self):
        code, calls = self.exercise('antigravity')
        self.assertEqual(code, 0)
        self.assertTrue(any(call[-1] == 'antigravity-harness' and 'at=.' in call for call in calls))
        self.assertTrue(any(call[-1] == 'startup' for call in calls[:-1]))
        self.assertTrue(any('project_runner.py' in call[-1] and 'bwrap' in call[-1]
                            for call in calls[:-1]))
        self.assertTrue(any('none' in call and '/var/lib/antigravity' in call and
                            'test_offline.py' in call[-1] for call in calls[:-1]))
        self.assertEqual(calls[-1][:2], ['docker', 'push'])

    def test_all_supported_names_and_smoke_before_push(self):
        for runtime in ['openclaw', 'qwenpaw', 'hermes', 'deepseek', 'openhuman', 'codex', 'claudecode', 'antigravity', 'qoder', 'pi']:
            with self.subTest(runtime=runtime):
                code, calls = self.exercise(runtime)
                self.assertEqual(code, 0)
                self.assertEqual(calls[-1], ['docker', 'push',
                    f'registry.test/agentteams/agentteams-harness-{runtime}:candidate-arm64'])
                self.assertTrue(any(c[:2] == ['docker', 'run'] for c in calls[:-1]))
                self.assertIn('--label io.agentteams.harness.version=v1.2.7', ' '.join(
                    arg for call in calls for arg in call))
                self.assertNotIn('agentteams-manager', json.dumps(calls))

    def test_deepseek_requires_the_harness_smoke_before_push(self):
        smoke = ['make', '-C', 'deepseek-harness', 'smoke',
                 'IMAGE=registry.test/agentteams/agentteams-harness-deepseek', 'VERSION=candidate-arm64']
        code, calls = self.exercise('deepseek')
        self.assertEqual(code, 0)
        self.assertEqual(calls[-2], smoke)
        code, calls = self.exercise('deepseek', fail_harness_smoke=True)
        self.assertEqual(code, 10)
        self.assertEqual(calls[-1], smoke)
        self.assertFalse(any(c[:2] == ['docker', 'push'] for c in calls))

    def test_pi_runs_the_in_image_smoke_before_push(self):
        smoke = ['make', '-C', 'pi-harness', 'smoke-image',
                 'IMAGE=registry.test/agentteams/agentteams-harness-pi', 'VERSION=candidate-arm64']
        code, calls = self.exercise('pi')
        self.assertEqual(code, 0)
        self.assertEqual(calls[-2], smoke)
        self.assertEqual(calls[-1], ['docker', 'push',
            'registry.test/agentteams/agentteams-harness-pi:candidate-arm64'])

    def test_openclaw_uses_the_last_compatibility_base(self):
        code, calls = self.exercise('openclaw')
        self.assertEqual(code, 0)
        build = next(call for call in calls if call[0] == 'make')
        self.assertIn('OPENCLAW_BASE_VERSION=v1.2.8', build)

    def test_label_follows_helper_in_each_image(self):
        for runtime in ['codex', 'hermes']:
            for present in [False, True]:
                with self.subTest(runtime=runtime, present=present):
                    code, calls = self.exercise(runtime, bwrap=present)
                    self.assertEqual(code, 0)
                    self.assertTrue(any('io.agentteams.harness.bwrap=' + str(int(present)) in c for c in calls))

    def test_failed_smoke_never_pushes(self):
        code, calls = self.exercise('qwenpaw', fail_smoke=True)
        self.assertNotEqual(code, 0)
        self.assertFalse(any(c[:2] == ['docker', 'push'] for c in calls))

    def test_codex_source_build_uses_the_same_controller(self):
        code, calls = self.exercise('codex')
        self.assertEqual(code, 0)
        source_build = next(call for call in calls if call[:2] == ['docker', 'build'] and call[-1] == 'codex-harness')
        self.assertIn('AGENTTEAMS_CONTROLLER_IMAGE=registry.test/controller@sha256:123', source_build)

    def test_unknown_runtime_never_builds_or_pushes(self):
        code, calls = self.exercise('unknown')
        self.assertNotEqual(code, 0)
        self.assertFalse(any(c[0] in ['make', 'docker'] for c in calls))

if __name__ == '__main__':
    unittest.main()
