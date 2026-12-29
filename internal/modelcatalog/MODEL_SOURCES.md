# Model catalog sources

Catalog update: 2026-12-24

## Catalog boundaries

The embedded inventory supplies default model names and capabilities. The built-in `models.source.json` and
`codex_client_models.source.json` use the [same text fragments as built-in prices](PRICE_SOURCES.md).
Remote catalogs, the Codex client manifest, user `models.json`, and runtime credential discovery update independently.
A route requires a registered credential and an enabled model. Account entitlements, model exclusions, quota,
and API key policy determine whether a request can use the route.

Default changes use the existing preview and per-model confirmation flow. User aliases, disabled models, custom
prices, and deletion decisions keep their existing meaning. Price-only records do not create inventory entries.
The embedded `legacy` sections preserve exact historical metadata for lookup without advertising those IDs as current
defaults. Provider-specific lookup keeps its channel boundary.

Explicit cross-provider models keep their configured IDs and aliases. Capability lookup uses the channel's current
or historical metadata first, then the global model reference.

## Claude

- [Current models](https://platform.claude.com/docs/en/about-claude/models/overview)
- [Model lifecycle](https://platform.claude.com/docs/en/about-claude/model-deprecations)
- [Thinking](https://platform.claude.com/docs/en/build-with-claude/thinking)
- [Fable 5.2 migration](https://platform.claude.com/docs/en/models/fable-5-2/migration-guide)
- [Haiku 5.5 migration](https://platform.claude.com/docs/en/models/haiku-5-5/migration-guide)

[Opus 5.6](https://platform.claude.com/docs/en/models/opus-5-6/migration-guide) and
[Sonnet 5.6](https://platform.claude.com/docs/en/models/sonnet-5-6/migration-guide) use `claude-opus-5-6` and
`claude-sonnet-5-6`. Both have a 1,000,000-token window and 128,000-token synchronous output limit. Native requests
support [tool search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) and
[structured output](https://platform.claude.com/docs/en/build-with-claude/structured-outputs). Thinking stays adaptive.
Choose low, medium, high, xhigh, or max effort. Manual budgets, disabled or between-tools thinking, and forced tool
choices are invalid. CPA omits sampling parameters. Opus 5.6 has a 30-day retention requirement unless exempted.

`claude-fable-5-2` and `claude-haiku-5-5` each have a 1,000,000-token context and a
128,000-token output limit. Both use adaptive thinking and five effort levels. Fable 5.2 keeps thinking enabled and
rejects manual thinking budgets and forced tool choices. Haiku 5.5 permits disabled thinking through high effort and
accepts forced tool choices. Both omit temperature, top_p, and top_k.

Fable 5.1 and Fable 5.2 share the existing progress-update path. Haiku 5.5 has per-message effort support but stays
outside that progress classification. Sonnet 5.5 retains the `none` to `between_tools` conversion. New requests and
history must follow the model's thinking-block, prefill, toolset, and account-binding rules in the migration guides.

Retired Opus 4, Opus 4.1, Sonnet 4.5, Sonnet 4, Sonnet 3.7, and Haiku 3.5 snapshots remain lookup-only.
Fable and Mythos require account-specific access to the exact model.

## OpenAI and Codex

- [Public API models](https://developers.openai.com/api/docs/models/all)
- [Codex models and retirement](https://learn.chatgpt.com/docs/models)
- [Codex plan pricing](https://learn.chatgpt.com/docs/pricing)
- [Official client manifest](https://raw.githubusercontent.com/openai/codex/main/codex-rs/models-manager/models.json)
- [Runtime provider catalog](https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/models.json)
- [Runtime client mirror][codex-mirror]

The paid plans include `gpt-6.3-astra` with Standard and Fast options. The Free and paid sections keep their
respective account-based inventories. Cyber, Law, Healthcare, and Rosalind prices are independent of plan access.

Paid Codex sections include `gpt-6.2-astra`, `gpt-6.2-sol`, and `gpt-6.1-terra`. Their default client context limits are
272,000, 500,000, and 500,000 tokens. GPT-6.1 Sol also uses 500,000. GPT-5.6 client routes retain their current
272,000-token defaults. The client manifest's maximum context and minimum client version remain separate fields.
The new dedicated client rows use the official templates and retain `base_instructions` for CPA's existing client
contract.

The new models preserve Responses reasoning configuration updates. GPT-6.2 rejects effort `none`; Codex Ultra uses
client-side task delegation. Chat Completions support does not include GPT-6.2 tool calling, which requires Responses.

Free retains its documented text models and excludes image generation and the new paid models. GPT-5.5 is lookup-only
for Codex plan retirement while its separately documented public API reference remains available. GPT-5.3 Codex Spark
also keeps historical exact-ID lookup.

### Speed selection

Model management stores each model's speed in `models.json`: `inherit`, `standard`, `fast`, or `ultrafast`.
The server supplies `speed_options` for the exact model and channel. A selection applies to that channel; aliases use
the client model's setting before the forwarded model's setting. Default adoption preserves the saved speed.

- [Fast processing](https://developers.openai.com/api/docs/guides/fast-mode)
- [Fast model pricing](https://developers.openai.com/api/docs/pricing)
- [Ultrafast processing](https://developers.openai.com/api/docs/guides/ultrafast-mode)
- [Standard service tier](https://developers.openai.com/api/reference/resources/responses/methods/create)
- [Claude Fast mode](https://platform.claude.com/docs/en/build-with-claude/fast-mode)

OpenAI and Codex Fast sends `service_tier=priority` for exact models with published Fast prices. Ultrafast sends
`service_tier=ultrafast` for GPT-6.2 Astra, GPT-6.2 Sol, GPT-6 Astra, and GPT-6.1 Sol through Responses, including
Codex Responses. Standard explicitly sends `service_tier=default`; omitting the field would inherit the upstream
project setting. Account and plan access are checked by the upstream service.

Claude Fast sends `speed=fast` for Fable 5.2, Mythos 5.2, Opus 5.5, and Opus 5. Standard sends `speed=standard`.
Opus 4.8 Fast retired on 2026-11-30; older saved selections remain readable. Cloud-specific Fast access for Opus 5.6
does not enable Fast on the direct Claude API.
Foundry's separate `-fast` deployment IDs keep their own routing contract.

Explicit payload overrides and filters retain priority over the model selection. Token counting and Responses compact
keep their existing payload rules. Request details show the requested and returned tier and speed separately;
missing upstream confirmation is unknown. Reference prices remain the documented Standard rates, so accelerated
charges require the published tier conditions.

### GPT Image

- [Image generation API](https://developers.openai.com/api/docs/guides/image-generation)
- [GPT Image 2.6 Flare](https://developers.openai.com/api/docs/models/gpt-image-2.6-flare)
- [GPT Image 2.6 Sunburst](https://developers.openai.com/api/docs/models/gpt-image-2.6-sunburst)

GPT Image 1.5, Image 2, the four exact Image 2.5 Flare/Sunburst IDs, and Image 2.6 Flare/Sunburst use the existing
Images
generation, edit, and Responses image-tool routes. The 2.6 models require OpenAI API-key credentials. Explicit 2.6 tools
filter credential selection before execution, including mixed API-key/OAuth pools and Home routes. Codex OAuth plan
inventories retain their own model sets.

The 2.6 path preserves complexity, markup, safety identifiers, image continuation, SVG, GIF, and animation parameters.
SVG downloads require the requesting principal and use attachment delivery with sandbox CSP and nosniff. The generation
guide documents 2.6 features; some method pages still describe 2.5. Account entitlement and generated-media quality
remain
unverified. Modality and per-image billing conditions are recorded in the price sources.

## Gemini API, AI Studio, Vertex, CLI, and Antigravity

- [Gemini models](https://aistudio.google.com/docs/models)
- [Gemini lifecycle](https://aistudio.google.com/docs/deprecations)
- [GenerateContent thinking](https://aistudio.google.com/docs/thinking?generate-content=true)
- [Long decode](https://aistudio.google.com/docs/long-decode?generate-content=true)
- [Vertex lifecycle](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/model-versions)
- [Nano Banana 2.1](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/gemini/nano-banana-2-1)
- [Antigravity models](https://antigravity.google/docs/models)

Gemini API, AI Studio, and Vertex list [Neon](https://aistudio.google.com/docs/models/gemini-4-neon) and
[Helium](https://aistudio.google.com/docs/models/gemini-helium). Both support search and 65,536 tokens in a single
output segment within a 1,048,576-token window. Neon takes low through xhigh effort; Helium also accepts minimal.
[Google AI Ultra](https://aistudio.google.com/docs/google-ai-plan-in-other-apps) adds Helium to its separate plan
inventory. Search on the Developer API does not establish a plan entitlement.

[Nano Banana 3](https://aistudio.google.com/docs/models/gemini-nano-banana-3) accepts text, images and video, and
returns text or images. It does not advertise explicit cache creation. Vertex serves it at the global endpoint.

Carbon and Argon use low/medium/high effort; Hydrogen also supports
xhigh. Their catalog thinking metadata is level-only, so the existing applier sends `thinkingLevel` rather than a
numeric thinking budget.

Carbon and Argon have a 1,048,576-token combined window. Ordinary non-streaming REST calls allow 32,768 output tokens;
streaming allows 65,536. Million-token output requires continuation, which is not advertised as a single CPA response.
Hydrogen uses the 65,536 ordinary output limit. Nano Banana 2.1 uses the image-capable GenerateContent path; its Vertex
API rejects seed, topK, logprobs, temperature, and topP. The shared Google request and response paths retain native
image configuration, inline image data, MIME types, and thought signatures. Responses image outputs and Chat image
history support replay; stream image indices remain distinct across frames. Gemini API, Vertex, CLI, Antigravity, and
AI Studio relay preparation have offline contract coverage when the exact model is routed through those channels.
Actual channel entitlement and the AI Studio relay round trip remain unverified.

Vertex 2.5 Pro, Flash, and Flash-Lite retired on 2026-10-20. The five retained Imagen endpoints retired on
2026-06-30. Those IDs remain available for historical lookup. The
[Vertex lifecycle table](https://docs.cloud.google.com/gemini/platform/models/model-versions) lists 2027-01-28 for
3.6 and 3.7 Flash. AI Studio no longer offers 2.5 Pro, 2.5 Flash, 3.5 Flash, 3.7 Flash or 4 Argon in its picker.
The Developer API retains its own documented redirects for these IDs.

Closed previews remain available for historical lookup. Gemini CLI and Antigravity retain their own model IDs.
The [channel catalog][channels] lists five Antigravity variants: 3.8 Flash tiered, Argon and Carbon high, Hydrogen
and Neon xhigh. Search remains unknown until the credential supplies capability data. Live, TTS, Omni, embeddings,
and transcription use dedicated endpoints.

## DeepSeek

- [Current pricing and models](https://api-docs.deepseek.com/quick_start/pricing/)
- [Thinking modes](https://api-docs.deepseek.com/guides/thinking_mode/)
- [Anthropic-compatible API](https://api-docs.deepseek.com/guides/anthropic_api/)
- [Change history](https://api-docs.deepseek.com/updates/)

Defaults use `deepseek-flash` and `deepseek-v4-pro`. Since 2026-12-14, Flash serves DeepSeek V4.1 Flash 1214 and
accepts text and images. Pro accepts text. Both have a documented output limit of 393,216 tokens. The provider
lists the context as 1M; CPA retains 1,048,576 tokens. The Anthropic endpoint accepts more effort aliases than the
OpenAI-compatible endpoint. DeepSeek ignores manual thinking budgets.

`deepseek-v4-flash` and `deepseek-v4-flash-vision-exp` are temporary compatibility redirects to Flash. They retain
lookup and price-only records. Their final alias removal date is unknown. Runtime discovery uses the existing
account-authenticated `/models` path when the user invokes it.

## Kimi

- [Kimi API models](https://platform.kimi.ai/docs/models)
- [Kimi API parameters](https://platform.kimi.ai/docs/api/models-overview)
- [Kimi Coding models](https://www.kimi.com/code/docs/kimi-code/models.html)
- [Coding release history](https://www.kimi.com/code/docs/en/kimi-code/whats-new.html)

Kimi Code routes `kimi-k3.2-flash`, `kimi-k3.1-pro`, and `kimi-k3.1-pro-highspeed` to `k3.2-flash`, `k3.1-pro`,
and `k3.1-pro-highspeed`, respectively. Each has a 1,048,576-token context and low/high/max effort. Kimi Code
publishes no separate output limit for these routes.

The fixed `kimi-k2.8`, `kimi-k2.8-code`, and `kimi-k3-256k` entries remain. The two K2.8 names and the regular K2.7 Code
compatibility name select `kimi-for-coding`, currently K2.8 Preview. Disabling thinking selects the documented
non-thinking route. K2.7 Code Highspeed retains its separate target. Old K2-family Coding IDs remain compatibility
entries with unverified current response identity. Moonshot API prices and output maxima remain separate from Coding
membership and quota consumption.

## Qwen

- [Qwen Code OAuth constants](https://github.com/QwenLM/qwen-code/blob/main/packages/core/src/models/constants.ts)
- [Qwen4 Max](https://www.alibabacloud.com/help/en/model-studio/qwen4-max)
- [Model Studio pricing](https://www.alibabacloud.com/help/en/model-studio/model-pricing)
- [Legacy model retirement](https://www.alibabacloud.com/en/notice/model_studio_notice_on_the_postponed_retirement_of_selected_legacy_models_7d0?_p_lc=1)

Qwen OAuth currently lists `coder-model`, described as Qwen 3.7 Max with vision. Its current context and output maxima
are unspecified by those constants. The previous coder-plus, coder-flash, and vision OAuth entries remain lookup-only.

Model Studio compatibility defaults include
[Qwen4 35B A3B](https://www.alibabacloud.com/help/en/model-studio/qwen4-35b-a3b),
[Qwen3.7 Plus](https://www.alibabacloud.com/help/en/model-studio/qwen3-7-plus), Qwen4 Max, Qwen 3.8 variants,
Coder Flash, and VL Plus. Qwen4 has a 1,000,000-token context and allows 131,072 output tokens without thinking or
262,144 with thinking. These models require a configured compatible endpoint. Coder Next and the affected legacy
hosted Qwen3 models retired on 2026-10-10. Their price records remain available for historical requests.

## GLM and MiniMax

- [GLM 5.3](https://docs.z.ai/guides/llm/glm-5.3)
- [GLM 5.3 Flash and FlashX](https://docs.z.ai/guides/vlm/glm-5.3-flash)
- [Z.AI pricing](https://docs.z.ai/guides/overview/pricing)
- [MiniMax current and retired models](https://platform.minimax.io/docs/faq/models)
- [MiniMax OpenAI-compatible API](https://platform.minimax.io/docs/api-reference/text-chat-openai)

GLM compatibility defaults include [`glm-5.4`](https://docs.z.ai/guides/llm/glm-5.4), `glm-5.3-flashx` and
`glm-5.3-flashx-legal`. Coding Plan access is separate from API access. The catalog uses the international USD
price table for API estimates and keeps mainland CNY pricing separate.

[MiniMax M4](https://platform.minimax.io/docs/guides/text-generation) and `MiniMax-M4-Highspeed` are separate
compatible API IDs, each with adaptive thinking. Highspeed is a pay-as-you-go model, not a `service_tier` setting.
MiniMax also retains `MiniMax-M3` and `MiniMax-M3.1-Flash`. M3.1 Flash has mandatory adaptive thinking,
five effort levels, and no Priority tier. M2.7 and M2.5 pay-as-you-go endpoints retired on 2026-11-18. M Plan and Token
Plan aliases have forwarded their old names to M3.1 Flash since 2026-10-19. Existing user routes and historical IDs
remain independently configured.

## xAI and Meta

- [xAI models](https://docs.grok.com/developers/models)
- [xAI pricing](https://docs.grok.com/developers/pricing)
- [Meta models](https://dev.meta.ai/docs/models)
- [Meta image generation](https://dev.meta.ai/docs/image-generation)
- [Meta file transcription](https://dev.meta.ai/docs/speech-to-text)
- [Meta pricing](https://dev.meta.ai/docs/pricing-rate-limits)

Grok metadata includes the current context, image-input and reasoning-level distinctions. Grok Imagine Video 1.5 Lite
is included through the existing video path. Video 1.5 accepts reference audio and native 1080p; its Lite variant has
480p, 720p, and upscaled 1080p output. The legacy image-quality name redirects to Image 2.0 low quality from 2026-11-02.
[Grok Build 0.1](https://docs.grok.com/developers/release-notes) retired on 2026-11-19. Grok 4.7 Build Fast has a
published Build rate and is excluded from the default public API list.

Meta lists Spark 1.1 through 1.3, Wonder 1.0 and Ember 1.0 and 1.1. The two Spark Contributor variants moved to
historical lookup when Meta removed them from Model API on 2026-12-16.
[Muse Image 2.0](https://dev.meta.ai/docs/muse-image) supports image generation and edits. The native Responses
image tool remains specific to Muse Image 1.0.
Muse Video 2.0 has a price record only; its asynchronous video endpoint is separate from the Images routes.
File transcription uses `POST /v1/asr/transcribe`, preserving the native request JSON and audio
multipart parts through the normal public authentication and execution policy. JSON, text, and SSE responses are
supported. Realtime voice WebSocket support remains unimplemented, and real Meta account access is unverified.

## iFlow, Devin, Copilot, Home, and plugins

- [iFlow shutdown announcement](https://vibex.iflow.cn/t/topic/4819)

iFlow API, model library, and CLI service closed on 2026-04-17. Its default inventory is empty and its exact historical
metadata remains queryable. First-party model fees are not assigned to the retired subscription channel.

The 67 Devin models from the [December 22 catalog][devin] use the capabilities in the [v8.1.38 catalog][devin-caps].
SWE-2.1 supports 65,536 output tokens, GLM-5.2 offers `high` reasoning, and SWE-1.6 takes text input only.
The local catalog keeps four compatibility aliases. The embedded fallback adds `devin/swe-1-6-slow`.
Both Claude 5.6 models, Helium and DeepSeek Flash 1214 use the channel's output limits in the `devin/` namespace.
Devin subscription token rates remain unknown.

Copilot presets cover [Opus and Sonnet 5.6](https://github.com/router-for-me/CLIProxyAPI/pull/9248) and
[Gemini Helium](https://github.com/router-for-me/CLIProxyAPI/pull/9267). Account discovery, endpoint support,
and model exclusions determine which presets appear for a credential.

Home keeps provider-bound same-ID routes and aggregates capabilities across requestable sources. Plugin and generic
compatibility routes use their configured or discovered inventory. Actual account access and provider billing were not
measured in this local update.

[devin-caps]: https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.38/internal/registry/models/devin_models.json
[codex-mirror]: https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/codex_client_models.json
[channels]: https://github.com/router-for-me/models/blob/2261ebd4ecc24848fea201af67a76f152286f3c1/models.json
[devin]: https://github.com/router-for-me/models/blob/2261ebd4ecc24848fea201af67a76f152286f3c1/devin_models.json
