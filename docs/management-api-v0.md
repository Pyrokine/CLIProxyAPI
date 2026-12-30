# Management API: v0 operational contracts

The paths below use the `/v0/management` prefix. Use the management panel's revocable session over HTTPS, or the
existing management key for routes that accept it. When a request supplies `X-CPA-Management-Session-Token`, an invalid
or expired session is rejected even if a management key is also present. The inference API key does not grant management
access.

## Management login retries

With `session-ttl-seconds: 0`, management sessions have no time-based expiry. Logout revokes the corresponding session;
management authorization changes and a process restart invalidate existing sessions.

If sign-in returns HTTP 429, wait for the interval in `Retry-After` or `retry_after_seconds` before retrying.
The wait is rounded up to whole seconds, with a minimum of one second. `banned_until` retains the actual
source-IP ban deadline. A successful recovery sign-in leaves that source ban in place for unverified credentials.

## Server identity

`GET /server-id` returns `server-id` and `persistent` in its JSON body with `Cache-Control: no-store`. The ID is an
opaque identifier for the CPA instance the panel is connected to. Keep build and compatibility checks on `GET /version`.

CPA saves the ID in `management-state.db` alongside the configuration, or in
`$WRITABLE_PATH/management-state/management-state.db` when a writable path is configured. Reusing that database keeps
the ID across restarts. If CPA cannot load or save the identity, it reports `persistent: false`; use that ID only for
the current process. There is no YAML setting or management write route for this ID. Unauthenticated requests and CORS
preflights do not expose it in a response header.

## Usage summary

`GET /usage/summary` returns request counts and token totals for the selected window. Each time bucket returns the same
counts. Use `success / (success + failure)` for the success rate, and leave it unavailable when both counts are zero.

`totals.tokens` and every chart series point can include `tokens.cache_hit`, with `input_tokens` and
`cache_read_tokens`. These counts cover the same requests: those with a reported cache read count and a positive input
count. Divide `cache_read_tokens` by `input_tokens` to get the token-weighted hit rate. A reported zero read count still
contributes input. Cache writes are excluded from the read count. If no samples qualify, the object
is omitted; older servers also omit it. `tokens.cache_read` remains the cache read volume for the whole bucket.

`totals`, `by_model` and `by_api_key` include `cost_coverage`. Its `complete`, `partial` and `unpriced` entries each
report `requests` and `tokens`. A fully priced request can cost zero. When coverage is partial, `cost` includes only the
known charges.

`GET /usage/summary` and `GET /usage/performance` accept the following filters:

- `status`: `success` or `failure`. Send it at most once.
- `requested_speed`: the requested tier. `speed`: the observed processing mode. Both accept `standard`, `fast`,
  `ultrafast`, `flex`, `batch` and `unknown`. Repeat a parameter for multiple values, e.g. `speed=fast&speed=flex`.

For the requested tier, CPA uses the first nonempty value in this order: requested speed, tier sent upstream, legacy
service tier, client tier. Missing or unrecognized values count as `unknown`.

Values of the same speed parameter are combined with OR. Different filters are combined with AND. Omit a filter or use
one empty value to leave it inactive. Invalid values, blank entries in repeated speed filters and repeated `status`
return HTTP 400. Even an empty result reports the applied filters: `status_filter`, `speed_filter` and
`requested_speed_filter`. For multiple distinct speeds the corresponding field is `speed_filters` or
`requested_speed_filters` instead. Check these fields before displaying a filtered result from an older server.

SQLite uses summary buckets unless a status or speed filter requires individual requests. If retained summaries cover
more requests than the available details for the selected time and dimensions, the summary returns HTTP 409 with
`summary_precision_unavailable`. Narrow the range to retained details or clear the status and speed filters.

## Usage performance

