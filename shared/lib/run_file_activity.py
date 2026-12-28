"""Optional run-block metadata for native file mutations. Never read file contents."""
import json
import os
import re
import stat
import struct
import subprocess
import sys
import time
from contextvars import ContextVar
from functools import lru_cache
from itertools import islice
from pathlib import Path
from weakref import finalize

from run_progress import progress_value as bounded


task_output = ContextVar('agentteams_task_output', default=None)


def branch_source(root, branch):
    """Read local creation evidence only. An upstream can change independently."""
    deadline = time.monotonic() + 0.4

    def git(*args):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return []
        try:
            result = subprocess.run(['git', '-C', str(root), *args], capture_output=True,
                                    text=True, timeout=remaining, check=False, env={**os.environ, 'LC_ALL': 'C'})
        except subprocess.TimeoutExpired:
            return []
        return result.stdout.splitlines() if not result.returncode else []

    history = git('reflog', 'show', '-n', '256', '--format=%H %gd %gs', '--date=unix', 'refs/heads/' + branch)
    if not history:
        return None
    commit, _, rest = history[-1].partition(' ')
    ref, _, message = rest.partition(' ')
    if not message.startswith('branch: Created from '):
        return None
    source = message.removeprefix('branch: Created from ')
    if source == 'HEAD':
        stamp = ref.rsplit('@', 1)[-1]
        suffix = ' to ' + branch
        prefix = f'{commit} HEAD@{stamp} checkout: moving from '
        origins = [row[len(prefix):-len(suffix)] for row in
                   git('reflog', 'show', '-n', '256', '--format=%H %gd %gs', '--date=unix', 'HEAD')
                   if row.startswith(prefix) and row.endswith(suffix)]
        if len(origins) != 1:
            return None
        source = origins[0]
    if source == branch or re.fullmatch('[0-9a-f]{7,64}', source):
        return None
    refs = git('rev-parse', '--symbolic-full-name', '--verify', '--end-of-options', source)
    if len(refs) == 1 and refs[0].startswith(('refs/heads/', 'refs/remotes/')):
        return refs[0].removeprefix('refs/heads/').removeprefix('refs/remotes/')
    return None


def checkout(directory):
    return subprocess.run(
        ['git', '-C', str(directory), 'rev-parse', '--show-toplevel', '--abbrev-ref', 'HEAD'],
        capture_output=True, text=True, timeout=0.4, check=False)


def file_activity(raw, project=None, source_for=branch_source, lookup=checkout):
    """Use only the native project context. The Matrix process cwd may be unrelated."""
    if not isinstance(raw, str) or not raw or len(raw) > 4096:
        return None
    path = Path(raw)
    if not path.name or '..' in path.parts or re.search(r'[\x00-\x1f]', raw):
        return None
    info = {'path': path.name}
    if project and Path(project).is_absolute():
        root = Path(project)
        path = root / path
        if path.is_relative_to(root):
            info.update(path=str(path.relative_to(root)), workspace=root.name)
    if not path.is_absolute():
        return bounded({'path': str(path)})
    directory = path.parent
    while directory != directory.parent and not directory.is_dir():
        directory = directory.parent
    try:
        result = lookup(directory)
        lines = result.stdout.splitlines()
        if lines and Path(lines[0]).is_absolute():
            root = Path(lines[0])
            # Git canonicalizes directory symlinks (e.g. /tmp on macOS).
            relative = (Path(os.path.realpath(path.parent)) / path.name).relative_to(root)
            info.update(path=str(relative), workspace=root.name)
            if not result.returncode and len(lines) == 2:
                info['branch'] = lines[1] if lines[1] != 'HEAD' else 'detached HEAD'
                if lines[1] != 'HEAD':
                    source = source_for(root, lines[1])
                    if source:
                        info['base_branch'] = source
            elif result.returncode:
                branch = subprocess.run(['git', '-C', str(directory), 'symbolic-ref', '--short', 'HEAD'],
                                        capture_output=True, text=True, timeout=0.4, check=False)
                if not branch.returncode:
                    info['branch'] = branch.stdout.strip()
    except (OSError, ValueError, subprocess.TimeoutExpired):
        pass
    return bounded(info)


