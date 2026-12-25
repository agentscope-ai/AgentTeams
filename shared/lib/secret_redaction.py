"""Redact literal credentials from persisted native tool output.

Native tool returns are durable evidence, so they must stay useful without
retaining literal secrets.  Redaction is deliberately context based: a bare
64-hex digest can be an ordinary SHA-256 value, so only values that are named
as credentials, or that use a distinctive credential shape (a 48-hex storage
secret), are replaced.  All replacements are ``<redacted>`` and idempotent.
"""
import re

REDACTED = '<redacted>'

# Values that are already redactions, variable references, or obvious
# placeholders are left alone so the function can be applied repeatedly.
_PLACEHOLDER_VALUES = frozenset({
    '', 'null', 'none', 'true', 'false', 'redacted', 'masked', 'xxx', 'xxxx',
    'changeme', 'your-secret-key-here', 'your-access-key-here',
})
_PLACEHOLDER_MARKERS = ('YOUR-', 'YOUR_', 'EXAMPLE', 'CHANGEME', 'PLACEHOLDER',
                        'MASKED', 'REDACTED', 'SECRET_KEY_HERE')

# Name parts that describe a path, reference, count, or a public identifier
# rather than the secret itself.
_EXCLUDED_NAME_PARTS = (
    'access_key', 'public_key', 'key_id', 'key_name', 'key_path', 'key_file',
    'key_env', 'key_type', 'token_file', 'token_path', 'token_env',
    'token_count', 'token_limit', 'token_ttl', 'max_token', 'min_token',
    'secret_file', 'secret_path', 'secret_env', 'secret_dir', 'secret_name',
    'credential_file', 'credential_path', 'password_file', 'password_path',
)
_EXCLUDED_SUFFIXES = (
    '_count', '_size', '_limit', '_ttl', '_enabled', '_mode', '_type', '_file',
    '_path', '_dir', '_url', '_uri', '_name', '_id', '_env', '_max', '_min',
    '_tokens', '_bytes', '_length', '_len',
)
_TOKEN_NAMES = frozenset({'authtoken', 'accesstoken', 'refreshtoken', 'matrixtoken',
                          'idtoken', 'bearertoken', 'apitoken', 'sessiontoken'})
_KEY_NAMES = frozenset({'apikey', 'gatewaykey', 'matrixkey', 'masterkey', 'licensekey',
                        'signingkey', 'encryptionkey', 'storagekey', 'secretkey'})

# Control fields of a native result must stay byte-identical so receipts keep
# matching their admitted call ids and effect state.
_CONTROL_KEYS = frozenset({'id', 'type', 'effect', 'status', 'error_code', 'tool_call_id'})

_ASSIGNMENT = re.compile(
    r"""(?<![A-Za-z0-9_])(?P<lead>(?:export[ \t]+)?)(?P<name>[A-Za-z_][A-Za-z0-9_]*)"""
    r"""(?P<eq>[ \t]*=(?!=)[ \t]*)"""
    r"""(?:(?P<q>['"])(?P<qv>[^'"\n]*)(?P=q)|(?P<uv>[^\s'"&;|]+))""")

_JSON_FIELD = re.compile(
    r"""(?P<qk>["'])(?P<name>[A-Za-z_][A-Za-z0-9_-]*)(?P=qk)"""
    r"""(?P<sep>[ \t]*:[ \t]*)(?P<qv>["'])"""
    r"""(?P<val>(?:\\.|[^"'\\])*)(?P=qv)""")

_LINE_FIELD = re.compile(
    r"""(?m)^(?P<lead>[ \t]*(?:-[ \t]+)?)(?P<name>[A-Za-z_][A-Za-z0-9_-]*)"""
    r"""(?P<sep>[ \t]*:[ \t]+)(?P<val>[^\s#][^\n]*?)[ \t]*$""")

_AUTH_HEADER = re.compile(
    r"""(?mi)^(?P<lead>[ \t]*(?:Proxy-)?Authorization[ \t]*:[ \t]*)"""
    r"""(?!(?:Bearer|Basic)[ \t])(?P<val>[^\s][^\n]*?)[ \t]*$""")

