# Model Catalog (ATHP-MODEL A2, service read slice)

The platform model catalog owns runtime-neutral model templates and
`(gateway provider, model)` descriptors in the service DB. It is the
authoritative capability source for ATHP-MODEL; Higress keeps only
provider/route/alias configuration.

This slice is **read-only + embedded seed**. Catalog-entry writes, template
writes and their L1 audit trail are a follow-up (see §7).

## 1. Schema

Migration: `migrations/ops/0039-model-catalog.sql` (ops schema; numbered after
the memory-service stack migrations 0030-0038).

| Table | Purpose |
|---|---|
| `model_template_catalog` | One row (`catalog_id='platform'`) for the current template-library snapshot: platform `catalog_version`, `schema_version`, source catalog version/published timestamp/URL/commit, QwenPaw and models.dev license identifiers/files, `catalog_sha256` (exact embedded JSON digest), `template_count`, full `source_json` + `provider_families_json`, `imported_at`/`imported_by`. |
| `model_template` | The 197 runtime-neutral templates. Columns mirror schema v1: `id`, `provider_family`, `model_family`, `name`, `aliases_json`, `context_window`, `max_tokens`, `input_json`, `tool_calling`, `reasoning_json`, `sampling_json`, `cost_json`, `compat_json`, `stale`, `unknown_fields_json`, `provenance_json`, `source_json`, `catalog_version`, timestamps. `NULL` means the source did not declare the capability. |
| `model_catalog` | One row per `(provider, model)` descriptor: `wire`, capability columns, `template_id`, `provenance_json`, `stale`, `source_json`, `created_at`, `updated_at`, `updated_by`. The row stores the catalog entry's own declarations; reads resolve unset capabilities from `template_id`. No foreign key is used so a template-library refresh can replace the template set atomically. |

## 2. Seed and provenance

The service embeds `internal/modules/modelcatalog/seed/catalog.json`
(schema v1, 197 templates) plus the retained license files:

* `seed/LICENSES/MODELS_DEV_LICENSE.txt` — MIT, `Copyright (c) 2025 models.dev`
* `seed/LICENSES/QWENPAW_LICENSE.txt` — Apache License 2.0

Both license files are part of the repository and the Go binary. The seed
source snapshot records `source_url=https://models.dev/api.json`, the
QwenPaw catalog version/commit and per-template field-level provenance
(including references and unknown-field markers). Do not remove the
attribution when copying or regenerating the seed. The source object keeps
the template-library-relative license paths (`LICENSES/...`); the
repository copies live under `internal/modules/modelcatalog/seed/LICENSES/`.

`modelcatalog.Seed` runs after migrations on every boot:

* same `catalog_version` + `catalog_sha256` + template count → no-op
  (including unchanged `imported_at`; no duplicate rows);
* same `catalog_version` with different bytes → fail closed (the library
  version must be bumped);
* new version → one transaction updates metadata, replaces the template set
  and records `imported_at`/`imported_by`.

Seed loading never synthesizes capability defaults. Missing capabilities
remain absent/NULL and carry `unknownFields`/provenance in the template
schema.

## 3. Read API

Routes:

| Face | Route | Guard |
|---|---|---|
| Service public | `GET /api/v1/model-catalog` | Entry/api identity middleware (`identity.Middleware`) |
| Service internal | `GET /internal/v1/model-catalog` | Signed controller claims (same internal surface as the knowledge face) |
| Controller public | `GET /api/v1/model-catalog` | bearer auth + `model-catalog` list/read role gate; forwarded verbatim to the service internal route |

Query parameters (all optional, exact match; independent):

| Parameter | Applies to | Notes |
|---|---|---|
| `provider` | `entries` | gateway provider, max 64 characters |
| `model` | `entries` | model request string, max 191 characters |
| `templateId` | `templates` | exact neutral template id (e.g. `qwen/qwen3.8-max`), max 191 characters |

Response (200 JSON; empty catalog is still 200):

