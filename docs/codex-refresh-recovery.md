# Recover a Codex credential after renewal fails

A failed renewal can leave the original access token usable. Keep the credential file and use it while the token is
unexpired and accepted by the provider. A token rejected by the provider needs recovery even if its expiry time is in
the future.

| Renewal result                                                            | What CPA does                                                                                                                              | Operator action                                                                                                                                                                                         |
| ------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Failure before the request could reach the provider                       | Releases its renewal claim when it can record the failure.                                                                                 | Fix the connection or proxy issue, then renew the selected credential as usual.                                                                                                                         |
| `refresh_outcome_unknown`                                                 | Keeps the claim and stops sending the same grant. A lost response or an unrecognized HTTP rejection can leave the grant's outcome unknown. | Sign in again for the affected Codex credential. For a SIWC grant, rebind SIWC on that credential.                                                                                                      |
| New grant recorded, but the credential file could not be saved            | Keeps the original file and the recorded result. CPA can read a valid recorded result again without sending the old grant.                 | Restore write access and check the current credential identity. Use the recorded result through the selected credential's renewal path; sign in again if the receipt is expired or cannot be recovered. |
| Provider explicitly rejects the grant, for example `refresh_token_reused` | Stops renewal using that grant.                                                                                                            | Sign in again for Codex or rebind SIWC, according to which authorization failed.                                                                                                                        |

For a local credential, select the existing account in the panel and use targeted sign-in. This verifies the account and
file version before replacing the OAuth material. Keep the latest file when another action already changed it. A refresh
error can appear as `credential_refresh_failed` in the management response; use the server's renewal diagnostic to
distinguish the stages above. Scheduled and explicit renewal share the same claim. Waiting, restarting, or requesting a
manual refresh leaves an unresolved claim in place.

## SIWC is a separate authorization

SIWC is optional and off by default. A binding failure or expired SIWC grant does not invalidate the existing Codex
grant. Rebind through the same authenticated panel connection after checking the selected file. Keep using
the [v0 management routes](management-api-v0.md#optional-sign-in-with-chatgpt-authorization) for status inspection and
binding; a status read does not exchange or renew a grant.

## Retain the renewal journal with local credentials

CPA records local file-backed Codex and SIWC renewal claims and receipts in `.codex-refresh` under the credential
directory. Protect it like the credential files: successful receipts can contain renewed authorization material.
Preserve the directory when moving or restoring the credential store, and keep one active renewal owner for any shared
grant. Do not delete a pending claim to force another request.

On Linux, CPA needs read and search access to the credential directory. Its parent directories can grant search
access alone. If a parent on the same filesystem cannot be opened for reading, CPA synchronizes the filesystem
through the credential directory before the exchange. A synchronization failure stops renewal.

The file-backed path retains claims across restarts. The in-process journal used outside that path does not provide
cross-process or restart coordination. Home manages the refreshes that it owns; recovery for those credentials follows
the Home deployment's rules.
