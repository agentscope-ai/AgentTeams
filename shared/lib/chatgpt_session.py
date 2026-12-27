"""One verified Sign in with ChatGPT grant per self-hosted Worker.

Keep this object inside the owning supervisor. Only the supervisor contacts
OpenAI. Never put credentials in model configuration, argv or the workspace.
"""
from contextlib import contextmanager
import threading
import time

RESOURCE = "https://api.openai.com/v1"
ACCOUNTS = "https://auth.openai.com/api/accounts/oauth"
DIRECT = "chatgpt.tokens.use.direct"


class AuthorizationError(Exception):
    pass


class WorkerSession:
    """Accept an already verified registration. Never share across Workers."""

    def __init__(self, client_id, tokens, http, *, clock=time.monotonic, persist=None, elapsed=0):
        if not client_id or client_id == "dynamic_agent_client":
            raise AuthorizationError("missing registration")
        self._client_id = client_id
        self._http = http
        self._clock = clock
        self._persist = persist
        self._lock = threading.Lock()
        self._closed = threading.Event()
        self._refresh = None
        self._replace(tokens)
        self._deadline -= max(0, elapsed)

    def _replace(self, tokens):
        self._refresh = tokens.get("refresh_token") or self._refresh
        if (not self._refresh or not tokens.get("access_token")
                or DIRECT not in tokens.get("scope", "").split()
                or not isinstance(tokens.get("expires_in"), int)
                or tokens["expires_in"] <= 0):
            self._closed.set()
            raise AuthorizationError("invalid subscription grant")
        self._access = tokens["access_token"]
        self._deadline = self._clock() + tokens["expires_in"] - min(60, tokens["expires_in"] / 2)

    @property
    def active(self):
        return not self._closed.is_set()

    def _bearer(self, rejected=None):
        with self._lock:
            if self._closed.is_set():
                raise AuthorizationError("signed out")
            if self._clock() >= self._deadline or self._access == rejected:
                result = self._http.post(ACCOUNTS + "/token", data={
                    "grant_type": "refresh_token", "client_id": self._client_id,
                    "resource": RESOURCE, "refresh_token": self._refresh,
                }, timeout=20, follow_redirects=False)
                if result.status_code != 200:
                    if result.status_code in (400, 401, 403):
                        self._closed.set()
                    raise AuthorizationError("renewal failed")
                renewed = result.json()
                renewed.setdefault("scope", DIRECT)
                self._replace(renewed)
                if self._persist:
                    try:
                        self._persist(dict(refresh_token=self._refresh, access_token=self._access,
                                           scope=renewed["scope"], expires_in=renewed["expires_in"]))
                    except Exception:
                        self._closed.set()
                        raise
            if self._closed.is_set() or self._access == rejected:
                raise AuthorizationError("reauthorize")
            return self._access

    def logout(self):
        # Prevent new dispatch immediately, including during an in-flight renewal.
        self._closed.set()
        with self._lock:
            self._access = None
            if self._refresh:
                response = self._http.post(ACCOUNTS + "/revoke", data={
                    "client_id": self._client_id, "token": self._refresh,
                    "token_type_hint": "refresh_token",
                }, timeout=20, follow_redirects=False)
                if response.status_code != 200:
                    raise AuthorizationError("revocation unconfirmed")
                self._refresh = None

    def renew(self):
        self._bearer(self._access)

    def models(self):
        with self._request("GET", "/models") as response:
            response.read()
            return [m["slug"] for m in response.json()["models"] if m.get("visibility") == "list"]

    def events(self, payload):
        if not isinstance(payload.get("input"), list) or not payload.get("model"):
            raise ValueError("Responses input array and model required")
        body = {key: payload[key] for key in (
            "model", "instructions", "input", "tools", "tool_choice", "parallel_tool_calls",
            "reasoning", "include", "text",
        ) if key in payload}
        body.update(store=False, stream=True)
        with self._request("POST", "/responses", body) as response:
            for line in response.iter_lines():
                if self._closed.is_set():
                    raise AuthorizationError("signed out")
                yield line

    @contextmanager
    def _request(self, method, path, body=None):
        rejected = None
        for attempt in range(2):
            access = self._bearer(rejected)
            with self._http.stream(method, RESOURCE + path, json=body,
                                   headers={"Authorization": "Bearer " + access},
                                   timeout=90, follow_redirects=False) as response:
                if response.status_code == 401 and not attempt:
                    rejected = access
                    continue
                if response.status_code != 200:
                    raise AuthorizationError("OpenAI HTTP %d" % response.status_code)
                if self._closed.is_set():
                    raise AuthorizationError("signed out")
                yield response
                return