`GET /usage/performance` returns throughput (output tokens per second), time to first byte, and duration (milliseconds)
for successful requests. `buckets` covers whole UTC hours or days. `summary` uses the exact `from` and `to` timestamps.
Each metric reports its own `count`, `mean`, `p50`, `p95`, and `p99` from the samples that have a positive measurement.
Throughput requires positive output tokens and duration. A metric with no samples has a count of zero and null values.
The same result and speed filters apply as for `/usage/summary`. Selecting `status=failure` returns no performance
samples. Without persistent usage storage, the response has `available: false`.

Set `group_by` to `model`, `credential`, or `api_key` to include groups in the same response. Use the corresponding
`model`, `credential`, or `api_key` filter to select the groups. Keep any other filters on the request to constrain
both the aggregate and grouped statistics. The response includes `group_by` and a `groups` object keyed by the model
name, the credential's `filter_key` from `/usage/summary`, or the canonical API key identity. Set
`api_key_identity=canonical` to select a missing key with `(none)` and select a literal API key named `(none)` by its
canonical identity.

Each group's array contains the same fields as `buckets`, ordered by `start`. The server omits time buckets without
samples for that group, so align the points to `buckets` by `start` and leave missing values empty. With no matching
samples or no selected group, `groups` is `{}`. Each group's statistics come from its own request samples; the
original `buckets` and `summary` remain the aggregate of the filtered requests. Omit `group_by` to get the original
response fields only. An unsupported `group_by` or a query that exceeds the bucket limit returns HTTP 400.

## Request history and maintenance

`GET /usage/events` includes `diagnosis` when available, including in `view=compact`. A request rejected before
upstream dispatch has `not_dispatched: true`. The latest 16 observed attempts are in chronological order; `omitted`
counts earlier attempts. Missing timings mean that milestone was not observed. A response header or an empty stream
frame does not count as model output. An unmetered rejection followed by success is one logical result. Independent
metered executions retain their own accounting records. Queue consumers receive the credential index in `source` for
account identities; a redacted plugin source keeps its existing form.

For a paged export, request page 1 with `export=true` in the full view. Include the returned `export_snapshot` on
subsequent pages and keep the same filters, ordering and page size. New arrivals are outside the snapshot. On HTTP 409,
discard partial output and begin again. `GET /usage/export` creates a separate backup and supports both speed filters.
The panel applies result and text filters to CSV and JSON table exports only.

To remove old events, get `/usage-retention/trim-preview` and display `days`, `cutoff` and `event_count`. After the
operator confirms, send `POST /usage-retention/trim` with `{"preview_id":"<id from preview>"}`. Only reviewed events
are eligible. If the policy or reviewed set changes, HTTP 409 requires a fresh preview and confirmation. Upgrade the
panel and backend together for this operation; clients that omit the preview cannot start cleanup.

`GET /usage/db-size` includes a `storage` object. Read `statistics_enabled` and `persistent` independently of
`state` (`disabled`, `memory`, `persistent`, `capped` or `error`). Check `write_failed` and `last_write_failure` when
writes fail. A size of zero alone does not describe durability. Before an upgrade, use
`GET /observability/requests/in-flight` for the active count, oldest start and per-provider counts. When `observable`
is false the local count is unknown.

## Model selection and prices

Read `GET /api-keys` and pass its `revision` as `If-Match` on `POST /routing/preview`. Send a zero-based `key_index`
from that list, a client model name and a protocol (`openai`, `openai-response`, `claude` or `gemini`):

```json
{ "key_index": 0, "model": "my-model", "protocol": "openai-response" }
```

The preview uses the saved policy and current availability. Inspect the mapping, allowed providers, candidate limits,
exclusions and balance windows. `body_limit_bytes` and `body_limit_source` describe the local inference endpoint.
`external` indicates that another scheduler selects the credential. The preview sends no inference, spends no budget
and advances no turn. On HTTP 412, reload the key list and select again.

`GET /usage/speed-observations?model=<exact-name>` groups completed successful generations from the preceding 24 hours
by outgoing Fast or Ultrafast tier and provider. `from` is inclusive and `to` exclusive. `confirmed`, `different`,
`missing` and `unrecognized` partition `sent`. `reference` and its multiplier range are estimates.
Without a persistent usage store the response is `{"available":false}`.