def text_layout(arguments):
    """Describe a bounded prefix of a text write without publishing its contents."""
    for name in ('content', 'new_text', 'new_string', 'new_str', 'text'):
        value = arguments.get(name)
        if isinstance(value, str) and value:
            lines = value.count('\n') + int(not value.endswith('\n'))
            widths = [min(120, len(match[0].rstrip('\r')))
                      for match in islice(re.finditer(r'(?m)^[^\n]*', value), min(24, lines))]
            return {'line_count': lines, 'line_widths': widths}
    return {}


class _WriteEvents:
    """Optional Linux evidence for writes hidden by restoring the timestamp."""

    # File watches have no variable-length name. Never subscribe to a directory
    # tree, capture file contents, or depend on an event loop while the tool runs.
    _event = struct.Struct("iIII")
    _modify = 0x00000002
    _dont_follow = 0x02000000

    @classmethod
    def open(cls):
        if sys.platform != 'linux':
            return None
        try:
            import ctypes
            libc = ctypes.CDLL(None)
            add = libc.inotify_add_watch
            fd = libc.inotify_init1(os.O_NONBLOCK | os.O_CLOEXEC)
        except (ImportError, AttributeError, OSError):
            return None
        return cls(fd, add) if fd >= 0 else None

    def __init__(self, fd, add):
        self.fd = fd
        self.close = finalize(self, os.close, fd)
        self.add = add
        self.paths = {}

    def track(self, parent, name, path):
        # Resolve relative to the scanned directory, never follow a swapped link.
        target = os.fsencode(f'/proc/self/fd/{parent}/{name}')
        wd = self.add(self.fd, target, self._modify | self._dont_follow)
        if wd >= 0:
            self.paths[wd] = path

    def modified(self):
        # A single bounded nonblocking read. Fall back to the metadata diff
        # when the queue is full, unavailable or contains unexpected records.
        limit = 1024 * self._event.size
        try:
            data = os.read(self.fd, limit)
        except OSError:
            return set()
        if len(data) == limit or len(data) % self._event.size:
            return set()
        paths = set()
        for wd, mask, _, length in self._event.iter_unpack(data):
            if length or wd not in self.paths:
                return set()
            if mask & self._modify:
                paths.add(self.paths[wd])
        return paths


class OutputChanges:
    """Observe metadata in one isolated task output directory, never shell text."""

    def __init__(self, root):
        self.root = Path(root)
        self.disabled = not self.root.is_absolute() or self.root == self.root.parent
        self.active = set()
        self.before = None
        self.events = None

    def _scan(self, events=None):
        if self.disabled:
            return None
        deadline = time.monotonic() + 0.015
        files = {}
        count = 0
        flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW

        def visit(parent, name, prefix, depth):
            nonlocal count
            if depth > 16:
                self.disabled = True
                return
            fd = os.open(name, flags, dir_fd=parent)
            try:
                with os.scandir(fd) as entries:
                    for entry in entries:
                        count += 1
                        if count > 512:
                            self.disabled = True
                            return
                        if time.monotonic() >= deadline:
                            # Drop this scan without disabling subsequent commands.
                            raise TimeoutError
                        child = entry.name
                        if child.startswith('.') or child.endswith(('~', '.tmp', '.pyc', '.swp')):
                            continue
                        info = entry.stat(follow_symlinks=False)
                        path = prefix + child
                        if stat.S_ISDIR(info.st_mode):
                            if child not in {'node_modules', '__pycache__', 'vendor', 'target', 'dist', 'build'}:
                                visit(fd, child, path + '/', depth + 1)
                                if self.disabled:
                                    return
                        elif stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
                            files[path] = (info.st_ino, info.st_size, info.st_mtime_ns)
                            if events:
                                events.track(fd, child, path)
            finally:
                os.close(fd)

        try:
            visit(None, self.root, '', 0)
            return None if self.disabled else files
        except (OSError, ValueError):
            return None

    def start(self, key, *, command):
        # Overlapping commands or native edits cannot be attributed safely.
        if key in self.active:
            return
        if self.events:
            self.events.close()
        single = command and not self.active and not self.disabled
        self.events = _WriteEvents.open() if single else None
        self.before = self._scan(self.events) if single else None
        if self.events and not self.before:
            self.events.close()
            self.events = None
        self.active.add(key)

    def finish(self, key, *, succeeded, observed=()):
        if key not in self.active:
            return []
        self.active.remove(key)
        before, self.before = self.before, None
        events, self.events = self.events, None
        try:
            written = events.modified() if events and succeeded else set()
        finally:
            if events:
                events.close()
        if before is None or not succeeded:
            return []
        after = self._scan()
        if after is None:
            return []
        changed = [path for path, value in after.items() if before.get(path) != value or path in written or path in observed]
        # The workbench follows the last target in a multi-file receipt.
        return sorted(changed, key=lambda p: (after[p][-1], p))[-32:]


