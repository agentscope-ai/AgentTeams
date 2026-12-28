"""Bridge an inotify descriptor between two short-lived Linux callbacks.

Only watch indices cross the socket. An interrupted tool cannot leave a listener
behind indefinitely. No filesystem sockets, output copies, or background scans.
"""
import os
import re
import socket
import struct


def _address(key):
    return '\0agentteams-write-' + key


def _local(conn):
    cred = conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12)
    return struct.unpack('3i', cred)[1] == os.getuid()


def retain(events, files):
    if not events or not events.paths or not files:
        return None
    key = os.urandom(16).hex()
    secret = os.urandom(16)
    # This helper is only entered by the single-threaded Python CLI.
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as listener:
        listener.bind(_address(key))
        listener.listen(1)
        listener.settimeout(60)
        if os.fork():
            return [key, secret.hex()]
        try:
            keep = sorted((listener.fileno(), events.fd))
            os.closerange(0, keep[0])
            os.closerange(keep[0]+1, keep[1])
            os.closerange(keep[1]+1, 1 << 20)
            with listener.accept()[0] as conn:
                conn.settimeout(.2)
                if _local(conn) and conn.recv(17) == secret:
                    written = events.modified()
                    conn.send(bytes(int(name in written) for name in files))
        finally:
            os._exit(0)


def collect(ticket, files):
    if not isinstance(ticket, list) or len(ticket) != 2 or not all(
            isinstance(s, str) and re.fullmatch('[a-f0-9]{32}', s) for s in ticket):
        return set()
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as conn:
            conn.settimeout(.15)
            conn.connect(_address(ticket[0]))
            if _local(conn):
                conn.send(bytes.fromhex(ticket[1]))
                bits = conn.recv(513)
                if len(bits) == len(files):
                    return {p for p, value in zip(files, bits) if value == 1}
    except OSError:
        pass
    return set()
