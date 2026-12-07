# Management API: v0 operational contracts

The paths below use the `/v0/management` prefix. Use the management panel's revocable session over HTTPS, or the
existing management key for routes that accept it. When a request supplies `X-CPA-Management-Session-Token`, an invalid
or expired session is rejected even if a management key is also present. The inference API key does not grant management
access.

## Management login retries

With `session-ttl-seconds: 0`, management sessions have no time-based expiry. Logout revokes the corresponding session;
management authorization changes and a process restart invalidate existing sessions.

When a sign-in returns HTTP 429, use `Retry-After` or `retry_after_seconds` to wait until the next credential verification
is available. The wait is rounded up to whole seconds, with a minimum of one second. `banned_until` retains the actual
source-IP ban deadline. A successful recovery sign-in leaves that source ban in place for unverified credentials.

## Server identity

`GET /server-id` returns `server-id` and `persistent` in its JSON body with `Cache-Control: no-store`. The ID is an
opaque identifier for the CPA instance the panel is connected to. Keep build and compatibility checks on `GET /version`.

CPA saves the ID in `management-state.db` alongside the configuration, or in
`$WRITABLE_PATH/management-state/management-state.db` when a writable path is configured. Reusing that database keeps
the ID across restarts. If CPA cannot load or save the identity, it reports `persistent: false`; use that ID only for
the current process. There is no YAML setting or management write route for this ID. Unauthenticated requests and CORS
preflights do not expose it in a response header.

## Local credential selection

`routing.strategy: weighted-round-robin` applies to eligible credentials for local dispatch. A request that uses a
pinned or session-affinity credential counts toward the local weight when the dispatch starts. Preparation failures and
cancellations before dispatch do not spend a turn. Session affinity remains controlled by `routing.session-affinity`.

Home selects its own credentials. CPA uses the dispatch selection reported by Home when one is supplied; it does not use
the local weighted scheduler to adjust Home's balance.

## Credential inspection and sign-in

| Request                                | Behavior                                                                                                                                                     | Follow-up                                                                                                                                                        |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `POST /account-inspection/inspect-one` | Starts an explicit inspection for the selected account; accepts `id`, `file_name`, or `auth_index`.                                                          | Read `/account-inspection/status` and `/account-inspection/results`. Displaying an account does not start this inspection.                                       |
| `POST /auth-files/refresh`             | Requests renewal for the exact `name` and `auth_index`. The response contains a credential summary with no tokens.                                           | Use [Codex refresh recovery](codex-refresh-recovery.md) if renewal is inconclusive.                                                                              |
| `POST /oauth/start`                    | Starts a flow using `provider` and `nonce`. The optional `name` and `auth_index` select the existing credential for providers that support targeted sign-in. | Poll `/get-auth-status` with the returned `state`; cancel with `DELETE /oauth-session`. Keep the initiator proof or management session associated with the flow. |

Supply `proxy_url` only in the `POST /oauth/start` body. `direct` or `none` bypasses an outbound proxy for the attempt.
Omit the field to keep the target credential's proxy, then the deployment default. An explicit empty string uses the
deployment default. A targeted sign-in checks the account and file version before saving; a mismatch leaves the stored
credential unchanged. Reload the account list and select the current record before starting a new flow.

### Optional Sign in with ChatGPT authorization

Ordinary Codex remains the default. Local CPA can bind an additional SIWC grant to an enabled, file-backed Codex OAuth
credential when `codex-siwc-client-id` contains a provider-issued client ID. `GET /version` advertises this capability
as `features.codex_siwc`.

- `GET /oauth/siwc/status` accepts `name` or `auth_index` and reports `status` (`off`, `valid`, or `invalid`) and
  `bindable`. Reading status does not renew a grant.
- `POST /oauth/siwc/bind` accepts `name` and an optional `nonce`, and requires a management session. Open the returned
  authorization URL and complete `/oauth/siwc/callback` with the same session and initiator proof. Poll or cancel
  through the same management connection. The callback saves the grant only if the selected account and credential file
  still match.

Codex and SIWC keep separate access tokens, renewal state and quotas. Native Codex and image routes retain their
existing Codex authorization. A failed SIWC request does not switch to or penalize the Codex grant.

### GitHub Copilot

`GET /version` reports `features.copilot_oauth` when local OAuth and an authorized `CPA_COPILOT_OAUTH_CLIENT_ID` are
configured. The panel uses `POST /oauth/start` with `provider: copilot`; the existing `GET /copilot-auth-url` uses the
same device authorization flow. The response includes the verification URL, user code and expiry. Complete device
authorization at the returned URL and poll or cancel the original session. The panel reads Copilot quotas for the
selected account from `/quota/status`; the listing does not grant access to credential tokens or change quota.

## Plugin store

`GET /plugin-store` uses the configured registries and a release cache. `GET /plugin-store?refresh=true` checks releases
early for installed plugins whose source can update them. The 10-second minimum check interval and any upstream
rate-limit deadline still apply; concurrent checks for the same release share one lookup. This request does not download
or install a plugin.

The list uses the most recent successful release lookup, or the registry version when no successful lookup exists. A
release lookup failure retains the last available version and appears in the server warning log. Registry failures
appear in `source_errors` when other sources returned results. For an explicit release list, use
`GET /plugin-store/{id}/releases` with `source` when needed. Rate-limit responses from that route include `Retry-After`
and `retry_at`.