def attach(block, targets):
    if targets:
        block['file_activity'] = dict(targets[0])
        if len(targets) > 1:
            block['additional_files'] = targets[1:]


class FileActivity:
    """One instance per run. Adapters supply the native target and trusted root."""

    def __init__(self):
        self.source_for = lru_cache(maxsize=32)(branch_source)

        self.observer = None

    def observe(self, block, root=None, *, command):
        """Attach confirmed output paths only to the matching successful receipt."""
        root = root or task_output.get()
        if not root:
            return
        try:
            if not self.observer or self.observer.root != Path(root):
                self.observer = self.watch_output(root)
            watch = self.observer
            key = block.get('tool_call_id')
            if not watch or not key:
                return
            if block.get('status') == 'running':
                if key not in watch.active:
                    args = block.get('arguments')
                    detached = isinstance(args, dict) and any(args.get(k) for k in
                        ('run_in_background', 'background', 'detached'))
                    watch.start(key, command=command and not detached)
                return
            paths = watch.finish(key, succeeded=block.get('status') == 'succeeded')
            if paths:
                attach(block, self.snapshots(paths, root))
        except (ValueError, TypeError, OSError):
            self.observer = None

    def watch_output(self, root):
        return OutputChanges(root) if root and os.scandir in os.supports_fd and os.open in os.supports_dir_fd else None

    def snapshots(self, paths, project=None):
        # Share Git probes only inside a single tool call. A later call may switch branches.
        deadline = time.monotonic() + 0.4

        @lru_cache(maxsize=32)
        def lookup(directory):
            if time.monotonic() >= deadline:
                raise TimeoutError()
            return checkout(directory)

        targets = []
        for path in islice(paths, 32):
            info = self.snapshot(path, project, lookup=lookup)
            if info and info not in targets:
                targets.append(info)
        # Changes arrive oldest first. Keep the newest complete records
        # under the same byte budget without reordering the displayed paths.
        remaining = 8192
        kept = []
        for info in reversed(targets):
            size = len(json.dumps(info))
            if size <= remaining:
                remaining -= size
                kept.append(info)
        return kept[::-1]

    def snapshot(self, path, project=None, truncated_input=None, *, lookup=checkout):
        try:
            info = file_activity(path, project, self.source_for, lookup)
            if not info or not info.get('path'):
                return None
            if truncated_input:
                info.update(text_layout(truncated_input))
            return info
        except (OSError, ValueError, TypeError, subprocess.SubprocessError):
            return None


if __name__ == '__main__':
    # Baselines are local to a native invocation and never enter Matrix.
    request = json.load(sys.stdin)
    files = FileActivity()
    project = request.get('project')
    op = request.get('operation')
    if op in ('before', 'observe'):
        from run_write_ticket import retain
        watch = files.watch_output(project)
        result = None
        if watch:
            watch.start('shell', command=True)
            if watch.before is not None:
                result = {'files': watch.before, 'ticket': None}
                try:
                    result['ticket'] = retain(watch.events, sorted(watch.before))
                except OSError:
                    pass
                if op == 'observe':
                    result = {'order': sorted(watch.before), 'ticket': result['ticket']}
    elif op == 'collect':
        from run_write_ticket import collect
        result = list(collect(request.get('ticket'), request.get('paths', [])))
    elif op == 'after':
        result = {}
        watch = files.watch_output(project)
        if watch and isinstance(request.get('before'), dict):
            from run_write_ticket import collect
            baseline = request['before']
            prior = baseline['files'] if isinstance(baseline.get('files'), dict) else baseline
            watch.before = {path: tuple(value) for path, value in prior.items()}
            observed = collect(baseline.get('ticket'), sorted(prior))
            watch.active.add('shell')
            attach(result, files.snapshots(watch.finish('shell', succeeded=True, observed=observed), project))
    elif op == 'paths':
        result = {}
        attach(result, files.snapshots(request['paths'], project))
    else:
        result = files.snapshot(request.get('path'), project)
    print(json.dumps(result))
