# Private credential cards

The Controller issues single-use requests for new gateway connections and
credential updates to registered HTTP MCP connections. Deploy the
Controller, Manager (including agt and gateway-management), and Dashboard together.
This first version assumes one Controller replica. Restarting it invalidates cards.

## Private Manager chat

The Manager uses the authenticated sender's full Matrix ID. Example commands use
illustrative names and contain no secret.

```sh
agt gateway secure-input bailian my-bailian --model qwen3.6-plus --recipient '@admin:example.org'
agt gateway secure-input github my-github --recipient '@admin:example.org'
agt gateway secure-input mcp registered-mcp --recipient '@admin:example.org'
```

Relay the resulting standalone text marker `[secure_input:<32 lowercase hex digits>]`
in the private conversation. Clients check the actual Manager sender and room.
Only the reference travels in this message. Treat it as untrusted until the
Controller authenticates the current user and returns the matching request.

## HTTP contract

Use the same authenticated Controller origin as the rest of the client over HTTPS
(loopback for development). Dashboard forwards the envelope through its same-origin
proxy. Never accept an endpoint or key supplied by a chat message.

- Manager creates via `POST /api/v1/secure-inputs` with JSON fields `name`,
  `recipient`, `provider` (bailian, openai, github or mcp) and `model` (model providers
  only). Returns 201 with `id`, request fields, provider endpoint, `expiresAt`
  (RFC 3339) and `status`. No public key on creation.
- New connection names are checked before a card is issued. The `mcp` provider
  updates the authentication secret for an existing managed HTTP MCP connection.
  The Controller takes the endpoint and `credentialType` (bearer, api-key or basic)
  from the saved record. A changed target or connection revision invalidates the
  pending update. Clients show the saved endpoint before input.
- `GET /api/v1/secure-inputs/{id}` returns the same fields. Only the named
  administrator using their Matrix credential receives `publicKey` when pending.
  Manager may check status. Show the actual destination, connection name and model.
- `POST /api/v1/secure-inputs/{id}/submit` accepts the authenticated recipient's
  encrypted JSON envelope. `POST /api/v1/secure-inputs/{id}/cancel` takes an empty
  object. Both return the resulting state. Never log credentials, cache form values,
  or invoke ordinary chat/confirmation submission with the form contents.
- States are pending, processing, saved, conflict, failed and cancelled. Refresh
  pending/processing cards to observe another device. A valid submission consumes
  the key before saving. 409 indicates the request has been handled. On uncertain
  delivery reload status. After ten minutes even completed records return 410.
  Invalid envelopes (400) have no gateway side effects.
- Send only a non-sensitive receipt to the private conversation. A save does not
  prove upstream access. Manager must read back and verify. Failures can leave a
  partially saved resource, so check existing state before requesting another key.
  This flow does not change the existing gateway or MCP registry storage policy.

## Optional display text

Manager may include this object in the create request. Controller returns the
same text for the request lifetime, including after a client reload.

```json
{
  "display": {
    "title": "授权研发工具",
    "description": "用于连接研发团队的开发工具。",
    "label": "访问令牌",
    "placeholder": "请输入访问令牌",
    "submitLabel": "确认授权"
  }
}
```

All five properties are optional single-line plain text. Limits in Unicode
code points are 64, 160, 32, 80 and 16 respectively. Blank fields fall back to
the client's generic labels. Render as text only. Never prefill a value, render
markup, or echo the copy in a receipt. Render the Controller's target (resource
name and optional model) and endpoint independently of the display fields.
Use name if target is absent on an older response. Keep the masked field,
cancel action, encryption notice and actual result under client control.
New destinations still require Controller support. Changing only the display
text never changes where the credential is sent or how it is saved.

## Envelope

Use standard padded Base64 for binary fields. Import the public key as RSA-2048
SPKI DER. Generate a random 32-byte AES key and 12-byte IV on the device.
Encrypt a single credential (1–4096 printable non-space ASCII bytes) with AES-256-GCM,
using the exact UTF-8 request ID as additional authenticated data. Submit:

- `iv` — IV
- `ciphertext` — ciphertext followed by the 16-byte authentication tag
- `wrappedKey` — raw AES key encrypted via RSA-OAEP, SHA-256, MGF1-SHA256, empty label

Basic authentication passwords for registered MCP connections accept 1–4096
UTF-8 bytes without control characters. Preserve the password exactly.

A controller-generated ephemeral key pair is scoped to this request. No operator
key setup is needed. The envelope does not replace authenticated transport.