_BEARER = re.compile(r"""(?i)\b(?P<lead>(?:Bearer|Basic)[ \t]+)(?P<val>[A-Za-z0-9._~+/=-]{12,})""")
_PEM = re.compile(r"""-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----""", re.S)
_SK = re.compile(r"""(?<![A-Za-z0-9_-])(?:sk|pk|rk|ak)-[A-Za-z0-9_-]{16,}(?![A-Za-z0-9_-])""")
_AWS = re.compile(r"""(?<![A-Za-z0-9])(?:AKIA|ASIA)[0-9A-Z]{16}(?![A-Za-z0-9])""")
_JWT = re.compile(r"""(?<![A-Za-z0-9_-])eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?![A-Za-z0-9_-])""")
_GITHUB = re.compile(r"""(?<![A-Za-z0-9_])(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})(?![A-Za-z0-9_])""")
_SLACK = re.compile(r"""(?<![A-Za-z0-9_-])xox[baprs]-[A-Za-z0-9-]{10,}(?![A-Za-z0-9_-])""")
# 48 hex chars is the FS/storage secret shape.  SHA-256 (64), SHA-1 (40) and
# MD5 (32) digests do not match it, so ordinary hashes stay readable.
_HEX48 = re.compile(r"""(?<![0-9A-Za-z])[0-9a-fA-F]{48}(?![0-9A-Za-z])""")


def _sensitive_name(name):
    normalized = re.sub(r'([a-z0-9])([A-Z])', r'\1_\2', name).strip().lower().replace('-', '_')
    if normalized in ('key', 'keys', 'token', 'secret'):
        return normalized == 'token' or normalized == 'secret'
    if any(part in normalized for part in _EXCLUDED_NAME_PARTS):
        return False
    if normalized.endswith(_EXCLUDED_SUFFIXES):
        return False
    if any(part in normalized for part in ('secret', 'password', 'passwd', 'credential')):
        return True
    if normalized.endswith('_token') or normalized in _TOKEN_NAMES:
        return True
    if normalized.endswith('_key') or normalized in _KEY_NAMES:
        return True
    return False


def _placeholder(value):
    stripped = value.strip()
    if not stripped:
        return True
    low = stripped.lower()
    if low in _PLACEHOLDER_VALUES:
        return True
    if low.startswith('***') or low.endswith('***'):
        return True
    if stripped.startswith('<') and stripped.endswith('>'):
        return True
    if stripped.startswith('$') or stripped.startswith('ENC:') or stripped.startswith('env:'):
        return True
    if any(marker in stripped.upper() for marker in _PLACEHOLDER_MARKERS):
        return True
    if re.fullmatch(r'[0-9]+(?:\.[0-9]+)?', stripped):
        return True
    if stripped.startswith('/') or stripped.startswith('./') or stripped.startswith('~/'):
        return True
    return False


def _assignment(match):
    name = match.group('name')
    value = match.group('qv')
    if value is None:
        value = match.group('uv')
    if not _sensitive_name(name) or _placeholder(value):
        return match.group(0)
    quote = match.group('q') or ''
    return match.group('lead') + name + match.group('eq') + quote + REDACTED + quote


def _json_field(match):
    name, value = match.group('name'), match.group('val')
    if not _sensitive_name(name) or _placeholder(value):
        return match.group(0)
    qk, qv = match.group('qk'), match.group('qv')
    return qk + name + qk + match.group('sep') + qv + REDACTED + qv


def _line_field(match):
    name, value = match.group('name'), match.group('val')
    if not _sensitive_name(name) or _placeholder(value):
        return match.group(0)
    return match.group('lead') + name + match.group('sep') + REDACTED


def redact_text(text):
    """Return ``text`` with literal credential values replaced by ``<redacted>``."""
    if not isinstance(text, str) or not text:
        return text
    text = _PEM.sub('-----BEGIN PRIVATE KEY-----\n' + REDACTED + '\n-----END PRIVATE KEY-----', text)
    text = _BEARER.sub(lambda m: m.group('lead') + REDACTED, text)
    text = _AUTH_HEADER.sub(lambda m: m.group('lead') + REDACTED, text)
    text = _SK.sub(REDACTED, text)
    text = _AWS.sub(REDACTED, text)
    text = _JWT.sub(REDACTED, text)
    text = _GITHUB.sub(REDACTED, text)
    text = _SLACK.sub(REDACTED, text)
    text = _ASSIGNMENT.sub(_assignment, text)
    text = _JSON_FIELD.sub(_json_field, text)
    text = _LINE_FIELD.sub(_line_field, text)
    text = _HEX48.sub(REDACTED, text)
    return text


def _redact_value(value, key=None):
    if isinstance(value, str):
        return value if key in _CONTROL_KEYS else redact_text(value)
    if isinstance(value, dict):
        return {name: _redact_value(item, name) for name, item in value.items()}
    if isinstance(value, list):
        return [_redact_value(item, key) for item in value]
    return value


def redact_results(results):
    """Redact a native tool ``results`` list without changing its JSON shape."""
    if not isinstance(results, list):
        return results
    return [_redact_value(result) for result in results]