```json
{
  "schemaVersion": 1,
  "kind": "agentteams.model-catalog",
  "version": "2026.12.16.1",
  "catalog": {
    "catalogId": "platform",
    "catalogVersion": "2026.12.16.1",
    "schemaVersion": 1,
    "catalogSha256": "<sha256 of seed/catalog.json>",
    "templateCount": 197,
    "importedAt": "2026-12-16T18:00:00Z",
    "importedBy": "<service id>",
    "source": { "projectLicense": "Apache-2.0", "modelsDev": { "license": "MIT" }, "files": [] },
    "providerFamilies": {}
  },
  "templates": [
    {
      "id": "qwen/qwen3.8-max",
      "providerFamily": "qwen",
      "modelFamily": "qwen3.8-max",
      "contextWindow": 1000000,
      "maxTokens": 131072,
      "input": ["text", "image"],
      "toolCalling": true,
      "reasoning": { "supported": true, "control": { "kind": "budget" } },
      "stale": false,
      "unknownFields": [],
      "provenance": {},
      "source": {}
    }
  ],
  "entries": [
    {
      "provider": "higress",
      "model": "qwen3.8-max",
      "wire": null,
      "contextWindow": 1000000,
      "maxTokens": 131072,
      "input": ["text", "image"],
      "toolCalling": true,
      "reasoning": { "supported": true },
      "sampling": null,
      "cost": { "billing": "paid" },
      "compat": null,
      "templateId": "qwen/qwen3.8-max",
      "provenance": { "contextWindow": { "source": "template", "reference": "qwen/qwen3.8-max@2026.12.16.1", "updatedAt": "..." } },
      "stale": false,
      "source": null,
      "updatedAt": "2026-12-16T18:00:00Z",
      "updatedBy": "admin"
    }
  ]
}
```

`version` is the template library version; `catalog.catalogSha256` and
`catalog.importedAt` anchor the snapshot. The service returns a strong ETag
over the response body and supports `If-None-Match` → 304 (direct service
callers). The controller forwards the ETag header; request-side conditional
headers are not forwarded by the shared task gateway client, so through the
controller treat `version`/`catalogSha256`/ETag as cache validators.

An empty catalog (fresh migration before seed) returns
`catalog: null`, `version: ""`, `templates: []`, `entries: []`.

## 4. Template inheritance and unknown semantics

The catalog entry is authoritative for fields it declares; an absent entry
field inherits the referenced template field (ATHP-MODEL precedence:
explicit entry field > template > unknown). Resolution happens on read and
is never written back.

* Explicit entry values win, including `false`/`["text"]` (a declared
  text-only entry is allowed to suppress runtime probing).
* Inherited fields get provenance `source: "template"`, reference
  `<templateId>@<catalogVersion>` and the catalog import timestamp.
* If a template's `input` has unknown modalities (`unknownFields` like
  `input.audio`), the inherited provenance keeps
  `unknownModalities: ["audio"]` so the UI/consumer does not mistake it
  for an explicit negative.
* Fields with neither entry nor template value stay absent (`null` in JSON)
  and get `{ "source": "unknown" }` provenance. No defaults are filled.
* A `template_id` pointing at a missing template leaves declared fields
  intact, does not invent inherited values, and marks the entry `stale`.
* `provenance` sources use the ATHP vocabulary: `declared`, `template`,
  `catalog-import`, `probe`, `unknown`.

## 5. Authorization

The service handler requires an authenticated identity context. The
controller registers `GET /api/v1/model-catalog` with the `model-catalog`
resource kind and the `list` action; the authorizer allows read (get/list)
for every authenticated role, matching the read-only global knowledge
directory pattern. Writes stay L1 (admin/manager) for the future write
surface. The service internal route uses the same bearer + signed-claims
guard as the knowledge internal face; unlike that face it is mounted
independently of the task/config/MFGraph subtree, so controller forwarding
does not require those optional modules (it does require the configured
controller claims secret).

## 6. Source refresh

1. Regenerate the template-library `catalog.json` and its license files from
   a pinned QwenPaw snapshot (platform template library, schema v1).
2. Replace `internal/modules/modelcatalog/seed/catalog.json` and
   `seed/LICENSES/*`; bump the catalog `catalogVersion` when content changes.
3. Run service tests; the embedded seed test pins the template count/
   provenance/license files.
4. Deploy; the post-migration seed is idempotent and records the new
   digest/import time.

## 7. Not in this slice (TODO)

* L1 create/update of catalog entries (`model_catalog`) and template
  library writes. The intended write face is a controller-proxied
  authenticated endpoint with `ActionUpdate`/L1 gate, per-field provenance
  (`declared`), optimistic concurrency and `ops.audit_events` audit rows.
* List pagination/cursor and filtering by template provider family.
* Re-resolution materialization after template updates (read-time
  resolution already uses the current seed).
* Template write-provenance (`template` source for curated templates).
