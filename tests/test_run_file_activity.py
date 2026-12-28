import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import run_file_activity as activity


class FileActivityTests(unittest.TestCase):
    def test_depth_limit_still_disables_observer(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory).resolve()
            watch = activity.FileActivity().watch_output(root)
            if not watch:
                self.skipTest('directory descriptors unavailable')
            root.joinpath(*(['x'] * 17)).mkdir(parents=True)
            with patch.object(activity.time, 'monotonic', return_value=0):
                watch.start('deep', command=True)
            self.assertEqual(watch.finish('deep', succeeded=True), [])
            (root / 'x').rename(root / '.ignored')
            watch.start('next', command=True)
            (root / 'new').write_text('current')
            self.assertEqual(watch.finish('next', succeeded=True), [])

    def test_timed_out_snapshot_does_not_poison_later_commands(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory).resolve()
            watch = activity.FileActivity().watch_output(root)
            if not watch:
                self.skipTest('directory descriptors unavailable')
            watch.start('slow', command=True)
            (root / 'old').write_text('previous')
            with patch.object(activity.time, 'monotonic', side_effect=[0, 1]):
                self.assertEqual(watch.finish('slow', succeeded=True), [])
            watch.start('next', command=True)
            (root / 'new').write_text('current')
            self.assertEqual(watch.finish('next', succeeded=True), ['new'])

    def test_same_time_batch_orders_paths_before_truncating(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory).resolve()
            watch = activity.FileActivity().watch_output(root)
            if not watch:
                self.skipTest('requires fd observation')
            watch.start('batch', command=True)
            names = [f'f{i:02d}' for i in range(38)] + ['中文', 'Ａ', '𐐀']
            for name in reversed(names):
                (root / name).touch()
                os.utime(root / name, (1700000000, 1700000000))
            (root / '00-newest').touch()
            os.utime(root / '00-newest', (1700000001, 1700000001))
            self.assertEqual(watch.finish('batch', succeeded=True), names[-31:] + ['00-newest'])

    def test_tool_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory).resolve()
            files = activity.FileActivity()
            if not files.watch_output(root):
                self.skipTest('requires fd observation')
            block = dict(tool_call_id='cmd', status='running')
            files.observe(block, root, command=True)
            for path in ('a', 'b'):
                (root / path).write_text('private content')
            files.observe(block, root, command=True)
            block.update(status='succeeded')
            files.observe(block, root, command=True)
            self.assertEqual({block['file_activity']['path'], block['additional_files'][0]['path']}, {'a', 'b'})
            self.assertNotIn('private content', json.dumps(block))
            for flag in ('background', 'run_in_background'):
                block = dict(tool_call_id=flag, status='running', arguments={flag: True})
                files.observe(block, root, command=True)
                (root / flag).touch()
                block.update(status='succeeded')
                files.observe(block, root, command=True)
                self.assertNotIn('file_activity', block)

    def test_command_scope_and_overlap(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory).resolve()
            watch = activity.FileActivity().watch_output(root)
            if not watch:
                self.skipTest('requires fd-based observation')
            watch.start('cmd', command=True)
            (root / '.scratch').mkdir()
            (root / '.scratch/temp.py').write_text('ignore')
            (root / 'link').symlink_to(root.parent)
            (root / 'module.py').write_text('one')
            self.assertEqual(watch.finish('cmd', succeeded=True), ['module.py'])
            watch.start('read', command=True)
            self.assertEqual(watch.finish('read', succeeded=True), [])
            watch.start('a', command=True)
            watch.start('b', command=False)
            (root / 'module.py').write_text('changed')
            self.assertEqual(watch.finish('b', succeeded=True), [])
            self.assertEqual(watch.finish('a', succeeded=True), [])
            watch.start('edit', command=True)
            (root / 'module.py').write_text('updated again')
            self.assertEqual(watch.finish('edit', succeeded=True), ['module.py'])
            self.assertEqual(watch.finish('edit', succeeded=True), [])

    @unittest.skipUnless(sys.platform == 'linux', 'requires Linux write events')
    def test_restored_mtime_only_reports_the_written_file(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory)
            folder = root / '输出'
            folder.mkdir()
            for name in ('changed', 'read', 'attr', 'opened', 'clock', '.hidden', 'ignored.tmp'):
                (folder / name).write_text('before')
                os.utime(folder / name, (100, 100))
            watch = activity.OutputChanges(root)
            watch.start('cmd', command=True)
            for name in ('changed', '.hidden', 'ignored.tmp'):
                (folder / name).write_text('inside')
                os.utime(folder / name, (100, 100))
            (folder / 'read').read_bytes()
            (folder / 'attr').chmod(0o400)
            (folder / 'opened').open('r+b').close()
            os.utime(folder / 'clock', (100, 100))
            self.assertEqual(watch.finish('cmd', succeeded=True), ['输出/changed'])
            watch.start('next', command=True)
            self.assertEqual(watch.finish('next', succeeded=True), [])

    def test_write_events_do_not_survive_failure_overlap_or_removal(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory)
            path = root / 'a'
            path.write_text('before')
            watch = activity.OutputChanges(root)
            for kind in ('failed', 'overlap', 'removed'):
                watch.start(kind, command=True)
                path.write_text('inside')
                if kind == 'overlap':
                    watch.start('edit', command=False)
                    self.assertEqual(watch.finish('edit', succeeded=True), [])
                if kind == 'removed':
                    path.unlink()
                self.assertEqual(watch.finish(kind, succeeded=kind != 'failed'), [])
                watch.start('clean', command=True)
                self.assertEqual(watch.finish('clean', succeeded=True), [])

    def test_event_limit_keeps_metadata_fallback(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory)
            path = root / 'file'
            path.write_text('a')
            watch = activity.OutputChanges(root)
            with patch.object(activity._WriteEvents, 'open', return_value=None):
                watch.start('cmd', command=True)
                path.write_text('new size')
                self.assertEqual(watch.finish('cmd', succeeded=True), ['file'])

    @unittest.skipUnless(sys.platform == 'linux', 'requires Linux write events')
    def test_write_watch_is_released_on_overlap_and_failure(self):
        with tempfile.TemporaryDirectory() as directory:
            root = activity.Path(directory)
            (root / 'file').touch()
            watch = activity.OutputChanges(root)
            watch.start('first', command=True)
            events = watch.events
            watch.start('overlap', command=True)
            self.assertFalse(events.close.alive)
            watch.finish('first', succeeded=True)
            watch.finish('overlap', succeeded=True)
            watch.start('second', command=True)
            events = watch.events
            watch.finish('second', succeeded=False)
            self.assertFalse(events.close.alive)

    def test_one_checkout_probe_per_directory_per_patch(self):
        with tempfile.TemporaryDirectory() as root:
            def git(*args):
                subprocess.run(['git', '-C', root, *args], check=True, capture_output=True)

            git('init', '-b', 'main')
            git('-c', 'user.name=Test', '-c', 'user.email=test@example.invalid',
                'commit', '--allow-empty', '-m', 'initial')
            git('switch', '-c', 'feature', 'main')
            files = activity.FileActivity()
            with patch.object(activity, 'checkout', wraps=activity.checkout) as probe:
                targets = files.snapshots(['one', 'two', 'one', '../outside'], root)
                self.assertEqual([t['path'] for t in targets], ['one', 'two'])
                self.assertEqual(targets[0]['base_branch'], 'main')
                self.assertEqual(probe.call_count, 1)
                git('switch', 'main')
                self.assertEqual(files.snapshots(['one'], root)[0]['branch'], 'main')
                self.assertEqual(probe.call_count, 2)

    def test_bounded_batch_without_project(self):
        files = activity.FileActivity()
        self.assertEqual(len(files.snapshots(map(str, range(50)))), 32)
        targets = files.snapshots(['目录/' + '长' * 200 + str(i) for i in range(40)])
        self.assertLess(len(json.dumps(targets)), 8300)
        self.assertEqual([t['path'] for t in targets],
                         ['目录/' + '长' * 200 + str(i) for i in range(32 - len(targets), 32)])
        self.assertNotIn('branch', targets[0])

    @unittest.skipUnless(sys.platform == 'linux', 'inotify')
    def test_separate_callbacks_preserve_write_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            def query(operation, **kwargs):
                data = dict(operation=operation, project=directory, **kwargs)
                return json.loads(subprocess.check_output(
                    [sys.executable, activity.__file__], input=json.dumps(data, sort_keys=True),
                    text=True, timeout=3))

            root = activity.Path(directory)
            for name in ('z', 'attr', 'clock', 'a'):
                (root / name).write_text('abc')
                os.utime(root / name, (100, 100))
            before = query('before')
            (root / 'z').write_text('xyz')
            os.utime(root / 'z', (100, 100))
            os.utime(root / 'clock', (100, 100))
            (root / 'attr').chmod(0o400)
            report = query('after', before=before)
            self.assertEqual(report['file_activity']['path'], 'z')
            self.assertNotIn('additional_files', report)
            self.assertEqual(query('after', before=before), {})
