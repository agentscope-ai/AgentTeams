import sys
import threading
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
from chatgpt_session import AuthorizationError, DIRECT, WorkerSession


def grant(value):
    return dict(access_token=value, refresh_token=value + "-refresh", scope=DIRECT, expires_in=300)


class Response:
    def __init__(self, status, body=None):
        self.status_code = status
        self.json = lambda: body
        self.read = lambda: b""
        self.iter_lines = lambda: iter(["a", "b"])

    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass


class SubscriptionTests(unittest.TestCase):
    def setUp(self):
        self.http = Mock()
        self.now = 0
        self.session = WorkerSession("client", grant("one"), self.http, clock=lambda: self.now)
        self.http.stream.return_value = Response(200, {"models": [{"slug": "test", "visibility": "list"}]})
        self.http.post.return_value = Response(200, grant("two"))

    def test_parallel_renewal(self):
        self.now = 260
        with ThreadPoolExecutor(6) as pool:
            self.assertEqual(list(pool.map(lambda _: self.session.models(), range(6))), [["test"]] * 6)
        self.http.post.assert_called_once()
        self.session.logout()
        self.assertEqual(self.http.post.call_args.kwargs["data"]["token"], "two-refresh")

    def test_logout_during_refresh(self):
        entered, release = threading.Event(), threading.Event()

        def post(url, **kwargs):
            if url.endswith("/token"):
                entered.set()
                release.wait(3)
            return Response(200, grant("two"))

        self.http.post.side_effect = post
        self.now = 300
        with ThreadPoolExecutor(2) as pool:
            request = pool.submit(self.session.models)
            self.assertTrue(entered.wait(2))
            logout = pool.submit(self.session.logout)
            self.assertTrue(self.session._closed.wait(2))
            release.set()
            with self.assertRaises(AuthorizationError):
                request.result()
            logout.result()
        self.http.stream.assert_not_called()
        self.assertEqual(self.http.post.call_args.kwargs["data"]["token"], "two-refresh")

    def test_revoke_retry_blocks_access(self):
        self.http.post.side_effect = [Response(503), Response(200)]
        with self.assertRaises(AuthorizationError):
            self.session.logout()
        with self.assertRaises(AuthorizationError):
            self.session.models()
        self.session.logout()
        self.session.logout()
        self.assertEqual(self.http.post.call_count, 2)
        self.http.stream.assert_not_called()

    def test_stream_stops_on_logout(self):
        self.http.stream.side_effect = [Response(401), Response(200)]
        stream = self.session.events(dict(input=[], model="test", store=True, max_output_tokens=30))
        self.assertEqual(next(stream), "a")
        call = self.http.stream.call_args
        self.assertEqual(call.kwargs["json"], dict(input=[], model="test", store=False, stream=True))
        self.assertEqual(call.kwargs["headers"]["Authorization"], "Bearer two")
        self.session.logout()
        with self.assertRaises(AuthorizationError):
            next(stream)

    def test_no_retry_loop(self):
        self.http.stream.return_value = Response(401)
        with self.assertRaises(AuthorizationError):
            self.session.models()
        self.assertEqual(self.http.stream.call_count, 2)
        self.http.post.assert_called_once()

    def test_missing_permission(self):
        with self.assertRaises(AuthorizationError):
            WorkerSession("client", dict(grant("one"), scope="openid"), self.http)
