import os
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "shared/lib"))
import account


class BrowserLoginTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name)
        self.http = Mock()
        self.broker = account.Broker(self.path, self.http)
        self.ticket = '1' * 32

    def test_loopback_and_ticket_binding(self):
        for bad in ['localhost', '123@external', '0', '65536', '10/path', '12?redirect=bad']:
            with self.assertRaises(ValueError):
                self.broker.action('start', self.ticket, bad)
        args = self.broker.action('start', self.ticket, '52176/dashboard')
        url = urlsplit(args['url'])
        self.assertEqual(url.hostname, 'auth.openai.com')
        params = parse_qs(url.query)
        self.assertEqual(params['redirect_uri'], ['http://127.0.0.1:52176/dashboard/subscription-callback.html'])
        self.assertNotIn('code_verifier', params)
        self.broker.action('cancel', '2'*32, '')
        with self.assertRaises(ValueError):
            self.broker.action('submit', self.ticket, 'state=bad&code=x&client_id=client')
        with self.assertRaises(ValueError):
            self.broker.action('submit', '2'*32, 'state='+params['state'][0]+'&code=x&client_id=client')
        self.broker.action('cancel', self.ticket, '')
        self.assertIsNone(self.broker.pending)
        self.http.post.assert_not_called()

    @patch('account.jwt.PyJWKClient')
    @patch('account.jwt.decode')
    def test_rotation_recreation_and_signout(self, decode, jwks):
        url = self.broker.start(self.ticket, '52176')['url']
        params = parse_qs(urlsplit(url).query)
        decode.return_value = {'sub':'user', 'nonce':params['nonce'][0]}
        tokens = dict(id_token='id', access_token='short', refresh_token='private',
                      scope=account.DIRECT, expires_in=300)
        self.http.post.return_value.json.return_value = tokens
        result = self.broker.finish(self.ticket, 'client_id=client&code=code&state='+params['state'][0])
        self.assertEqual(result, {'authenticated':True})
        self.assertEqual(self.broker.credential.stat().st_mode & 0o777, 0o600)
        self.http.post.return_value.status_code = 200
        self.http.post.return_value.json.return_value = dict(tokens, access_token='next',refresh_token='rotated')
        self.broker.session.renew()
        restored = account.Broker(self.path, self.http)
        self.assertTrue(restored.active)
        self.http.post.return_value.status_code = 503
        with self.assertRaises(account.AuthorizationError):
            restored.action('logout', self.ticket, '')
        restored = account.Broker(self.path, self.http)
        self.assertFalse(restored.active)
        self.http.post.return_value.status_code = 200
        restored.action('logout', self.ticket, '')
        self.assertEqual(self.http.post.call_args.kwargs['data']['token'], 'rotated')
        self.assertFalse(restored.credential.exists())


    def test_expired_while_stopped(self):
        account.write_private(self.broker.profile, {"client": "client"})
        account.write_private(self.broker.credential, dict(access_token="expired", refresh_token="refresh",
                                                           expires_in=300, scope=account.DIRECT))
        os.utime(self.broker.credential, (1, 1))
        restored = account.Broker(self.path, self.http)
        self.http.post.return_value.status_code = 200
        self.http.post.return_value.json.return_value = dict(access_token="renewed", expires_in=300)
        self.assertEqual(restored.session._bearer(), "renewed")
        self.http.post.assert_called_once()
        self.assertEqual(self.http.post.call_args.kwargs["data"]["grant_type"], "refresh_token")

    def test_private_loopback_key_survives_restart(self):
        restored = account.Broker(self.path, self.http)
        self.assertEqual(self.broker.local_key, restored.local_key)
        with tempfile.TemporaryDirectory() as other:
            self.assertNotEqual(self.broker.local_key, account.Broker(Path(other), self.http).local_key)
