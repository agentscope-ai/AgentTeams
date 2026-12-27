import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from types import SimpleNamespace

import sys
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'lib'))
import task_output_snapshot as outputs


class OutputTests(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.env = dict(TEAMHARNESS_SHARED_DIR=str(root), AGENTTEAMS_STORAGE_PREFIX='qa/test',
                        AGENTTEAMS_QODER_SUBSCRIPTION='1')
        self.enterContext(patch.dict(os.environ, self.env))
        self.work = root / 'tasks/exec-1/workspace'
        self.work.mkdir(parents=True)
        self.cp = {'artifacts': []}
        self.identity = dict(team_id='team', task_id='exec-1')
        self.storage = {}
        def mc(args, **kwargs):
            if args[1] == 'pipe':
                self.storage[args[2]] = kwargs['input']
            else:
                return SimpleNamespace(stdout=self.storage[args[2]])
        self.enterContext(patch.object(outputs.subprocess, 'run', side_effect=mc))

    def save(self):
        outputs.save(self.identity, self.cp)

    def restore(self):
        return outputs.restore('team', 'exec-1', self.cp)

    def test_antigravity_codex_antigravity(self):
        os.environ.pop('AGENTTEAMS_QODER_SUBSCRIPTION')
        os.environ.update(AGENTTEAMS_OTEL_RUNTIME='antigravity', AGENTTEAMS_AGENT_ROLE='worker')
        (self.work/'first.md').write_text('first')
        self.save()
        self.assertEqual(len(self.cp['artifacts']), 1)
        with tempfile.TemporaryDirectory() as codex, tempfile.TemporaryDirectory() as returned:
            os.environ.update(AGENTTEAMS_OTEL_RUNTIME='codex', TEAMHARNESS_SHARED_DIR=codex)
            self.assertEqual(self.restore(), ['first.md'])
            (Path(codex)/'tasks/exec-1/workspace/second.md').write_text('second')
            self.save()
            os.environ.update(AGENTTEAMS_OTEL_RUNTIME='antigravity', TEAMHARNESS_SHARED_DIR=returned)
            with patch.object(os, 'geteuid', return_value=0), patch.object(os, 'fchown') as assign:
                self.assertEqual(self.restore(), ['first.md', 'second.md'])
                self.assertEqual(assign.call_count, 5)
                assign.reset_mock()
                self.restore()
                assign.assert_not_called()
            for name in ('first', 'second'):
                self.assertEqual((Path(returned)/'tasks/exec-1/workspace'/f'{name}.md').read_text(), name)

    def test_antigravity_manager_does_not_start_snapshot(self):
        os.environ.pop('AGENTTEAMS_QODER_SUBSCRIPTION')
        os.environ.update(AGENTTEAMS_OTEL_RUNTIME='antigravity', AGENTTEAMS_AGENT_ROLE='manager')
        (self.work/'draft.md').write_text('local')
        self.save()
        self.assertFalse(self.storage)

    def test_round_trip(self):
        first = self.work/'one.md'
        first.write_text('中文')
        self.save()
        self.save()
        self.assertEqual(len(self.cp['artifacts']), 1)
        first.unlink()
        os.environ.pop('AGENTTEAMS_QODER_SUBSCRIPTION')
        self.assertEqual(self.restore(), ['one.md'])
        self.assertEqual(first.read_text(), '中文')
        (self.work/'two.csv').write_text('x,y')
        self.save()
        self.assertEqual(len(self.cp['artifacts']), 2)
        self.work.rename(self.work.parent/'old')
        self.assertEqual(self.restore(), ['one.md', 'two.csv'])
        self.assertEqual(first.read_text(), '中文')

    def test_reject_stale_and_wrong_scope(self):
        dest = self.work/'x.md'
        dest.write_text('a')
        self.save()
        dest.write_text('b')
        with self.assertRaises(ValueError):
            self.restore()
        self.assertEqual(dest.read_text(), 'b')
        with self.assertRaises(ValueError):
            outputs.restore('other', 'exec-1', self.cp)
        self.storage[next(iter(self.storage))] = b'{}'
        with self.assertRaises(ValueError):
            self.restore()

    def test_no_private_or_linked_files(self):
        private = self.work/'.secret.txt'
        private.write_text('secret')
        (self.work/'link.md').symlink_to(private)
        os.link(private, self.work/'hard.md')
        (self.work/'auth.json').write_text('private')
        self.save()
        self.assertFalse(self.storage)
        regular = self.work/'file.md'
        regular.write_text('ok')
        self.save()
        regular.unlink()
        regular.symlink_to(private)
        with self.assertRaises(OSError):
            self.restore()
        self.assertEqual(private.read_text(), 'secret')

    def test_drop_stale_snapshot_on_overflow(self):
        f = self.work/'one.md'
        f.write_text('a')
        self.save()
        f.write_bytes(b'x' * (outputs.LIMIT + 1))
        self.save()
        f.unlink()
        self.assertEqual(self.restore(), [])
        self.assertFalse(f.exists())

    def test_no_unrelated_task_upload(self):
        os.environ.pop('AGENTTEAMS_QODER_SUBSCRIPTION')
        (self.work/'one.md').write_text('a')
        self.save()
        self.assertFalse(self.storage)

    def test_fresh_home_and_legacy_artifacts(self):
        self.cp['artifacts'].append('old.txt')
        (self.work/'a.md').write_text('ready')
        self.save()
        with tempfile.TemporaryDirectory() as root:
            os.environ['TEAMHARNESS_SHARED_DIR'] = str(Path(root)/'new')
            self.assertEqual(self.restore(), ['a.md'])
            self.assertEqual((Path(root)/'new/tasks/exec-1/workspace/a.md').read_text(), 'ready')

    def test_task_directory_symlink_is_rejected(self):
        (self.work/'a.md').write_text('ready')
        self.save()
        self.work.rename(self.work.parent/'old')
        self.work.symlink_to(self.work.parent/'old')
        with self.assertRaises(OSError):
            self.restore()
