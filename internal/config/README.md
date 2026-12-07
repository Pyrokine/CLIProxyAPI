# Configuration files

CPA reads the first document of a flat YAML configuration and validates the complete stream. Configuration files and
the management YAML endpoints support UTF-8, UTF-8 with a byte order mark, and UTF-16LE or UTF-16BE with a byte order mark.
Writers retain the encoding, byte order mark and archived documents when editing the active document. Invalid YAML in
an archived document rejects the complete input.

Configuration writers stage a private file beside the destination, compare the destination with the version they read,
then replace it atomically. Writers using the same path share a file lock, including when the path resolves through a
symbolic link. Keep the configuration directory writable and mount the directory rather than the individual file.
Management YAML snapshots provide a strong ETag for the complete original file bytes. Send it in `If-Match` when saving;
a conflict returns HTTP 412. A conflicting save without a condition returns HTTP 409. Read the latest configuration and
confirm the updated changes before saving again.

Set `models-catalog-source`, `codex-models-catalog-source` or `devin-models-catalog-source` to an HTTP(S) URL or an absolute
path on the server. An empty value uses that catalog's built-in sources. Startup, Service configuration publication and
manual refresh use the current sources and `proxy-url` together. A configured source failure is reported for that catalog;
its previously verified data remains available. HTTP targets and redirects must resolve to public addresses. An explicitly
configured private proxy remains supported.

`claude.cloak-cache-ttl` and `claude-api-key[].cloak.cache-ttl` accept an empty value, `5m` or `1h`. OAuth credentials use
`cloak_cache_ttl`. These settings control CPA-created cache markers; caller-provided cache TTLs retain their values.

`routing.session-affinity-rebind-on-models` defaults to an empty list. Matching models use the `never` rebind policy;
other models use `routing.session-affinity-rebind-on`. Home continues to own its routing decisions.
`devin.model-level-cooling` defaults to `false`. Enabling it scopes confirmed daily or weekly quota cooling to the requested
model while retaining the existing error and recovery rules.

Vertex API key entries accept `request-scoped-errors` in the same ordered status and response-body rule format as
other credentials. `PATCH /v0/management/vertex-api-key` replaces the specified entry's rules when the field is
present. Omit it to keep the current list, or send `[]` to clear it. An explicit `openapi: false` on a Vertex key or
model survives a configuration save and selects the native interface under the existing routing rules.

The last-good backup is separate from the active file. A failed model catalog publish restores the previous
configuration only while the file still matches the version published by that transaction. The authenticated
`GET /v0/management/server-id` endpoint reads the instance ID from management state and indicates whether it is
persistent. The YAML does not store this ID.

Git, S3 and PostgreSQL bootstrap validate flat YAML before publishing a seed. The preparation step preserves an existing
valid bcrypt hash and rejects a plaintext management key copied elsewhere in the document. The local file lock protects
cooperating writers of the local mirror. Remote consistency depends on the selected backend's own version or transaction
checks.
