# Observe upstream HTTP with `httptransport`

Use `github.com/Pyrokine/CLIProxyAPI/v6/sdk/httptransport` in a Go application that embeds CPA. It lets trusted code
observe upstream HTTP requests and responses through the selected transport. The HTTP handler and the proxy-aware,
Devin, uTLS and Antigravity clients use the same hook. The package depends on Go's `context` and `net/http` packages.

## Usage

In trusted HTTP middleware, attach a decorator before handing the request to the CPA handler. `observeTransport` is the
application's `httptransport.Decorator`, a function that takes and returns an `http.RoundTripper`:

```go
ctx := httptransport.WithDecorator(req.Context(), observeTransport)
next.ServeHTTP(w, req.WithContext(ctx))
```

Forward the request to the selected transport unchanged. Keep response bodies readable and exclude credential data from
observations. Make the callback and wrapper safe for concurrent use.

## API

| Function           | Input                                      | Behavior                                                                                                  |
| ------------------ | ------------------------------------------ | --------------------------------------------------------------------------------------------------------- |
| `WithDecorator`    | Execution context and decorator            | Enables observation for that execution.                                                                   |
| `WithoutDecorator` | Execution context                          | Suppresses decoration while preparing the final transport.                                                |
| `InheritDecorator` | Primary and fallback contexts              | Uses the fallback decorator only when the primary has no setting.                                         |
| `Decorate`         | Execution context and selected HTTP client | Returns the original client when no decorator applies, or a shallow copy that uses the wrapped transport. |

See [the design notes](DESIGN.md) for transport selection and data boundaries.
