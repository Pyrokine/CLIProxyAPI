# Configuration files

CPA reads the first document of a flat YAML configuration and checks that the rest of the stream parses. Use one UTF-8
document for edits through the management API or typed configuration writers. Those writers retain a UTF-8 byte order
mark and reject multi-document input or unsupported encodings when rewriting would discard data.

Configuration writers stage a private file beside the destination, compare the destination with the version they read,
then replace it atomically. Writers using the same path share a file lock, including when the path resolves through a
symbolic link. Keep the configuration directory writable and mount the directory rather than the individual file. If a
management save conflicts with another write, read the latest configuration before saving again. A conditional save
returns HTTP 412; a save without a condition returns HTTP 409.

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

