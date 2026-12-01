# Use Claude Code with a Codex route

For a local CPA listener at `http://127.0.0.1:8317`, set the client's Anthropic base URL to that address. The client
sends Messages requests to `/v1/messages`. In the Models page, give an available Codex OAuth model an alias such as
`codex-for-claude`, then select that alias in the client with its CPA inference key. The alias selects a route; the
underlying model and its account access stay the same.

Claude Code can select a different model for tool authorization or other auxiliary requests. If your client uses a
separate model, give it a route it can use and check that route independently. Keep the client's permission rules and
tool confirmation unchanged.

## Image tools

CPA can add the native `image_generation` tool to eligible Codex requests. This is separate from an image tool declared
by the client. To keep the tool list supplied by the client, set `disable-image-generation: passthrough`. This leaves
explicitly declared image tools and the dedicated Images API available. When comparing tool response times, use the same
model, tool definitions and request size.

## Check the translation offline

From the repository root, run the registered translator tests with synthetic messages and tools:

```sh
go test ./internal/translator/codex/claude \
    -run 'Test(ClaudeToCodexImageSourcesReachRegisteredTranslator|ConvertClaudeRequestToCodex_ParallelToolCalls)'
```

The tests check image input conversion and multiple tool calls. They require no running CPA instance or provider
account.