For a price-only edit, send `PATCH /model-catalog` with `name`, `price` and `recalculate_costs: false`. Omit definition
fields to keep a discovered model runtime-only. For bulk enablement, send `names` and `enabled` to
`PATCH /model-catalog/enabled` with `If-Match` set to `impact_revision`. Include only entries whose state changes.

Use `POST /usage/recalculate-costs/preview` with a `scope` object (optional `model`, `from` and `to`). A candidate
`price` or `clear_price` also requires the model and the current catalog revision in `If-Match`. Review the affected
count, delta in microdollars and changes in unpriced or partial coverage. Save any candidate price before sending the
returned `preview` and `confirm: true` to `POST /usage/recalculate-costs/confirm` with the current catalog revision.
On HTTP 412 repeat the review. HTTP 202 starts a job; poll `GET /usage/recalculate-costs` for its outcome. Original
pricing receipts remain available.

## Local credential selection

`routing.strategy: weighted-round-robin` applies to eligible credentials for local dispatch. A request that uses a
pinned or session-affinity credential counts toward the local weight when the dispatch starts. Preparation failures and
cancellations before dispatch do not spend a turn. Session affinity remains controlled by `routing.session-affinity`.

Home selects its own credentials. CPA uses the dispatch selection reported by Home when one is supplied; it does not use
the local weighted scheduler to adjust Home's balance.

## Claude-compatible discovery and connectivity probes

The panel uses `POST /api-call` for custom Claude-compatible model discovery and connectivity tests. For hostnames
outside the known-provider list, both operations require HTTPS, `x-api-key: $TOKEN$`, a non-empty `anthropic-version`,
and a URL without a query, fragment, or embedded user credentials. `$TOKEN$` belongs only in `x-api-key`.

Model discovery sends `GET` with an empty body to a URL ending in `/v1/models`. Connectivity tests send `POST` with
`Content-Type: application/json` to a URL ending in `/v1/messages`. The test body contains exactly `model`,
`max_tokens: 8`, and `messages: [{"role":"user","content":"Hi"}]`. The model is a non-empty, trimmed upstream ID;
the provider determines whether it is available, so a model can be tested before it is saved. Extra request fields,
custom messages, tools, streaming, and body token placeholders are rejected. CPA re-encodes the validated JSON before
sending it, including when the input contained duplicate keys.

For a saved credential, supply its `authIndex`. CPA checks that it is a configuration-backed Claude API key and binds
the request to the credential's configured `base_url` origin and complete endpoint path. The origin includes the
scheme, host, and effective port. The model path preserves the configured prefix before any `v1` segment and appends
`/v1/models`. For messages, CPA keeps an existing `/v1/messages` suffix, appends `/messages` to a `/v1` suffix,
or appends `/v1/messages` to the configured prefix. CPA sends that configuration API key even when the record
also contains unrelated token metadata.

For a new or edited key, supply `draftToken`. The explicit draft key takes precedence over `authIndex` and is used
for this discovery or fixed connectivity request without being saved or refreshing another credential.

Custom discovery and connectivity tests follow redirects within the initial HTTPS origin. Each hop retains the
public-address and DNS checks; a change of host or effective port, a downgrade, or a private target ends the request
with an error. Proxy selection keeps the request override, selected credential, and deployment-default precedence.
The response keeps the existing API-call envelope: `status_code`, `header`, and a string `body` containing the upstream
response, including provider errors.

Stored OAuth grants and other API-call uses retain the existing known-provider policy. Inference through CPA's
client-facing routes continues to use the client's API key and model permissions.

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

### Google AI Ultra

`GET /config` returns `google-ultra.configured` and `google-ultra.client-version`. Configure the OAuth application
and callback in [Configuration files](../internal/config/README.md#configuration-files). When `GET /version` reports
`features.google_ultra_oauth: true`, use `POST /oauth/start` with `provider: google-ultra`. The selected account's
monthly allowance and reset time appear in `/quota/status`. Home manages sign-in on the control plane.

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
