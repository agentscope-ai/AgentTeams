"""Carry bounded, top-level text deliverables across disposable Worker homes."""
from contextlib import contextmanager, ExitStack
import hashlib
import json
import os
import re
import stat
import subprocess
import uuid

LIMIT = 512 * 1024
MAX_FILES = 64
NAME = re.compile(r'[^./\\\x00-\x1f][^/\\\x00-\x1f]*\.(?:md|txt|csv|tsv|html|rst)', re.I)
DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


def _prefix(team, task):
    if not all(isinstance(x, str) and re.fullmatch(r'[a-zA-Z0-9_-]+', x) for x in (team, task)):
        raise ValueError("invalid Task output scope")
    return f'teams/{team}/shared/tasks/{task}/checkpoints/outputs-'


def _antigravity_worker():
    return (os.getenv('AGENTTEAMS_OTEL_RUNTIME') == 'antigravity'
            and os.getenv('AGENTTEAMS_AGENT_ROLE') == 'worker')


@contextmanager
def _workspace(task, create=False):
    with ExitStack() as stack:
        root = os.environ['TEAMHARNESS_SHARED_DIR']
        if create:
            os.makedirs(root, mode=0o700, exist_ok=True)
        fd = os.open(root, DIR)
        stack.callback(os.close, fd)
        # The Antigravity bridge restores as root before its unprivileged
        # tool process opens the outputs. Only assign newly created entries.
        owner = os.fstat(fd) if create and _antigravity_worker() and os.geteuid() == 0 else None
        for part in ('tasks', task, 'workspace'):
            created = False
            if create:
                try:
                    os.mkdir(part, 0o700, dir_fd=fd)
                    created = True
                except FileExistsError:
                    pass
            fd = os.open(part, DIR, dir_fd=fd)
            stack.callback(os.close, fd)
            if created and owner:
                os.fchown(fd, owner.st_uid, owner.st_gid)
        yield fd


def _read(fd, name):
    with os.fdopen(os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd), 'rb') as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_size > LIMIT:
            raise ValueError('unsupported Task output')
        return stream.read(LIMIT + 1).decode('utf-8')


def _url(key):
    return os.environ['AGENTTEAMS_STORAGE_PREFIX'].rstrip('/') + '/' + key


def save(identity, cp):
    if not os.getenv('TEAMHARNESS_SHARED_DIR'):
        return
    task = identity['task_id']
    if (os.getenv('AGENTTEAMS_QODER_SUBSCRIPTION') != '1' and not _antigravity_worker()
            and not any(isinstance(a, dict) and '/checkpoints/outputs-' in a.get('key', '')
                        for a in cp['artifacts'])):
        return
    prefix = _prefix(identity['team_id'], task)
    previous = [a for a in cp['artifacts'] if isinstance(a, dict) and a.get('key', '').startswith(prefix)]
    files = {}
    try:
        with _workspace(task) as fd:
            size = 0
            for name in sorted(os.listdir(fd)):
                if not NAME.fullmatch(name):
                    continue
                info = os.stat(name, dir_fd=fd, follow_symlinks=False)
                if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
                    continue
                size += info.st_size
                if size > LIMIT or len(files) >= MAX_FILES:
                    files = {}
                    break
                files[name] = _read(fd, name)
    except (FileNotFoundError, UnicodeDecodeError):
        files = {}
    if not files and not previous:
        return
    data = json.dumps(files, ensure_ascii=False, sort_keys=True).encode()
    if len(data) > LIMIT:
        if not previous:
            return
        data = b'{}'
    digest = hashlib.sha256(data).hexdigest()
    if previous and previous[-1]['sha256'] == digest:
        return
    key = prefix + digest + '.json'
    subprocess.run(['mc', 'pipe', _url(key)], input=data, capture_output=True, timeout=30, check=True)
    cp['artifacts'].append(dict(key=key, sha256=digest, size=len(data)))


def restore(team, task, cp):
    refs = [a for a in cp.get('artifacts', []) if isinstance(a, dict) and '/checkpoints/outputs-' in a.get('key', '')]
    if not refs:
        return []
    ref = refs[-1]
    digest = ref['sha256']
    key = _prefix(team, task) + digest + '.json'
    if not re.fullmatch('[a-f0-9]{64}', digest) or ref['key'] != key or not 0 < ref['size'] <= LIMIT:
        raise ValueError('invalid Task output reference')
    data = subprocess.run(['mc', 'cat', _url(key)], check=True, capture_output=True, timeout=30).stdout
    if len(data) != ref['size'] or hashlib.sha256(data).hexdigest() != digest:
        raise ValueError('Task output digest mismatch')
    files = json.loads(data)
    if not isinstance(files, dict) or len(files) > MAX_FILES or not all(
            NAME.fullmatch(k) and isinstance(v, str) for k, v in files.items()):
        raise ValueError('invalid Task output names')
    with _workspace(task, create=True) as fd:
        for name, text in files.items():
            try:
                if _read(fd, name) != text:
                    raise ValueError('Task output differs from checkpoint')
            except FileNotFoundError:
                temp = '.' + uuid.uuid4().hex
                stream = os.fdopen(os.open(temp, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600, dir_fd=fd), 'wb')
                try:
                    with stream:
                        stream.write(text.encode())
                        if _antigravity_worker() and os.geteuid() == 0:
                            owner = os.fstat(fd)
                            os.fchown(stream.fileno(), owner.st_uid, owner.st_gid)
                    os.link(temp, name, src_dir_fd=fd, dst_dir_fd=fd, follow_symlinks=False)
                finally:
                    os.unlink(temp, dir_fd=fd)
    return sorted(files)
