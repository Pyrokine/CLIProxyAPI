# HTTP transport decoration design

## Goal

An application embedding CPA can observe an upstream HTTP exchange while CPA retains proxy choice, TLS policy and
connection ownership. The application attaches a callback to its request context. Remote API callers and plugin requests
have no registration field for the callback.

## Transport selection and lifecycle

| Decision                             | Behavior                                                                                                                      | Reason                                                                                                   |
| ------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------- |
| Decorate after selecting a transport | The wrapper receives the transport CPA was going to use. The client copy retains timeout, cookies and redirect checks.        | Proxy priority, provider TLS behavior and same-origin restrictions remain unchanged.                     |
| Use the execution context            | A primary value or explicit suppression wins over the fallback HTTP request context.                                          | An observer remains scoped to its caller, and a specialized client can suppress intermediate decoration. |
| Retain connection ownership          | The wrapper delegates to the selected transport and forwards idle-connection cleanup when the selected transport supports it. | Executor pools keep their existing lifecycle and reuse.                                                  |

## Boundaries

A decorator runs in the embedding process and can see the request passed to the selected transport. Register only
trusted code and keep credentials out of diagnostics. The hook observes HTTP exchanges, not WebSocket frames after an
upgrade.

## Change history

- Initial API: context-bound observation for the public v6 SDK, with no change when the caller omits the hook.
