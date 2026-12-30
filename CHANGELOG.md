# Changelog

## v8.1.38-aug.3

### Release basis

- Previous fork release: v8.1.38-aug.2 (`7a0aa83cdd63e982c108e6db1140fb0c01d3b250`)
- Upstream base: v8.1.38 (`41c5a700726273757b3b754fea054f6ebc31e68d`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: this fork adds the usage filters and pricing breakdown and updates the bundled panel.
- Paired panel / 配套面板: CPAM v1.29.9-aug.2

### English

#### Features

1. Filter usage summaries and performance by requested tier (`requested_speed`), actual mode (`speed`) and outcome
   (`status`). Select multiple values for either speed filter. Responses identify the filters applied.
2. Check `cost_coverage` for each model and API key. Request and token counts distinguish fully priced, partially
   priced and unpriced usage, including requests with a known zero rate.

#### Bug Fixes

1. When the requested speed is missing, the tier sent upstream now takes precedence over the legacy tier. This keeps
   request details and filtered totals consistent when the client and upstream tiers differ.
2. Filtering for failures no longer returns performance samples from successful requests. Cancelling a summary request
   also stops its database query.
3. If older totals lack the details needed for a filter, the summary returns HTTP 409 with
   `summary_precision_unavailable`. Shorten the time range or clear the speed and outcome filters.

#### Compatibility and installation

1. Upgrade CPA to v8.1.38-aug.3 first, reconnect and install CPAM v1.29.9-aug.2 for the new filters. The minimum
   supported panel remains CPAM v1.29.9-aug.1.
2. Docker images and local image builds default to CPAM v1.29.9-aug.2. Database formats and the update protocol are
   unchanged.

### 简体中文

#### 功能

1. 用量汇总和性能统计支持按申请档位（`requested_speed`）、实际处理模式（`speed`）和请求结果（`status`）筛选，两项速度条件均可多选，响应列出实际生效的条件
2. 每个模型和 API Key 都提供 `cost_coverage`，分别列出完整计价、部分计价和未计价的请求数与 Token 数，可识别已知价格为零的请求

#### 修复

1. 缺少申请速度时，优先使用发往上游的档位，再读取旧版档位，客户端申请与实际发出档位不同时，明细和筛选汇总采用同一档位
2. 只看失败请求时，性能统计不再返回成功请求的样本；取消汇总请求时，服务端也会停止对应的数据库查询
3. 历史汇总缺少筛选所需的明细时，汇总接口返回 HTTP 409 和 `summary_precision_unavailable`，可缩短时段或清空速度和结果筛选

#### 兼容性与安装

1. 先升级 CPA 至 v8.1.38-aug.3，重新连接后安装 CPAM v1.29.9-aug.2 即可使用新筛选；最低支持的面板仍为 CPAM v1.29.9-aug.1
2. Docker 镜像和本地镜像构建默认使用 CPAM v1.29.9-aug.2，数据库格式和更新协议保持不变

## v8.1.38-aug.2

### Release basis

- Previous fork release: v8.1.31-aug.2 (`2585496a8c5e251949487772cc8753de86b0ba7f`)
- Upstream comparison:
  [v8.1.31 through v8.1.38](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.31...v8.1.38), ending at
  `41c5a700726273757b3b754fea054f6ebc31e68d`
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: this fork adapts selected upstream changes to model discovery, authorization, image routing,
  tool calls and streaming. Selected follow-ups through `987252cfc0cb326c882aeb04547779ab6d41ffbe` cover refresh,
  connection cleanup and event ordering. This fork adds native auto-compaction, quota reserves, routing previews,
  usage diagnostics and cost reviews. Panel version checks, test isolation and packaging are also fork changes.
- Paired panel / 配套面板: CPAM v1.29.9-aug.1

### English

#### Features

1. Set `routing.quota-reserve-percent` to stop assigning requests at a chosen remaining percentage. A value of 0
   disables it. If all eligible accounts are reserved, CPA returns HTTP 429 with `quota_reserved`.
2. Preview routing for a saved API key, model and protocol with `POST /v0/management/routing/preview`. Inspect matches,
   limits and exclusions without running inference, reserving budget or advancing round-robin selection.
3. Quota status separates the last success, last attempt and next retry. Consumption estimates use up to 32 successful
   readings per credential and exclude readings from a previous account.
4. Inspect up to 16 recent attempts per request, including transport, destination, response source and waits. First
   output timing excludes empty frames, role announcements and errors.
5. Compare requested and returned speed tiers by model and provider over the last 24 hours. Observations cover
   successful, completed generation requests.
6. Enable or disable models in batches. Update a discovered model's price by billing name without changing its
   definition. Review a cost recalculation for a model or time range before applying it to historical usage.
7. For locally routed Claude Code sessions on supported GPT models with official Codex OAuth, enable
   `claude-code.gpt-native-compaction` and set `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1` in the client. It is off by default.
8. Compatible channels can use `api-format: responses` instead of the default `chat`.
   Model settings override the channel. Payload rules can now target a provider or named channel.
9. Updated default models and rates include Claude Opus and Sonnet 5.6, Gemini Neon and Helium, Kimi K3.2 Flash and
   Muse Image 2.0. Missing prices remain distinct from zero rates.
10. Copilot lists models available to the connected account and retries failed discovery.
    Devin refreshes model capabilities while retaining local compatibility entries.
11. Use `-check-config` for a read-only JSON report of errors and warnings. Warnings alone permit success, while `-t`
    still fails on warnings. Both commands report output failures.

#### Bug Fixes

1. Batch quota refresh checks the current account and restrictions again before dispatch. A rate limit or a denied
   quota lookup no longer marks an account as banned.
2. Sign-in status distinguishes authorization, saving and activation for Claude, Antigravity and Devin. A skipped
   renewal no longer reports a successful refresh or clears a previous failure.
3. A request that retries counts once against the request budget. Each attempt with reported usage contributes its
   own tokens and cost, including failed attempts that consumed tokens.
4. Manual cleanup affects only the previewed records. Late arrivals are kept. An expired or changed preview returns
   HTTP 409. Multipage exports use a fixed snapshot and stop if it expires.
5. Cost recalculation excludes new events after review. A changed price, catalog or reviewed event invalidates the
   confirmation with HTTP 412.
6. Native auto-compaction returns the record in the summary format Claude Code expects, avoiding a second request.
   Custom `PreCompact` instructions and unrecognized templates are preserved.
7. Image generation and editing select the format for the actual route on each attempt, including retries.
8. Streaming preserves output preceding a refusal and reports truncated tool arguments. Tool results stay with their
   calls even when tools share a name. Gemini Interactions counts separately reported reasoning tokens once.
9. Codex Persistent turns keep their original deadline on follow-up requests. Switching from WebSocket to HTTP
   releases the old connection.
10. Built-in SDK stream translators accept an omitted state pointer. Gemini CLI handles split frames and empty arrays.
11. Saving a configuration reports directory sync failures even when the target file has already been replaced.
    Route diagnostics keep independent snapshots of quota and reset information.
12. Automatic and manual installations of official panels check the server's minimum panel version.
    If a version fails the check, the installed file stays in place.

#### Dependencies

1. Updated Gin to 1.13.0, GJSON to 1.22.2, pgx to 5.14.1 and WebRTC to 4.2.32. Refreshed the JavaScript handler and
   Codex service tier plugin dependencies.
2. Release checks and native builds now use GoReleaser 2.20.7.

#### Compatibility and installation

1. Upgrade CPA to v8.1.38-aug.2 first, reconnect and install CPAM v1.29.9-aug.1 or later. Docker includes that panel.
   Database formats and the update protocol are unchanged.
2. Finish both upgrades before cleaning up usage, exporting multiple pages or recalculating historical costs.
   Cleanup clients must pass the `preview_id` returned by the preview.
3. Before changing a model, account or caller key, use `/compact` in the original session to create a text summary.
   Native records last up to 30 days and need the original scope and the same CPA management key. Without a configured
   management key, restarting CPA invalidates them.

### 简体中文

#### 功能

1. `routing.quota-reserve-percent` 可指定剩余额度达到多少时暂停分配，设为 0 即关闭，所有可用账号均达到预留线时返回 HTTP 429 和 `quota_reserved`
2. 通过 `POST /v0/management/routing/preview` 预览已保存的 API Key、模型和协议对应的路由，查看匹配结果、限制及排除原因，预览不发送推理请求、不占用预算、不改变轮询顺序
3. 额度状态分别显示上次成功、最近尝试和下次重试时间，消耗估算使用每个凭证最近 32 次成功观测，更换账号后排除原账号的记录
4. 每条请求可查看最近 16 次尝试的传输方式、目标、响应来源和等待时间，首个有效输出计时排除空帧、角色声明和错误事件
5. 可按模型和渠道对比最近 24 小时请求的速度档位与上游返回的档位，统计范围为成功完成的生成请求
6. 支持批量启停模型，可按计费名单独为运行时发现的模型更新价格并保留原定义，按模型或时间范围试算后再确认历史费用重算
7. Claude Code 经本地调度、使用官方 Codex OAuth 和支持的 GPT 型号时，可启用默认关闭的 `claude-code.gpt-native-compaction`
   并在客户端设置 `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1`
8. 兼容渠道可用 `api-format: responses` 替代默认的 `chat`，单个模型的设置优先于渠道设置，请求参数规则可限定供应商或指定渠道
9. 默认模型和费率更新涉及 Claude Opus 与 Sonnet 5.6、Gemini Neon 与 Helium、Kimi K3.2 Flash 和 Muse Image 2.0，缺价与零价分别记录
10. Copilot 按当前账号可用范围展示模型，发现失败后重试，Devin 更新模型能力并保留本地兼容型号
11. 使用 `-check-config` 只读检查配置并输出包含错误和警告的 JSON 报告，仅有警告时返回成功，`-t` 仍将警告视为失败，两个命令都会报告输出失败

#### 修复

1. 批量刷新额度在发出请求前重新检查当前账号和限制状态，限流或额度查询被拒时不再把账号标记为封禁
2. Claude、Antigravity 和 Devin 分别报告授权、保存和生效状态，跳过续期时保留上次错误及原成功时间
3. 同一请求重试时只占用一次请求预算，各次尝试按上游返回的用量分别计入 Token 和费用，包括已消耗 Token 的失败尝试
4. 手动清理仅处理预览时选中的记录，迟到记录会保留，预览过期或范围变化时返回 HTTP 409，跨页导出使用固定快照，快照失效时停止导出
5. 历史重算排除试算后新增的事件，价格、模型目录或已审阅的事件变化时，确认请求返回 HTTP 412
6. 原生自动压缩按 Claude Code 要求的摘要格式返回记录，避免重复请求，保留自定义 `PreCompact` 指令和未识别的模板
7. 图片生成和编辑按每次实际选中的路由确定格式，重试时重新判断
8. 流式响应保留拒绝前的输出，工具参数截断时明确报错，同名工具的结果只归给对应调用，Gemini Interactions 单独上报的思考 Token 只计一次
9. Codex Persistent 续轮沿用原截止时间，从 WebSocket 改用 HTTP 时释放原连接
10. 内置 SDK 流式转换器支持省略状态指针，Gemini CLI 可处理分段到达的数据帧和空数组
11. 保存配置时，即使已替换目标文件也会报告目录同步失败，路由诊断中的额度和重置时间各自保留独立快照
12. 指定标签安装和自动选版均检查官方面板的最低支持版本，目标版本未通过检查时保留已安装的文件

#### 依赖

1. Gin 更新至 1.13.0，GJSON 更新至 1.22.2，pgx 更新至 5.14.1，WebRTC 更新至 4.2.32，同时更新 JavaScript 处理器和 Codex 服务档位插件依赖
2. 发布预检与原生构建统一使用 GoReleaser 2.20.7

#### 兼容性与安装

1. 先升级 CPA 至 v8.1.38-aug.2，重新连接后安装 CPAM v1.29.9-aug.1 或更高版本，Docker 镜像内置该版面板，数据库格式和更新协议保持不变
2. 两端升级完成后再清理用量、跨页导出或重算历史费用，调用清理接口时必须提交预览返回的 `preview_id`
3. 更换模型、账号或调用方 Key 前，在原会话执行 `/compact` 生成文字摘要，原生记录最长保留 30 天，恢复时需沿用原作用域和 CPA 管理密钥，未配置管理密钥时重启 CPA 会使记录失效

## v8.1.31-aug.2

### Release basis

- Previous fork release: v8.1.31-aug.1 (`27ff532170637bf38473a98a36da5c4da63cb13b`)
- Upstream base: v8.1.31 (`4bcc50d0f164888104a1b64a79bb95dd3a459965`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: this fork changes Docker publishing and the bundled panel version.
- Paired panel / 配套面板: CPAM v1.29.8-aug.3

### English

#### Bug Fixes

1. Docker releases now combine the AMD64 and ARM64 images from the same build by digest. This prevents leftover
   architecture tags and removes the need for tag deletion permissions.

#### Distribution and compatibility

1. The version tag and `latest` share one image index. Missing, invalid or duplicate digests stop publication.
2. Docker images and local builds now default to CPAM v1.29.8-aug.3. The panel requires CPA v8.0.23-aug.7 or later.
   Server behavior and data formats are unchanged.

### 简体中文

#### 修复

1. Docker 发布时按摘要合并同一次构建的 AMD64 和 ARM64 镜像，解决临时架构标签残留问题，发布账号无需删除标签的权限

#### 发行与兼容

1. 版本标签和 `latest` 共用同一份多架构镜像清单，任意一个摘要缺失、格式错误或两个摘要相同时停止发布
2. Docker 镜像和本地构建默认配套 CPAM v1.29.8-aug.3，面板要求 CPA v8.0.23-aug.7 或更高版本，后端功能和数据格式保持不变

## v8.1.31-aug.1

### Release basis

- Previous fork release: v8.1.15-aug.1 (`89aeed35b6b4c0ec663f0c27516f82e1fd24fd15`)
- Upstream comparison:
  [v8.1.15 through v8.1.31](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.15...v8.1.31), ending at
  `4bcc50d0f164888104a1b64a79bb95dd3a459965`
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: this fork adapts selected upstream provider, model, routing, translation, Home and plugin changes.
  Grouped performance metrics, cache hit samples, request pagination, Pro Max eligibility, pricing, dependency updates
  and release packaging are fork changes.
- Paired panel / 配套面板: CPAM v1.29.8-aug.1

### English

#### Features

1. Use `/usage/performance` with `group_by` and a matching model, credential or API key filter to compare
   throughput, time to first byte and duration. Without selected values, the group list is empty.
2. Usage totals and charts pair input and cache reads in `tokens.cache_hit` for token-weighted cache hit rates.
3. Codex adds GPT-6.3 Astra for Team, Business, Go, Plus, Pro and eligible Pro Max accounts. Free excludes it.
4. Astra estimates use OpenAI API rates for Fast and Batch and the Codex multiplier for Fast. Above 272,000 input
   tokens, long-context rates apply to the full request. Estimates do not measure subscription charges.
5. Use your own OAuth app to sign in to Google AI Ultra via `--google-ultra-login`, the terminal UI or the panel.
6. Stream with five built-in Ultra models, view monthly quota and reset time, or sign in again for one account.
7. Nano Banana 3 supports generation, masked edits and mixed text and images on Gemini, AI Studio and Vertex.
   Vertex routes this model to `global` even when a region is configured.
8. Vertex can advertise `max-context-length` per model and stream function arguments on supported native routes.
9. Devin adds GPT-6.3 Astra, Ergo 1.0 and SWE-2.1 Priority. Meta adds Muse Ember 1.1.
10. Antigravity discovers Gemini variants per credential. Only variants in the same family can inherit search support.
11. Codex shows Ultra and Persistent on supported clients and models. GPT-6.2 and GPT-6.3 Astra advertise native search.
12. The Codex client catalog adds Ultrafast alongside Fast for GPT-6.2 Sol.
13. Enable `http-to-websockets` per Codex credential independently of the native `websockets` setting.
14. Override `disable-image-generation` per Codex key. Clear the override to inherit the global policy.
15. Add client product names to `client.codex.extra-user-agents` for Codex tool handling without granting login access.
16. Opt into gzip for official Claude requests of 4,096 bytes or more. CPA compresses only when it saves space.
17. Configure Meta HTTP/1.1 pooling separately. When enabled, it defaults to 2 idle connections per host for 60 seconds.
18. Set `cooldown-status-code` from 400 to 599 when all eligible credentials are cooling down. The default is 429.
19. Plugins can report usage beyond token counts. Non-Responses executors can generate compaction summaries.

#### Bug Fixes

1. Cache hit rates include reported zero reads. Missing or invalid reads and cache writes do not count.
2. Multi-credential history queries can use a time index for counts and paging when SQLite lacks index statistics.
3. Repeated registrations count once per client. Model refreshes preserve active restrictions on retained routes.
4. Registered `auto` and exact aliases take priority. Excluded Antigravity and OAuth plugin models remain editable.
5. Codex refreshes reasoning settings by exact model and lists only input types shared by all routes for that model.
6. Pi sees native grammar only on eligible Codex text routes. Home keeps its own model names, visibility and tools.
7. Codex keeps commentary, answers and citations in order and matches late tool results by unambiguous call ID.
8. Codex keeps feature headers over HTTP and WebSocket. Usage for follow-up turns retains the active reasoning effort.
9. Codex retries over HTTP only for eligible handshake rejections before sending a request, never after cancellation.
10. Codex scopes prompt caches by model. A failed WebSocket retry leaves the last completed turn intact.
11. ChatGPT Codex accepts inline audio. Unsupported video fails before dispatch, and Muse gets no automatic image tool.
12. Image requests use eligible credentials. Grok maps 1920x1080 and 1080x1920 to 16:9 and 9:16, defaulting to 2K.
13. Responses to Chat conversion keeps text with each tool call ID and sends attachments with the next user message.
14. Copilot Grok skips unsupported automation tools. Codex and Copilot OpenAI Responses keep numeric tool types.
    Copilot Chat still converts selected fields to integers.
15. Gemini and Antigravity accept field aliases, nulls and numeric enums for tool and thinking settings.
16. Google tool results keep inline media and exact integers. Schema conversion retains shared constraints and `oneOf`.
17. Google Interactions keeps late signatures and tool arguments with the right step, including snapshot-only replies.
18. Google streams preserve error status and retry delays, accept a standalone `[DONE]` and still reject truncated JSON.
19. Antigravity isolates replay by caller and credential, pairs Claude calls missing IDs and keeps valid request IDs.
20. Antigravity honors retry delays for temporary limits and disables accounts on confirmed terms-of-service denials.
21. With a Claude 5.5 output schema, Antigravity passes the schema as an instruction. It preserves `NONE`;
    other tool modes use `AUTO` without an allowed-function list.
22. Claude keeps mid-session system messages and supported tool additions in place, resolving only unique short names.
23. Claude keeps TTLs and drops global scope after a private cache marker. OpenCode child sessions keep separate dates.
24. Claude retries once without gzip on HTTP 415 or an HTTP 400 that explicitly rejects the request encoding.
25. CPA disables a Claude credential on confirmed `account_on_hold` until re-enabled. Expired grants prompt sign-in.
26. Devin waits for a complete thought signature before sending subsequent Claude content or tool calls.
27. Meta and Kimi resolve local tool schema references and retain the original schema when expansion is unsafe.
28. Final Gemini usage overrides previews. Codex replies in Gemini format separate cached, reasoning and visible tokens.
29. Meta retains usage after successful stream delivery, even when the connection closes immediately afterward.
30. Exhausted shared subscriptions return an account-level 429. HTTP 503 lists mixed causes when no route is available.
31. HTTP 405, Cloudflare 1010 and Devin content-policy refusals affect only the current request by default.
32. Canceling before the first chunk avoids a false cooldown. Late confirmed limits update only the credential used.
33. Quota recovery preserves unrelated failures. Renewals update expiry, and each model keeps its own cooldown.
34. Concurrent Codex renewals share results and honor imported outcomes. ChatGPT sign-in uses the initiating session.
35. Linux Codex renewal needs read and search access to the credential directory but only search access to its parents.
36. Files and remote stores retain credential types, aliases and plugin prefixes. Stored API keys skip OAuth refresh.
37. Usage identifies stored keys by index, separately from configured keys. xAI login uses the supplied HTTP client.
38. YAML accepts management keys that match fixed field names while still checking for plaintext copies elsewhere.
39. Home maintains heartbeats during command probes, follows failover and retries feedback without double counting.
40. Plugin route changes during management requests return 409. Legacy plugins loaded mid-stream wait for the next call.
41. Errors omit private account details and sensitive headers but retain the status and trusted retry delay.
42. Home no longer attributes a failed request to a replacement credential when the ownership error is wrapped.

#### Dependencies

1. Building the server, SDK and four plugin examples requires Go 1.27.5. The Docker runtime uses Alpine 3.25.1.
2. Updated Go dependencies include go-git 5.19.5, GJSON 1.21.3, x/crypto 0.62.0 and modernc libc 1.83.3.
3. Release and quality tools now use GoReleaser 2.20.6, Govulncheck 1.11.0 and Prettier 3.10.3.

#### Distribution and compatibility

1. CPA supports CPAM v1.23.1-aug.1 or later. CPAM v1.29.8-aug.1 requires CPA v8.0.23-aug.7 or later.
2. Docker bundles CPAM v1.29.8-aug.1 on both architectures. Publish CPAM before image builds; install CPA before CPAM.
3. Management API `/v0`, SDK `/v6` and plugin ABI 1 remain in use. Schema 13 lets plugins omit request bodies by phase.
4. SQLite rebuilds cache hit samples from retained requests on upgrade, preserving costs and the usage data format.
5. Gemini 4 Neon, Nano Banana 3 and Muse Ember 1.1 have no default price until provider rates are verified.
6. The Codex catalog hides GPT-5.6 Sol and Terra and suggests GPT-6.2 Sol and GPT-6.1 Terra, respectively.
7. Google AI Ultra uses Gemini Interactions. Home handles login centrally. Only monthly exhaustion pauses all models.
8. Existing streams report the configured cooldown code in an error event. The original 429 and retry delay stay intact.
9. Codex hides Persistent below client 0.177.0. Models also need instructions and a positive time budget per turn.
10. Google AI Ultra returns 501 for `countTokens` and `responses/compact`, which it does not support.
11. CPA skips invalid plugin management routes and routes that conflict with built-in paths. Management callbacks
    omit authentication headers and the resource session cookie.

### 简体中文

#### 功能

1. `/usage/performance` 按 `group_by` 及相应筛选值比较各模型、凭证或 API Key 的吞吐量、首字节耗时和总耗时，未选择对应值时分组为空
2. 用量汇总和图表通过 `tokens.cache_hit` 返回同一批请求的输入量与缓存读取量，可按 Token 加权计算命中率
3. Codex 的 Team、Business、Go、Plus、Pro 和符合条件的 Pro Max 账号新增 GPT-6.3 Astra，Free 套餐不包含该模型
4. Astra 按 OpenAI API 的 Fast 和 Batch 费率或 Codex Fast 倍率估算费用，输入超过 272,000 个 Token 时，整次请求按长上下文费率计价；估算值与订阅实际扣费分开记录
5. 使用自有 OAuth 应用，通过 `--google-ultra-login`、终端界面或面板登录 Google AI Ultra
6. Google AI Ultra 的五个内置模型支持流式推理，可查看月度剩余额度和重置时间，也可指定账号重新登录
7. Gemini、AI Studio 和 Vertex 支持用 Nano Banana 3 生成和编辑图片，可使用蒙版并保留图文混合结果；Vertex 始终将该模型路由到 `global`，即使已指定区域
8. Vertex 可按模型声明 `max-context-length`，支持的原生接口可开启流式函数参数
9. Devin 新增 GPT-6.3 Astra、Ergo 1.0 和 SWE-2.1 Priority，Meta 新增 Muse Ember 1.1
10. Antigravity 按凭证发现 Gemini 模型变体，搜索能力仅在同一模型组内继承
11. Codex 按模型和客户端能力显示 Ultra 与 Persistent，GPT-6.2 和 GPT-6.3 Astra 声明支持原生搜索
12. Codex 客户端目录为 GPT-6.2 Sol 增加 Ultrafast 档位，保留 Fast 档位
13. Codex 可按凭证开启 `http-to-websockets`，与原生 `websockets` 开关独立
14. Codex 可按密钥设置 `disable-image-generation`，清空后继承全局生图策略
15. `client.codex.extra-user-agents` 可添加适用 Codex 工具规则的客户端产品名，登录权限保持不变
16. Claude 官方接口可选 gzip，正文至少为 4,096 字节且压缩后更小时才启用
17. Meta 可单独配置 HTTP/1.1 连接池，启用后每台主机默认保留 2 条空闲连接，空闲超时为 60 秒
18. 所有可用凭证均在冷却时，`cooldown-status-code` 可指定客户端状态码，范围为 400 至 599，默认 429
19. 插件可单独上报 Token 以外的计量数据，非 Responses 执行器也可生成上下文压缩摘要

#### 修复

1. 计算缓存命中率时，明确上报零读取的请求计入样本，忽略读取量缺失或无效的请求，缓存写入量不计入命中量
2. SQLite 缺少索引统计时，多凭证请求明细可按时间索引计数和分页
3. 同一客户端重复注册同一模型只计一次，刷新模型时保留仍适用于现有路由的限制
4. 显式注册的 `auto` 和完整别名优先使用，已排除的 Antigravity 和 OAuth 插件模型仍可编辑
5. Codex 按精确型号更新推理设置，同名模型只展示各条路由共同支持的输入类型
6. Pi 仅在符合条件的 Codex 文本路由上显示原生语法支持，Home 保留自己的模型名称、可见性和工具能力
7. Codex 按顺序保留说明、正文和引用，跨消息返回的工具结果按唯一调用 ID 匹配
8. HTTP 和 WebSocket 请求保留 Codex 功能请求头，续接请求按当时的推理档位记录用量
9. Codex 仅在请求尚未发出且握手拒绝符合重试条件时改用 HTTP，已取消的请求停止重试
10. Codex 按模型隔离提示缓存，WebSocket 重试失败后仍保留上一次已完成的对话
11. ChatGPT Codex 支持内联音频，发送前拒绝不支持的视频输入，Muse 不再自动添加生图工具
12. 图片请求仅选用符合条件的凭证，Grok 将 1920x1080 和 1080x1920 映射为 16:9 和 9:16，默认使用 2K
13. Responses 转 Chat 时，按调用 ID 匹配并行工具结果和原文，图片和文件随下一条用户消息发送
14. Copilot Grok 过滤不支持的自动化工具，Codex 和 Copilot 的 OpenAI Responses 路由保留工具参数的数值类型，Copilot Chat 仍会把指定字段转为整数
15. Gemini 和 Antigravity 的工具与思考设置兼容字段别名、空值和数字枚举
16. Google 工具结果保留内联媒体和精确整数，Schema 转换保留共有约束及 `oneOf` 互斥语义
17. Google Interactions 将延迟到达的签名和工具参数归入对应步骤，也能处理仅返回完整快照的响应
18. Google 流式响应保留错误状态和重试时间，识别独立的 `[DONE]`，遇到截断的 JSON 仍会报错
19. Antigravity 按调用方和凭证隔离历史回放，匹配缺少 ID 的 Claude 工具调用与结果，保留有效请求 ID
20. Antigravity 遇到临时限额时遵守重试间隔，收到明确的服务条款拒绝后停用对应账号
21. 通过 Antigravity 调用 Claude 5.5 并提供输出 Schema 时，CPA 将格式要求写入指令；工具模式为 `NONE` 时保留原值，其他模式改为 `AUTO` 并移除允许调用的函数名单
22. Claude 保留会话中途的系统消息和受支持的新增工具，仅在短工具名唯一时解析对应工具
23. Claude 保留缓存 TTL，私有缓存标记之后的内容不再标为全局缓存，OpenCode 子会话分别记录日期
24. Claude 请求收到 HTTP 415，或收到明确拒绝正文编码的 HTTP 400 时，使用未压缩的原文重试一次
25. CPA 确认 Claude 返回 `account_on_hold` 后停用对应凭证，直至手动重新启用；授权过期时提示重新登录
26. Devin 转 Claude 时等待思考签名完整后再发送后续内容或工具调用
27. Meta 和 Kimi 展开工具 Schema 中的本地引用，无法安全展开时保留原定义
28. Gemini 正式用量优先于预览值，Codex 转 Gemini 时分别统计缓存、推理和可见输出 Token
29. Meta 流式响应交付成功后，即使连接立即关闭也保留用量
30. 共享订阅额度耗尽时返回账号级 429，多种原因同时导致无可用路由时通过 503 列出原因
31. HTTP 405、Cloudflare 1010 和 Devin 内容策略拒绝默认仅影响当前请求
32. 首块返回前取消请求不再误触发冷却，随后确认的限额只更新实际使用的凭证
33. 额度恢复时保留其他独立故障，续期后更新到期时间，单个模型的冷却不再影响其他模型
34. 同一份 Codex 授权的并发续期共用结果，保留导入的续期状态，ChatGPT 登录绑定发起会话
35. 在 Linux 上续期 Codex 凭证时，凭证目录需要读和搜索权限，上级目录只需搜索权限
36. 本地文件和远端存储保留认证类型、别名及插件前缀，存储的 API Key 跳过 OAuth 续期
37. 存储密钥的用量以凭证索引标识，与配置密钥分开统计，xAI 登录沿用调用方提供的 HTTP 客户端
38. YAML 允许管理密钥与固定字段同名，仍会检查其他位置的明文副本
39. Home 在命令探测期间保持心跳，故障转移后使用当前目标，重试状态反馈时不重复计量
40. 请求期间插件管理路由发生变化时返回 409，流中途加载的旧插件等待下一次完整请求
41. 错误响应省略私有账号信息和敏感响应头，保留状态码与可信重试时间
42. 凭证被替换后，即使归属错误经多层传递，Home 也不会把旧请求的失败记到新凭证上

#### 依赖

1. 编译服务端、SDK 及四个插件示例至少需要 Go 1.27.5，Docker 运行镜像使用 Alpine 3.25.1
2. Go 依赖更新包括 go-git 5.19.5、GJSON 1.21.3、x/crypto 0.62.0 和 modernc libc 1.83.3
3. 发布和检查工具更新至 GoReleaser 2.20.6、Govulncheck 1.11.0 和 Prettier 3.10.3

#### 发行与兼容

1. CPA 最低支持 CPAM v1.23.1-aug.1，配套面板 CPAM v1.29.8-aug.1 最低要求 CPA v8.0.23-aug.7
2. 两种架构的 Docker 镜像均内置 CPAM v1.29.8-aug.1，构建镜像前先发布面板，安装时先升级 CPA，再升级面板
3. 沿用管理 API `/v0`、SDK `/v6` 和插件 ABI 1，Schema 13 支持插件按回调阶段省略请求正文
4. 升级时 SQLite 根据保留的请求明细重建缓存命中样本，原有费用和用量数据格式保持不变
5. Gemini 4 Neon、Nano Banana 3 和 Muse Ember 1.1 的原厂费率尚未核实，暂列为未定价
6. Codex 目录隐藏 GPT-5.6 Sol 和 Terra，分别推荐改用 GPT-6.2 Sol 和 GPT-6.1 Terra
7. Google AI Ultra 使用 Gemini Interactions，Home 由控制面管理登录，仅在月额度耗尽时暂停该凭证的所有模型
8. 已开始的流通过错误事件返回配置的冷却状态码，内部保留原始 429 和重试时间
9. Codex 客户端版本低于 0.177.0 时隐藏 Persistent，模型还需提供该模式的指令与有效的单轮时间预算
10. Google AI Ultra 暂不支持 `countTokens` 和 `responses/compact`，调用时返回 501
11. 插件管理路由会跳过无效路径和与内置路由冲突的路径，管理回调不再传递认证请求头和资源会话 Cookie

## v8.1.15-aug.1

### Release basis

- Previous fork release: v8.1.11-aug.1 (`237df052aac533df6eeef663a517dbca2fb5b988`)
- Upstream comparison:
  [v8.1.11 through v8.1.15](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.11...v8.1.15), ending at
  `720de54a1f26acd9dc50b08ae7132ba5ba2fbc80`
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: selected upstream authentication, provider, tool, configuration, and stream-delivery changes were
  adapted to this fork's existing APIs. Management recovery, custom Claude-compatible probes, caller-scoped WebSocket
  caches, request performance and billing corrections, `[1m]` compatibility, dependency updates, and release preparation
  are fork changes.
- Paired panel / 配套面板: CPAM v1.29.5-aug.1

### English

#### Features

1. Configure the general, Codex client, and Devin model catalogs independently with a URL or server-local absolute path.
   Startup, configuration reload, and manual refresh use the same source and proxy settings;
   failed reads retain the last valid catalog.
2. Discover models and test connectivity for a custom Claude-compatible API key, including an unsaved draft.
   Saved keys stay bound to their configured origin and path; redirects retain the same HTTPS origin and public-address
   checks.
3. Copilot Grok supports fixed model routes and Responses tool conversion, including custom tools and client tool
   search. Malformed or truncated calls report a failure.
4. Request history filters client-requested modes separately from observed processing modes.
   Performance queries return throughput, first-response time, and total-duration statistics.
5. Explicit Codex reset-credit selection preserves the selected credit and operation IDs and validates current
   eligibility. Unknown operation outcomes retain the existing no-replay behavior.

#### Bug Fixes

1. Edit YAML without losing its original encoding, BOM, line endings, scalar spelling, or archived documents.
   Conditional saves still reject a changed file before replacing it.
2. Management sign-in reports the next available verification time separately from the source-IP ban deadline.
   A successful recovery sign-in preserves the ban for unverified credentials.
3. Plugin sign-in migrates credentials to `.json` names only for the matching provider, account, and file version.
   Targeted sign-in completes after persistence and publication; failures preserve the previous credential.
4. Claude retains account plan information, caller-selected cache TTLs, credential-scoped device and session identity,
   rate-limit response headers, and billing continuity after payload rules rewrite the system prompt.
5. Antigravity retains refreshed tokens and scopes before publishing a terminal account state.
   Reasoning replay, signature aliases, numeric thinking levels, and tool results preserve the credential and request
   that own them.
6. Codex service tiers share one normalization rule; GPT-6 local token estimation is updated.
7. Gemini and Vertex preserve response identity, tool arguments, usage, and finish reasons across protocol conversions.
   Kimi recognizes event-only terminal responses; AI Studio retains received content and usage when its relay fails.
   Gemini CLI streams retain text and usage with the updated JSON parser.
8. Scheduler rejections retain the upstream status, body, and trusted retry delay.
   Safe redispatch uses the same eligible-pool snapshot; pool-wide overload closes a Responses WebSocket with code 1013.
   Plugin and WebSocket completion wait for delivery confirmation.
9. Responses WebSocket tool caches are isolated by authenticated caller and session, or by connection when caller
   identity is absent.
10. `[1m]` hints retain the selected model snapshot through final target validation;
    provider-advertised context limits still apply.
11. Billing and historical recalculation read canonical accounting evidence when recorded tiers conflict.

#### Dependencies

1. The existing Go modules retain Go 1.27.4 and adopt the compatible dependency releases available on 2026-12-07,
   including GJSON 1.21.2, SJSON 1.2.12, x/crypto 0.60.0, and modernc libc 1.83.0. Prettier is 3.10.2.

#### Distribution and compatibility

1. Docker images pair both architectures with CPAM v1.29.5-aug.1. Publish the panel before the server image build;
   when installing this pair, upgrade CPA before the panel.

### 简体中文

#### 功能

1. 通用、Codex 客户端与 Devin 模型目录可分别使用 URL 或服务器上的绝对文件路径；启动、配置热更新与手动刷新共用来源和代理设置，读取失败时保留最近有效目录
2. 自定义 Claude 兼容渠道支持模型发现和连通性测试，也可测试尚未保存的密钥草稿；已保存凭证限定到配置的来源与路径，重定向保留同一 HTTPS 来源和公开地址检查
3. Copilot Grok 支持固定模型和 Responses 工具转换，包括自定义工具与客户端工具搜索；工具调用无效或截断时明确失败
4. 请求明细分别筛选客户端申请模式与实际处理模式；性能查询提供输出吞吐、首响应和总耗时统计
5. 显式选择 Codex 重置券时保留原券 ID 和操作 ID，并检查当前资格；结果未知时继续停止自动重放

#### 修复

1. YAML 编辑保留原编码、BOM、行尾、标量原文与归档文档；条件保存仍在替换前拒绝已变化的文件
2. 管理登录分别报告下次可验证时间和来源 IP 的真实封禁期限；恢复登录成功后，未验证凭证仍受原封禁约束
3. 插件登录按供应商、账号和文件版本将旧凭证迁移为 `.json` 文件名；指定账号重登在持久化和发布完成后才成功，失败时保留原凭证
4. Claude 保留账号套餐、调用方指定的缓存 TTL、凭证作用域的设备与会话身份、限流响应头，以及规则重写 system 后的账单连续信息
5. Antigravity 先保存轮换 token 与 Scope，再发布账号终态；推理回放、签名别名、数值 thinkingLevel 和工具结果保持原凭证与请求归属
6. Codex 共用档位规范化规则，并更新 GPT-6 本地 Token 估算
7. Gemini 与 Vertex 在协议转换中保留响应身份、工具参数、用量和结束原因；Kimi 识别仅含事件的终态，AI Studio 在中继失败时保留已收内容与用量；Gemini CLI 在 JSON
   解析器更新后继续保留流式文本和用量
8. 调度拒绝保留原状态、正文与可信等待期限；安全重派共用同资格池快照，全池过载时 Responses WebSocket 以 1013 关闭；插件和 WebSocket 等待实际交付后确认完成
9. Responses WebSocket 工具缓存按已认证调用方与会话隔离，缺少调用方身份时限定到单连接
10. `[1m]` 提示在最终模型校验前保留已选快照，上游公告的上下文限制继续生效
11. 档位冲突时，计价与历史重算读取原始账单证据

#### 依赖

1. 现有 Go 模块保留 Go 1.27.4，采用截至 2026-12-07 可用的兼容依赖版本，包括 GJSON 1.21.2、SJSON 1.2.12、x/crypto 0.60.0 和 modernc libc
   1.83.0；Prettier 为 3.10.2

#### 发行与兼容

1. 两种架构的 Docker 镜像均配套 CPAM v1.29.5-aug.1；构建服务器镜像前先发布面板，安装这组版本时先升级 CPA，再升级面板

## v8.1.11-aug.1

### Release basis

- Previous fork release: v8.1.3-aug.5 (`5585e05ae78e5caec1c3fe4044c895c6ac5f55c6`)
- Upstream comparison: [v8.1.3 through v8.1.11](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.3...v8.1.11),
  ending at `52532d8f3d082d21360a192c6d76c8783847de97`
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Commit attribution: selected upstream changes were adapted in this fork.
  The multimode request filter, dependency refresh, and release preparation are fork changes.
- Paired panel / 配套面板: CPAM v1.29.3-aug.1

### English

- Filter request details by multiple processing modes. The detail list and CSV and JSON exports use the same selection.
- Codex credential refresh distinguishes requests that were never sent from requests whose result is unknown.
  It stops replaying refreshes with an unknown outcome.
- Codex and Copilot keep stream delivery and failure reporting consistent with the output sent to the client.
  Gemini and Vertex report a truncated response when a stream ends after a continuation marker without a final event.
- Configuration and usage recovery retain the last usable data when a write or import fails.
  A partial YAML save reports its status so the panel can read back the current file.
- Docker images include CPAM v1.29.3-aug.1 on both architectures. Keep CPA at or above the minimum required by the
  chosen panel; for this pair, upgrade CPA before upgrading the panel.

### 简体中文

- 请求明细可同时按多种实际处理模式筛选，明细列表、CSV 和 JSON 导出使用同一筛选条件
- Codex 凭证续期区分请求尚未发送和结果不明，结果不明时停止重复发送续期请求
- Codex 与 Copilot 的流式交付及错误回报跟随实际发送给客户端的内容；Gemini 和 Vertex 收到继续信号后缺少流结束事件时报告响应中断
- 配置写入或用量导入失败时保留可用数据；YAML 部分保存时报告实际状态，面板可重新读取当前文件
- 两种架构的 Docker 镜像均内置 CPAM v1.29.3-aug.1；升级这组版本时先更新 CPA，再更新面板

## v8.1.3-aug.5

### Release basis

- Upgrade baseline: v8.0.23-aug.7
- Upstream releases compared: v8.0.23 through v8.1.3
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Fork changes: v8.1.3-aug.4 with a corrected test fixture for conflicting Codex tool snapshots
- Paired panel / 配套面板: CPAM v1.29.2-aug.1

### English

- Upgrade CPA first, then open System to check or update the panel. Docker images include CPAM v1.29.2-aug.1.
  The minimum supported panel is v1.23.1-aug.1.
- Official panel updates select the newest stable release compatible with the running server.
  CPA keeps the installed panel when no compatible update is available.
- Set `remote-management.session-ttl-seconds` to an integer from `0` to `9223372036`. Omit it or set it to `0`
  to disable time-based expiry. Positive values count from sign-in. Changes apply to active sessions;
  sign-out, authorization changes, and server restarts still revoke sessions.
- Use device sign-in for GitHub Copilot and reauthenticate a selected provider account without replacing another
  account's credentials. Codex has additional sign-in options.
- Streaming responses preserve tool calls, finish reasons, upstream errors, and reported usage. Automatic retries
  stop once output has been delivered.
- The YAML editor checks the saved revision before writing. Catalog refreshes report the result for each source and
  retain the last usable catalog when a source fails.
- Plugins can expose multiple OAuth sign-in entries. The C ABI stays at version 1; hosts and plugins negotiate new
  RPC features.
- Gemini quota checks retain the main quota data and report a partial result when the optional response is invalid.
- Release tests cover stream cancellation before EOF, usage persistence during shutdown, the original four-field
  `auth.Error` literal, and conflicting Codex tool snapshots over HTTP and WebSocket.
  Runtime behavior is unchanged from v8.1.3-aug.1.

### 简体中文

- 先升级 CPA，再到中心信息查看或更新面板；Docker 镜像内置 CPAM v1.29.2-aug.1，最低支持的面板版本为 v1.23.1-aug.1
- 官方面板更新选择与当前服务器兼容的最高稳定版本，没有兼容更新时保留已装面板
- `remote-management.session-ttl-seconds` 支持 `0` 至 `9223372036` 的整数，单位为秒；省略或设为 `0` 时，会话不按时间失效，
  正值从登录时起算；设置变更适用于仍有效的会话，退出、授权变更和服务重启仍会使会话失效
- GitHub Copilot 支持设备登录，Codex 增加登录选项；可为选定的供应商账号重新授权，其他账号的凭证保持原样
- 流式响应保留工具调用、结束原因、上游错误和已报告用量；开始交付输出后停止自动重试
- YAML 编辑器保存前检查文件版本；模型目录按来源显示刷新结果，来源失败时保留上次可用目录
- 插件可提供多个 OAuth 登录入口，C ABI 保持版本 1，新增 RPC 功能由宿主和插件协商启用
- Gemini 额度查询遇到无效的辅助响应时保留主额度，并提示部分数据未取得
- 发布回归覆盖流结束前取消请求、停机保存用量、SDK 错误的四字段位置初始化，以及 HTTP 和 WebSocket 上的 Codex 工具参数冲突；
  产品行为与 v8.1.3-aug.1 一致

## v8.1.3-aug.4

### Release basis

- Previous native release: v8.0.23-aug.7
- Upstream releases compared: v8.0.23 through v8.1.3
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Fork changes: v8.1.3-aug.3 with the two macOS archives built on an Intel GitHub-hosted runner
- Paired panel / 配套面板: CPAM v1.29.2-aug.1

### English

- Upgrade CPA first, then open System to check or update the panel. Docker images include CPAM v1.29.2-aug.1.
  The minimum supported panel is v1.23.1-aug.1.
- Official panel updates select the newest stable release compatible with the running server.
  CPA keeps the installed panel when no compatible update is available.
- Set `remote-management.session-ttl-seconds` to an integer from `0` to `9223372036`. Omit it or set it to `0`
  to disable time-based expiry. Positive values count from sign-in. Changes apply to active sessions;
  sign-out, authorization changes, and server restarts still revoke sessions.
- Use device sign-in for GitHub Copilot and reauthenticate a selected provider account without replacing another
  account's credentials. Codex has additional sign-in options.
- Streaming responses preserve tool calls, finish reasons, upstream errors, and reported usage. Automatic retries
  stop once output has been delivered.
- The YAML editor checks the saved revision before writing. Catalog refreshes report the result for each source and
  retain the last usable catalog when a source fails.
- Plugins can expose multiple OAuth sign-in entries. The C ABI stays at version 1; hosts and plugins negotiate new
  RPC features.
- Gemini quota checks retain the main quota data and report a partial result when the optional response is invalid.
- Release tests cover stream cancellation before EOF, usage persistence during shutdown, and the original
  four-field `auth.Error` literal. Runtime behavior is unchanged from v8.1.3-aug.1.

### 简体中文

- 先升级 CPA，再到中心信息查看或更新面板；Docker 镜像内置 CPAM v1.29.2-aug.1，最低支持的面板版本为 v1.23.1-aug.1
- 官方面板更新选择与当前服务器兼容的最高稳定版本，没有兼容更新时保留已装面板
- `remote-management.session-ttl-seconds` 支持 `0` 至 `9223372036` 的整数，单位为秒；省略或设为 `0` 时，会话不按时间失效，
  正值从登录时起算；设置变更适用于仍有效的会话，退出、授权变更和服务重启仍会使会话失效
- GitHub Copilot 支持设备登录，Codex 增加登录选项；可为选定的供应商账号重新授权，其他账号的凭证保持原样
- 流式响应保留工具调用、结束原因、上游错误和已报告用量；开始交付输出后停止自动重试
- YAML 编辑器保存前检查文件版本；模型目录按来源显示刷新结果，来源失败时保留上次可用目录
- 插件可提供多个 OAuth 登录入口，C ABI 保持版本 1，新增 RPC 功能由宿主和插件协商启用
- Gemini 额度查询遇到无效的辅助响应时保留主额度，并提示部分数据未取得
- 发布回归覆盖流结束前取消请求、停机保存用量及 SDK 错误的四字段位置初始化；产品行为与 v8.1.3-aug.1 一致

## v8.1.3-aug.3

### Release basis

- Previous native release: v8.0.23-aug.7
- Upstream releases compared: v8.0.23 through v8.1.3
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Fork changes: v8.1.3-aug.2 plus an SDK compatibility test that runs with the regular Go test build
- Paired panel / 配套面板: CPAM v1.29.2-aug.1

### English

- Upgrade CPA first, then open System to check or update the panel. Docker images include CPAM v1.29.2-aug.1.
  The minimum supported panel is v1.23.1-aug.1.
- Official panel updates select the newest stable release compatible with the running server.
  CPA keeps the installed panel when no compatible update is available.
- Set `remote-management.session-ttl-seconds` to an integer from `0` to `9223372036`. Omit it or set it to `0`
  to disable time-based expiry. Positive values count from sign-in. Changes apply to active sessions;
  sign-out, authorization changes, and server restarts still revoke sessions.
- Use device sign-in for GitHub Copilot and reauthenticate a selected provider account without replacing another
  account's credentials. Codex has additional sign-in options.
- Streaming responses preserve tool calls, finish reasons, upstream errors, and reported usage. Automatic retries
  stop once output has been delivered.
- The YAML editor checks the saved revision before writing. Catalog refreshes report the result for each source and
  retain the last usable catalog when a source fails.
- Plugins can expose multiple OAuth sign-in entries. The C ABI stays at version 1; hosts and plugins negotiate new
  RPC features.
- Gemini quota checks retain the main quota data and report a partial result when the optional response is invalid.
- Release tests cover stream cancellation before EOF, usage persistence during shutdown, and the original
  four-field `auth.Error` literal. Runtime behavior is unchanged from v8.1.3-aug.1.

### 简体中文

- 先升级 CPA，再到中心信息查看或更新面板；Docker 镜像内置 CPAM v1.29.2-aug.1，最低支持的面板版本为 v1.23.1-aug.1
- 官方面板更新选择与当前服务器兼容的最高稳定版本，没有兼容更新时保留已装面板
- `remote-management.session-ttl-seconds` 支持 `0` 至 `9223372036` 的整数，单位为秒；省略或设为 `0` 时，会话不按时间失效，
  正值从登录时起算；设置变更适用于仍有效的会话，退出、授权变更和服务重启仍会使会话失效
- GitHub Copilot 支持设备登录，Codex 增加登录选项；可为选定的供应商账号重新授权，其他账号的凭证保持原样
- 流式响应保留工具调用、结束原因、上游错误和已报告用量；开始交付输出后停止自动重试
- YAML 编辑器保存前检查文件版本；模型目录按来源显示刷新结果，来源失败时保留上次可用目录
- 插件可提供多个 OAuth 登录入口，C ABI 保持版本 1，新增 RPC 功能由宿主和插件协商启用
- Gemini 额度查询遇到无效的辅助响应时保留主额度，并提示部分数据未取得
- 发布回归覆盖流结束前取消请求、停机保存用量及 SDK 错误的四字段位置初始化；产品行为与 v8.1.3-aug.1 一致

## v8.1.3-aug.2

### Release basis

- Previous native release: v8.0.23-aug.7
- Upstream releases compared: v8.0.23 through v8.1.3
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Fork candidate: v8.1.3-aug.1, plus regression tests for stream cancellation and usage persistence during shutdown
- Paired panel / 配套面板: CPAM v1.29.2-aug.1

### English

- Upgrade CPA first, then open System to check or update the panel. Docker images include CPAM v1.29.2-aug.1.
  The minimum supported panel is v1.23.1-aug.1.
- Official panel updates select the newest stable release compatible with the running server.
  CPA keeps the installed panel when no compatible update is available.
- Set `remote-management.session-ttl-seconds` to an integer from `0` to `9223372036`. Omit it or set it to `0`
  to disable time-based expiry. Positive values count from sign-in. Changes apply to active sessions;
  sign-out, authorization changes, and server restarts still revoke sessions.
- Use device sign-in for GitHub Copilot and reauthenticate a selected provider account without replacing another
  account's credentials. Codex has additional sign-in options.
- Streaming responses preserve tool calls, finish reasons, upstream errors, and reported usage. Automatic retries
  stop once output has been delivered.
- The YAML editor checks the saved revision before writing. Catalog refreshes report the result for each source and
  retain the last usable catalog when a source fails.
- Plugins can expose multiple OAuth sign-in entries. The C ABI stays at version 1; hosts and plugins negotiate new
  RPC features.
- Gemini quota checks retain the main quota data and report a partial result when the optional response is invalid.
- Release regressions now cover cancellation before stream EOF and usage persistence during shutdown when SQLite
  starts flushing before a batch is full. Runtime behavior is unchanged from v8.1.3-aug.1.

### 简体中文

- 先升级 CPA，再到中心信息查看或更新面板；Docker 镜像内置 CPAM v1.29.2-aug.1，最低支持的面板版本为 v1.23.1-aug.1
- 官方面板更新选择与当前服务器兼容的最高稳定版本，没有兼容更新时保留已装面板
- `remote-management.session-ttl-seconds` 支持 `0` 至 `9223372036` 的整数，单位为秒；省略或设为 `0` 时，会话不按时间失效，
  正值从登录时起算；设置变更适用于仍有效的会话，退出、授权变更和服务重启仍会使会话失效
- GitHub Copilot 支持设备登录，Codex 增加登录选项；可为选定的供应商账号重新授权，其他账号的凭证保持原样
- 流式响应保留工具调用、结束原因、上游错误和已报告用量；开始交付输出后停止自动重试
- YAML 编辑器保存前检查文件版本；模型目录按来源显示刷新结果，来源失败时保留上次可用目录
- 插件可提供多个 OAuth 登录入口，C ABI 保持版本 1，新增 RPC 功能由宿主和插件协商启用
- Gemini 额度查询遇到无效的辅助响应时保留主额度，并提示部分数据未取得
- 发布回归覆盖流结束前取消请求，以及 SQLite 提前刷新未满批次时停机保存用量；产品行为与 v8.1.3-aug.1 一致

## v8.1.3-aug.1

### Release basis

- Previous fork release: v8.0.23-aug.7
- Upstream releases compared: v8.0.23 through v8.1.3
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Paired panel / 配套面板: CPAM v1.29.2-aug.1

The changes below were adapted for this fork. 以下为当前 fork 的融合与适配改动

### English

- Upgrade CPA first, then check the installed panel version under System. Docker images include CPAM v1.29.2-aug.1.
  The minimum supported panel is `v1.23.1-aug.1`.
- Official panel updates select the newest stable release compatible with the running server.
  If there is no compatible update, CPA keeps the installed panel.
- Set `remote-management.session-ttl-seconds` to an integer from `0` to `9223372036`.
  Omit it or set it to `0` to disable time-based expiry. A positive value counts from sign-in;
  activity does not extend it. Changes apply to sessions that are still active.
  Sign-out, authorization changes, and server restarts still revoke sessions.
- Use device sign-in for GitHub Copilot and reauthenticate a selected provider account without replacing another
  account's credentials. Codex has additional sign-in options.
- Streaming responses preserve tool calls, finish reasons, upstream errors, and reported usage.
  Automatic retries stop once output has been delivered.
- The YAML editor checks the saved revision before writing. Catalog refreshes show the result for each source and retain
  the last usable catalog when a source fails.
- Plugins can expose multiple OAuth sign-in entries. The C ABI stays at version 1, and hosts and plugins negotiate new
  RPC features.
- Gemini quota checks keep the main quota data when the optional response is invalid and report a partial result.

### 简体中文

- 先升级 CPA，再到系统页查看已安装的面板版本；Docker 镜像内置 CPAM v1.29.2-aug.1，最低支持的面板版本为 `v1.23.1-aug.1`
- 官方面板自动更新会选择与当前服务器兼容的最高稳定版本，查不到兼容更新时保留已装面板
- `remote-management.session-ttl-seconds` 可设为 `0` 至 `9223372036` 的整数，单位为秒；省略或设为 `0`
  时，会话不按时间失效；正值从登录时起算，使用面板不会续期；设置变更适用于仍有效的会话，退出、授权变更和服务重启仍会使会话失效
- GitHub Copilot 支持设备登录，Codex 增加登录选项；可为选定的供应商账号重新授权，其他账号的凭证保持原样
- 流式响应保留工具调用、结束原因、上游错误和已报告用量；开始交付输出后停止自动重试
- YAML 编辑器保存前检查文件版本；模型目录按来源显示刷新结果，来源失败时保留上次可用目录
- 插件可提供多个 OAuth 登录入口，C ABI 保持版本 1，新增 RPC 功能由宿主和插件协商启用
- Gemini 额度查询遇到无效的辅助响应时保留主额度，并提示部分数据未取得

## v8.0.23-aug.7 - 2026-11-25

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous fork release: v8.0.23-aug.6
- Paired management panel: CPAM v1.26.0-aug.7

The changes below belong to this fork and follow the previous fork release

### English

- Upgrade CPA before installing CPAM v1.26.0-aug.7, which signs in through the new management session API.
  Existing management key clients remain supported. The Docker image bundles the paired panel.
- Issue revocable management sessions for the panel. Check authorization for OAuth operations, plugin resources, AI
  Studio relays, and xAI video tasks. Keep verified keys usable during the corresponding authentication cooldowns.
- Validate Vertex service account settings, encode Gemini query values, and restrict authenticated upstream redirects to
  the configured origin. Update Gorilla WebSocket for GO-2026-6278.
- Use a covering index for usage event searches while keeping exact counts and pagination.
  Return the time granularity used and distinguish missing metrics from zero values.
- Target edits by credential identity, preserve model aliases, pricing, and unedited YAML, and report saved and applied
  outcomes for plugin changes, maintenance tasks, and data imports and exports.
- Update SQLite, Redis, WebRTC, and the affected Go plugin modules. Run a shared release preflight and verify all native
  archives before publishing.

### 简体中文

- 先升级 CPA，再安装 CPAM v1.26.0-aug.7，新版面板使用管理会话接口登录，原有管理密钥客户端仍可使用，Docker 镜像包含配套面板
- 管理面板使用可撤销的会话，OAuth 操作和插件资源按会话权限校验；AI Studio 中继和 xAI 视频任务校验归属，正确凭证在对应认证冷却期间仍可使用
- 校验 Vertex 服务账号配置，编码 Gemini 查询参数，并将携带凭证的上游重定向限制在已配置的来源；升级 Gorilla WebSocket，修复 GO-2026-6278
- 用量事件搜索使用覆盖索引，保留精确计数和分页；返回实际使用的时间粒度，区分零值和缺失值
- 按凭证身份修改选中项，保留模型别名、价格和未改动的 YAML 值；插件、维护任务和数据导入导出返回实际保存或生效的结果
- 更新 SQLite、Redis、WebRTC 和相关 Go 插件模块；发布流水线共用预检，核对完整的原生归档后再发布

## v8.0.23-aug.6 - 2026-11-21

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v8.0.23-aug.5
- Paired management panel: CPAM v1.26.0-aug.6

This release collects the cumulative changes in the Pyrokine fork since v8.0.23-aug.5 on the v8.0.23 upstream base

### Features

- Refresh exact model IDs, retirement metadata, image capabilities, and discovery for supported providers while
  preserving channel boundaries, account restrictions, and saved model settings
- Apply model enablement and channel-specific Standard, Fast, and Ultrafast settings through the existing catalog;
  retain explicit payload overrides and distinguish requested processing from upstream-confirmed processing
- Support structured prices for context length, region, effective dates, cache-write TTL, processing speed, modality,
  and independent media or tool charges; retain custom prices through default-update previews and adoption
- Preserve immutable request-time pricing receipts alongside current-catalog costs, including selected conditions,
  rate sources, token buckets, additional charges, and specific missing quantities or rates
- Record initial and final forwarding addresses, selected and reported models and providers, and explicit cache-usage
  presence after payload and header overrides; keep omitted cache fields distinct from reported zero usage
- Upgrade historical usage fields in resumable pages, maintain filtered totals and historical repricing progress, and
  retain request-time receipts through backup, import, and export
- Return durable management-write results that distinguish success, rejection, partial changes, and uncertain outcomes;
  use confirmed effects and resource readback when reporting saved state

### Fixes

- Preserve configuration transactions, exact credential numbers, integer and duration validation, session-affinity key
  migration, and dynamic changes published after persistence
- Keep credential snapshots and generations isolated across file, Git, object, and PostgreSQL stores; expose storage
  failures before publishing a successful credential change
- Keep Home selected-only routing within the selected credentials and end connection, plugin, and session resources
  for their owning operation; discard late results from a previous owner
- Reconcile routing aliases, weights, scheduling, quota observations, and cooldown recovery against the current
  credential identity and generation
- Preserve request-scoped unknown and no-retry outcomes, terminal authentication errors, session-cache identity, and
  delivered response state when deciding whether execution can be retried
- Keep Claude fingerprints, session identity, cache TTL, thinking replay, signatures, tool names, and failed-request
  usage consistent across request preparation and response delivery
- Preserve Codex response IDs, HTTP and WebSocket session routing, tool capabilities, quota frames, image usage, and
  terminal errors; apply live configuration and transport changes from the same snapshot
- Preserve Gemini and Vertex native schemas, parallel tool history, signatures, token counting, configured proxies,
  cancellation, and failed-request usage, including Interactions responses
- Isolate Antigravity refresh cancellation and credential generations, retain optional credit-query failures, and
  handle model discovery, final response bodies, multiline SSE, and reasoning replay consistently
- Preserve xAI tool-call identity, image quality and IDs, response rewrites, WebSocket lifetime, raw usage, and
  rate-limit errors across text and image requests
- Preserve Devin Interactions errors, custom tool arguments, final request context, reported model, and the presence
  of cache-usage fields
- Retain Kimi identity and thinking replay, Meta media behavior, and the final request context, errors, and usage of
  Qwen, iFlow, and AI Studio without mixing provider observations
- Keep OpenAI-compatible native Responses, Chat tools, search citations, and Cline responses bound to the final model
  and cache identity; return failed or incomplete terminal responses as errors
- Preserve tool schemas and names, reasoning settings, signatures, reported zero usage, and registered conversion
  behavior across shared protocol translators
- Honor plugin disablement, cancellation, callback ownership, model-stream usage, configuration reads, and actual
  installation results; keep public SDKs and examples consistent with those behaviors
- Apply API-key policies and model, token-counting, and media rules across public HTTP, SSE, and WebSocket routes;
  release observers at completion while retaining original errors and already delivered data
- Bind OAuth attempts, credential mutations, batch refreshes, inspections, and quota queries to the current
  credential; preserve the explicit-confirmation boundary for Codex reset-credit consumption
- Drain and cancel service work within independent shutdown deadlines, retaining recorded usage and costs while
  closing CLI, embedded SDK, Home, and plugin resources
- Preserve segmented request-log recovery, escape injected log characters, redact credentials and proxy URLs, and
  release access-control and WebSocket-relay resources on completion

### Distribution and compatibility

- Use Go 1.27.4, stable go-git dependencies, and the updated terminal UI packages; retain the `/v6` Go module,
  `/v0/management` API, and flat configuration format
- Build Linux, macOS, and Windows AMD64/ARM64 archives on native runners and publish the complete archive set with
  consolidated checksums; retain Linux AMD64/ARM64 Docker images
- Default local management-panel preparation selects CPAM v1.26.0-aug.6
- Verify update identity, database read/write compatibility, inference draining, independent guard recovery, and the
  actual panel publication result before reporting update completion
- Migration required: the management database advances from schema 4 to 5 for durable write results; usage schema
  remains 9 and PostgreSQL format remains 1, with historical usage fields upgraded separately in pages
- Back up the management database before upgrading from aug.5 and review database compatibility before rollback;
  automatic updates that require a database-format change are rejected by the new compatibility checks
- Extended pricing receipts remain in event metadata; older usage readers retain stored events and amounts but omit
  these details, so preserve the original database and model catalog before using older export/import tools
- Install the paired panel before updating an older backend; the first upgrade uses the guard provided by that backend

### 中文

#### 版本依据

- 上游版本：v8.0.23（`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`）
- 分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v8.0.23-aug.5
- 配套管理面板：CPAM v1.26.0-aug.6

本版本汇集 Pyrokine fork 自 v8.0.23-aug.5 以来的累计变更，上游基线保持 v8.0.23

#### 功能

- 更新已支持提供商的精确模型标识、退役信息、图像能力与模型发现，保留渠道边界、账户权限和已保存的模型设置
- 通过现有模型目录控制启用状态和各渠道的标准速度、Fast、Ultrafast，保留显式 Payload 覆盖，分别记录申请与上游确认的处理模式
- 支持按上下文长度、地区、生效时间、缓存写入 TTL、处理速度和模态维护价格，以及独立的媒体或工具收费；默认更新沿用预览与确认，保留自定义价格
- 同时保留不可变的请求时计价凭据与当前目录费用，记录采用的条件、价格来源、Token 分项、额外收费及具体缺失的用量或价格
- Payload 与 Header 覆盖后记录初始和最终转发地址、选用与上游自报的模型和渠道，以及缓存用量是否明确返回，区分未返回与明确为
  0
- 历史用量字段按页升级并支持继续处理，维护筛选汇总和历史重算进度，备份、导入和导出保留请求时计价凭据
- 管理写入持久记录成功、拒绝、部分变更与结果待确认，结合已确认的实际效果和资源读回报告保存结果

#### 修复

- 保留配置事务、凭证数字精度、整数与时长验证、会话亲和键迁移，持久化后再发布动态变更
- 文件、Git、对象和 PostgreSQL 存储按凭证副本与代次隔离，存储失败时先返回错误，再由调用方处理保存结果
- Home 仅选中凭证的路由范围保持有效，连接、插件和会话资源由所属操作结束，旧操作迟到的结果不再生效
- 路由别名、权重、调度、配额观察与冷却恢复按当前凭证身份和代次核实
- 执行重试保留请求级结果未知与禁止重试状态、终态认证错误、会话缓存身份和已交付响应状态
- Claude 请求准备与响应交付保持指纹、会话身份、缓存 TTL、思考重放、签名、工具名称和失败请求用量一致
- Codex 保留响应 ID、HTTP 与 WebSocket 会话路由、工具能力、配额帧、图像用量和终态错误，实时配置与传输使用同一快照
- Gemini、Vertex 与 Interactions 保留原生 schema、并行工具历史、签名、Token 计数、配置代理、取消和失败请求用量
- Antigravity 刷新按取消和凭证代次隔离，保留可选积分查询错误，正确处理模型发现、最终正文、多行 SSE 和思考重放
- xAI 文本与图像请求保留工具调用身份、图像质量与 ID、响应重写、WebSocket 生命周期、原始用量和限流错误
- Devin 保留 Interactions 错误、自定义工具参数、最终请求上下文、返回模型和缓存用量字段是否存在
- 保留 Kimi 身份与思考重放、Meta 媒体行为，以及 Qwen、iFlow、AI Studio 的最终请求上下文、错误和用量，各提供商观察分别归属
- OpenAI 兼容的原生 Responses、Chat 工具、搜索引用和 Cline 响应使用最终模型与缓存身份，失败或不完整终态明确返回错误
- 共享协议转换保留工具 schema 与名称、推理设置、签名、明确为 0 的用量及已注册的转换行为
- 插件停用、取消、回调归属、模型流用量、配置读取和安装结果按真实状态处理，公开 SDK 与示例保持一致
- 公共 HTTP、SSE 与 WebSocket 入口统一执行 API Key 策略和模型、Token 计数、媒体规则，完成后释放观察资源，保留原错误和已交付数据
- OAuth 尝试、凭证修改、批量刷新、巡检和配额查询使用当前凭证，Codex 重置次数消费继续要求明确确认
- 服务关闭按独立期限等待和取消任务，保留已记录用量与费用，结束 CLI、嵌入式 SDK、Home 和插件资源
- 请求日志支持分段恢复，转义注入字符并脱敏凭证与代理 URL，操作结束后释放访问控制和 WebSocket 转发资源

#### 交付与兼容性

- 使用 Go 1.27.4、稳定版 go-git 依赖和新版终端界面包，保留 `/v6` Go module、`/v0/management` API 与扁平配置格式
- Linux、macOS、Windows 的 AMD64／ARM64 安装包由原生 runner 构建，完整制品与合并校验文件一起发布，保留 Linux AMD64／ARM64
  Docker 镜像
- 本地管理面板准备脚本默认选择 CPAM v1.26.0-aug.6
- 更新完成前核实制品身份、数据库读写兼容、等待推理结束、独立守护程序恢复和面板实际发布结果
- 需要迁移：管理数据库为持久写入结果从 schema 4 升级至 5，usage schema 保持 9，PostgreSQL 格式保持 1，历史用量字段另行按页升级
- 从 aug.5 升级前备份管理数据库，回滚前检查数据库兼容性；新版兼容检查会拒绝需要变更数据库格式的自动更新
- 扩展计价凭据保存在事件 metadata，旧用量读取器可读取原事件和已保存金额，扩展明细暂不可读；使用旧版导入导出工具前保留原数据库和模型目录
- 升级旧后端前先安装配套面板，首次升级使用旧后端提供的守护程序

Full changelog: https://github.com/Pyrokine/CLIProxyAPI/compare/v8.0.23-aug.5...v8.0.23-aug.6

## v8.0.23-aug.5 - 2026-10-22

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v8.0.23-aug.4
- Paired management panel: CPAM v1.26.0-aug.5

### Fixes

- Check current Codex reset credits independently of subscription queries and ordinary quota refreshes
- Require at least one currently valid owned credit, preserving eligibility when the applicable count is zero
- Recheck current credits before consumption and check expiration and credential identity again before submission
- Exclude explicitly expired and consumed credits from eligibility evidence while retaining optional details and
  missing, invalid and conflicting count states
- Keep one reset operation in flight per credential and reject changes to the credential, account or proxy during the
  operation
- Clear local quota cooldown only after an explicit upstream confirmation for the same credential, and retain local
  state on failed or uncertain consumption
- Bundle CPAM v1.26.0-aug.5 in both Docker architectures

### Compatibility

- Database schemas remain management 4 and usage 9
- The management API remains `/v0/management` and the existing Go SDK `ResetQuota(context.Context, string)` signature is
  retained
- The native read-only check uses the existing quota-fetch endpoint with `purpose: codex_reset_credit`
- Core and Linux AMD64 native-plugin editions remain separate

### 中文

### 版本依据

- 上游版本：v8.0.23（`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`）
- 分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v8.0.23-aug.4
- 配套管理面板：CPAM v1.26.0-aug.5

### 修复

- Codex 当前重置次数独立核查，订阅查询与普通额度刷新分别处理
- 当前至少持有一次有效机会才允许重置，适用次数为 0 时仍按有效持有次数保留资格
- 消费前重新查询当前次数，发送前再次检查期限与凭证身份
- 明确过期及已消费的机会不作为资格证据，保留可选明细及次数缺失、非法和冲突状态
- 同一凭证只处理一个重置操作，凭证、账户或代理在操作期间变化时停止提交
- 上游明确确认后才清理同一凭证的本地额度冷却，消费失败或结果未知时保留本地状态
- 两种 Docker 架构均内置 CPAM v1.26.0-aug.5

### 兼容性

- 数据库 schema 保持 management 4／usage 9
- 管理 API 保持 `/v0/management`，Go SDK 原有 `ResetQuota(context.Context, string)` 签名保持
- 原生只读核查使用已有 quota-fetch 入口，指定 `purpose: codex_reset_credit`
- core 与 Linux AMD64 native-plugin 安装包分别提供

Full changelog: https://github.com/Pyrokine/CLIProxyAPI/compare/v8.0.23-aug.4...v8.0.23-aug.5

## v8.0.23-aug.4 - 2026-10-21

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v8.0.23-aug.3
- Paired management panel: CPAM v1.26.0-aug.4

### Fixes

- Wait for accepted inference to finish before a systemd update, including uploads, streaming responses, WebSocket turns
  and live media sessions; restore admission when a pre-installation wait fails
- Keep inference paused through installation and process restart, and resume after the update guard exits and pending
  service jobs finish
- Verify release tag, full commit, executable SHA-256, platform and update protocol before installation and during
  health checks and recovery
- Retain recovery backups and reject another update when recovery is incomplete
- Accept client-supplied update attempt IDs and declare this capability to the management panel
- Use Go 1.27.3 for the certificate verification security fix
- Bundle CPAM v1.26.0-aug.4 in both Docker architectures

### Compatibility

- Database schemas remain management 4 and usage 9; this patch adds no schema migration
- The Go SDK module remains `/v6` and the management API remains `/v0/management`
- Core and Linux AMD64 native-plugin editions remain separate
- Update the management panel first when upgrading from an older backend; the first upgrade is still performed by that
  backend's existing guard
- Releases without the current update protocol remain eligible as previous-version recovery artifacts and are rejected
  as new installation candidates

### 中文

### 版本依据

- 上游版本：v8.0.23（`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`）
- 分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v8.0.23-aug.3
- 配套管理面板：CPAM v1.26.0-aug.4

### 修复

- systemd 更新等待已接收的推理结束，覆盖上传、流式响应、WebSocket 推理和实时媒体会话，安装前等待失败时恢复接收
- 安装和进程重启期间持续暂停接收，更新守护程序退出且服务任务结束后恢复
- 安装前及验活、恢复时核对目标版本、完整 commit、程序 SHA-256、平台与更新协议
- 恢复未完成时保留备份，并阻止下一次更新覆盖恢复信息
- 接受客户端提供的更新 attempt ID，并向管理面板声明该能力
- 使用 Go 1.27.3 修复证书校验安全问题
- 两种 Docker 架构均内置 CPAM v1.26.0-aug.4

### 兼容性

- 数据库 schema 保持 management 4／usage 9，本补丁不增加迁移
- Go SDK module 保持 `/v6`，管理 API 保持 `/v0/management`
- core 与 Linux AMD64 native-plugin 安装包分别提供
- 从旧后端升级时先更新管理面板，首次升级仍由旧后端的守护程序执行
- 缺少当前更新协议的旧发布物可用于恢复上一个版本，安装新版本时会被拒绝

Full changelog: https://github.com/Pyrokine/CLIProxyAPI/compare/v8.0.23-aug.3...v8.0.23-aug.4

## v8.0.23-aug.3 - 2026-10-20

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v8.0.23-aug.2
- Paired management panel: CPAM v1.26.0-aug.3

### Fixes

- Handle Cline non-streaming Chat requests through a single upstream stream without increasing the original token limit
- Preserve actual text, reasoning, tool calls, stop reasons and reported usage; unwrap successful `success/data`
  responses and report failed or incomplete responses as errors
- Match update-health versions with or without the standard `v` prefix, including compatibility with older update
  guards; preserve full build identity and per-attempt authentication
- Bundle the released CPAM v1.26.0-aug.3 panel in both Docker architectures

### Compatibility

- Database schemas remain management 4 and usage 9; this patch adds no schema migration
- The Go SDK module remains `/v6` and the management API remains `/v0/management`
- Existing core and native-plugin package distinctions remain unchanged

### 中文

### 版本依据

- 上游版本：v8.0.23（`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`）
- 分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v8.0.23-aug.2
- 配套管理面板：CPAM v1.26.0-aug.3

### 修复

- Cline 非流式 Chat 请求通过一次上游流式请求处理，保持调用方原有 token 上限
- 保留真实正文、思考、工具调用、停止原因和用量，正确读取成功的 `success/data` 包装，失败或不完整响应明确返回错误
- 升级健康检查兼容标准 `v` 前缀及旧版更新守护程序，保留完整构建标识与逐次安装认证
- 两种 Docker 架构均内置已发布的 CPAM v1.26.0-aug.3 面板

### 兼容性

- 数据库 schema 保持 management 4／usage 9，本补丁不增加迁移
- Go SDK module 保持 `/v6`，管理 API 保持 `/v0/management`
- core 与 native-plugin 安装包的能力区别保持不变

**Full Changelog**: https://github.com/Pyrokine/CLIProxyAPI/compare/v8.0.23-aug.2...v8.0.23-aug.3

## v8.0.23-aug.2 - 2026-10-20

### Release basis

- Upstream release: v8.0.23 (`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`)
- Fork point: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v7.3.2-aug.1
- Paired release: CPAM v1.26.0-aug.2

### Changes

- Record canceled downstream delivery as canceled even before the request context is canceled; preserve upstream and
  write failures
- Keep bootstrap replay tests from treating a closed channel as response data
- Give race-test packages a finite 25-minute CI timeout while retaining all tests and the 45-minute job limit

- Preserve exact credential numbers when saving files and comparing quota identities; keep ordinary numeric settings
  compatible
- Restore quota after metadata normalization only when the source material can be verified; isolate legacy numeric
  identities whose precision cannot be proven
- Keep plugin authentication available when quota metadata cannot be validated, with an explicit quota warning
- Keep quota windows, credits, reset allowances and observation times across credential enable/disable changes and
  restart recovery, while isolating credential replacements
- Stop adding successful image records when a text response only reports unused image statistics; retain completed image
  calls with zero reported usage
- Use consistent account scope for quota, reset-credit details and subscription queries; retain available results and
  identify failed auxiliary queries

- Update provider authentication, model metadata, and protocol conversion while retaining the `/v6` SDK module,
  `/v0/management` API, and flat configuration format
- Preserve tool identity, signatures, namespaces, and delivery state across streaming and non-streaming responses
- Keep optional Codex `apply_patch` capability negotiation disabled by default; supported translators convert tool
  declarations, history, and responses without executing patches on the server
- Preserve plugin OAuth identity and nested model callback ownership, and release streams when their callback, context,
  or plugin instance ends
- Query plugin models by the target provider without triggering unrelated discovery
- Preserve plugin error messages and HTTP status codes across RPC and native calls; keep request buffers valid during
  reentrant Windows callbacks
- Classify delivery errors caused by context cancellation as canceled; retain failed status for independent downstream
  write errors
- Return failure from `-t` for invalid configuration without replacing the source configuration with its last-good copy
- Skip empty Claude turns when translating to Gemini and Gemini CLI while preserving attachment rejection
- Preserve Gemini and Gemini CLI tool call IDs, result ordering across user messages, structured results, and
  per-message attachment errors; schema cleanup no longer changes ordinary tool input JSON
- Retain valid signatures in Gemini tool continuations and keep standalone signatures separate
- Preserve pending Gemini tool pairing when an unmatched result becomes user text; retain media defaults for generic
  MIME types and reject invalid data URLs in base64 sources
- Preserve Claude tool pairing for interrupted calls, late results, and colliding IDs; retain image results, cache
  controls, and reversible tool names
- Use declared wire names for Claude tool additions, removals and inline replacements; preserve caller-owned MCP and
  server tools
- Restore redacted reasoning, recognize prefill restrictions across model versions, and report unsupported content
  without logging request payloads; byte request conversion returns an empty body on attachment errors
- Deduplicate repeated complete Gemini function-call snapshots in streaming and non-streaming responses; preserve call
  identity and reject conflicting snapshots with an SDK 502 error
- Preserve late and interleaved Claude tool calls; validate fragmented arguments against complete snapshots and return
  SDK 502 errors for conflicting input
- Convert native Claude Messages JSON while preserving model identity, content order, citations, reasoning signatures,
  and cache usage
- Mark Claude Responses incomplete when the token limit is reached or the provider pauses the turn
- Reject Responses requests when conversion removes all usable content from any user message, returning an error before
  contacting the provider
- Preserve tool namespaces and reversible names across Responses and Chat declarations, history, tool choices, and
  responses
- Return a failure for inconsistent custom apply_patch calls instead of a completed response; HTTP errors do not expose
  internal conflict details
- Preserve valid Codex audio, file references, stringified image tool results, and reversible tool names
- Apply final payload rules to Codex local token counts and select the tokenizer from the final model
- Deliver remaining tool arguments from complete snapshots; reject conflicting snapshots with SDK 502 errors over HTTP
  and WebSocket
- Return generated Codex images across streaming and non-streaming responses
- Preserve Gemini inline media and file references when translating to Codex
- Keep Interactions URI attachments and developer instructions; reject user turns emptied by unsupported media
- Preserve HTTP(S) Interactions images and documents, ordered tool results, structured payloads, and reversible tool
  names in Claude conversions
- Report Claude provider errors as failed Interactions and ignore later response frames
- Preserve Gemini and Antigravity Interactions parallel tool history and thought summaries
- Preserve late Interactions tool identities and ordinary argument prefixes; reject inconsistent source identities,
  snapshots and stop boundaries, and report premature source EOF as failure
- Preserve explicit zero cache usage fields and valid continuation signatures
- Retain valid signatures with visible text, tool calls, and inline media; return no byte request body after attachment
  rejection
- Preserve HTTP(S), file ID and inline image inputs when translating Claude requests to Codex
- Keep tool-result ordering, explicit tool choices and typed web search sources
- Preserve compatible Grok reasoning and Schema unions; reject conflicting completed tool arguments without a successful
  stream ending
- Finalize Gemini Responses when a complete, consistent usage tail arrives; preserve the finish reason and mark the
  active message incomplete for `MAX_TOKENS`; use `cpaUsageMetadata` only when `usageMetadata` is absent
- Refresh Devin metadata independently in Home mode; `local-model` still disables remote catalog refresh
- Use valid GLM-5.2 1M request model identifiers while retaining catalog thinking levels and output token limits
- Measure first-token latency from effective output across Chat, Responses, Claude Messages and Gemini streams,
  excluding keepalive and metadata-only frames
- Honor per-request proxy selection for protected TLS requests; retain integer fields in Codex Desktop tools sent to
  Google providers
- Keep the served image model in usage records after completion; ignore late model metadata while preserving image
  stream bytes, usage and service tier
- Apply quota-aware routing changes immediately, including supported aliases and session affinity, without restarting
  the service
- Preserve newer saved credential settings when an older watcher update arrives
- Keep Home authoritative for account models while preserving plugin model discovery
- Apply reasoning updates to custom Claude models while retaining manual or adaptive mode
- Preserve normalized Claude thinking settings and keep summary display changes independent
- Exclude management endpoints from ordinary request logs and retain full request identifiers
- Preserve the entry request for SDK callers that omit OriginalRequest, including custom tool declarations and
  validation
- Report an empty native tool translation as failure instead of a successful empty response
- Record failed Gemini Interactions as failures across response formats and retain observed usage
- Close canceled or failed xAI WebSocket attempts and confirm downstream delivery before recording success
- Apply Meta subscription quota exhaustion to the credential while preserving its retry deadline
- Preserve Meta response failures and observed usage through translation, EOF, cancellation and completion
- Honor explicit positive retry delays for 404 responses while retaining the default for missing or invalid hints
- Keep sendable Devin text and tool results together and omit prompts emptied by unsupported media
- Respect original JSON and multipart image fields; apply automatic Codex image tools only for the final model and
  configured tool policy
- Apply configured payload rules after provider request preparation and use the same source format and request path for
  local token counts
- Return plugin response translation failures as request-scoped errors, retain observed usage and release the source
  stream when execution ends
- Preserve Home Anthropic model types, display names, token limits and RFC3339 creation timestamps
- Apply the Opus 5.5 fallback for the final Claude model while preserving explicit caller and payload-rule choices
- Reserve one positive cache-control budget slot for non-null Claude threads
- Attach cc_turn_origin=human to signed Claude main-session billing tags
- Return HTTP 413 for oversized AI Studio request bodies instead of forwarding truncated content
- Cancel AI Studio relay readers when translation fails or output ends
- Report failed AI Studio provider responses as errors while preserving observed usage
- Record failed AI Studio request preparation exactly once
- Continue safe unauthorized recovery with a healthy credential when the current credential cannot recover
- Honor downstream commitment when handling unauthorized execution results
- Enforce active quota recovery deadlines independently of availability and retry flags
- Use the first real user text block for Claude multipart request fingerprints
- Match native UTF-16 code-unit sampling for Claude fingerprints
- Assign recovery deadlines to exact-model HTTP 429 limits while keeping sibling models available
- Preserve terminal upstream WebSocket errors that arrive before request activation
- Derive Codex OAuth routing hints from the final model and service tier while preserving valid header overrides
- Normalize both max_context_length and maxContextLength in Home model metadata
- Repair Claude tool IDs before applying final payload rules
- Keep credential cooldown model projections consistent with actual scheduling decisions
- Keep credential cooldown state separate from independent model quota deadlines and backoff
- Clear active rejected-access fingerprints after a successful same-token credential renewal
- Preserve explicit Responses streaming error sequence numbers and exact integer error details
- Handle incremental WebSocket prewarm locally for SSE upstreams without discarding prior turns
- Preserve Responses stream write and short-write failure causes in usage records
- Preserve observed upstream stream failures when request cleanup cancels execution
- Preserve operator-owned Claude system content through automatic reporting and cache processing while retaining OAuth
  CCH signing
- Distinguish client tools named advisor from server-side advisor calls
- Exclude native Claude hints from unconfirmed caller passthrough while preserving ordinary transport headers
- Preserve successful Claude completion after the terminal frame is delivered, including a trailing upstream read error
- Verify stale credit rejection after Antigravity credentials are removed and recreated
- Remove internal prompt cache options before signing Claude OAuth bodies so CCH matches the body sent upstream
- Accept complete named terminal snapshots on native Gemini and Vertex Interactions streams while preserving
  translated-response validation
- Return HTTP 502 for empty Claude upstream responses instead of returning successful empty output
- Preserve explicitly configured input IDs in Codex HTTP and WebSocket requests, including streaming requests
- Evaluate Claude payload conditions after forced-tool thinking cleanup while preserving final model and tool validation
- Accept complete Gemini and Vertex Interactions requires_action snapshots as terminal responses while rejecting missing
  steps and unfinished snapshots
- Write the Devin client name to metadata field 1 and remove obsolete field 28 without changing credential and device
  metadata
- Apply xAI compact payload overrides after built-in cleanup across HTTP, streaming triggers, and WebSocket triggers
- Preserve explicit xAI thinking overrides after model-capability checks and keep existing cleanup when no override is
  configured
- Return xAI HTTP response translation failures as failed outcomes, retain observed token usage, and publish successful
  usage only after conversion and stream completion
- Propagate Kimi and Kimi.ai Chat and Responses translation failures in streaming and non-streaming requests without
  losing observed token usage
- Reject empty non-streaming translations across Codex HTTP, compact, WebSocket, OpenAI-compatible, Qwen, iFlow, Gemini
  CLI, and Devin without recording successful usage
- Reject empty xAI compact response translations with HTTP 502 and retain observed token usage as failed usage
- Honor configured generation, tool, and safety settings in Gemini token-count requests
- Record the actual response model in Codex image usage, preserving an earlier model when the terminal event omits it
- Honor configured model, service tier, and cache overrides or field removal for Codex image generation and editing in
  standard and streamed responses
- Require Go 1.27.2 and use `golang.org/x/net` v0.60.0; use Staticcheck v0.8.2 for the updated toolchain

### Compatibility

Model catalog entries describe supported identifiers and routing capabilities; access still depends on the account and
provider

The Go SDK module remains `/v6`; the binary release tag is not a compatible Go module version, so pin SDK dependencies
to the release commit

Linux and macOS core packages built with `CGO_ENABLED=0` cannot load standard dynamic-library plugins; use a compatible
native-plugin build when those plugins are required

### 中文

### 版本依据

- 上游版本：v8.0.23（`d318bcc3afb9ea8782862f5e8cdb541afdc9dfa5`）
- 分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v7.3.2-aug.1
- 配套版本：CPAM v1.26.0-aug.2

#### 更新内容

- 先收到下游取消确认时，仍按取消结束，避免误记为服务失败；上游错误和写入失败保持原结果
- 修正流式重试测试将关闭通道误判为响应数据的问题
- CI 的 race 测试使用 25 分钟包级时限，保留全部测试及 45 分钟任务上限

- 保存凭证文件和比较配额身份时保留数字精度，常规数值设置保持兼容
- 元数据归一化后仅恢复可证明对应当前材料的配额，无法验证数字精度的旧版本保持失效
- 配额身份校验失败时保留插件认证，并记录明确告警
- 凭证启停与重启恢复保留配额窗口、Credit、重置次数和观测时间，凭证材料替换继续隔离旧数据
- 文本响应中未使用的生图统计不再增加成功调用记录，保留已完成但用量为零的生图调用
- Codex 配额、重置明细与订阅查询使用同一账号范围，保留已取得的数据并标明附加查询失败

- 更新 Provider 认证、模型元数据与协议转换，保留 `/v6` SDK module、`/v0/management` API 和 flat 配置格式
- 在流式与非流式响应中保留工具身份、signature、namespace 和交付状态
- Codex `apply_patch` 能力协商默认关闭，支持的转换器处理工具声明、历史与响应，服务端不执行 patch
- 保留插件 OAuth 身份和嵌套模型回调归属，回调、上下文或插件实例结束时释放流
- 按目标 Provider 查询插件模型，不触发无关 Provider 的发现
- 保留 RPC 与原生插件的业务错误和 HTTP 状态，Windows 重入回调期间保持请求缓冲有效
- 上下文取消造成的交付错误记为 canceled，独立下游写入错误仍记为 failed
- `-t` 遇到无效配置时返回失败，不用 last-good 副本覆盖源配置
- Claude 转 Gemini 和 GeminiCLI 时跳过空消息，保留附件拒绝
- Gemini 和 GeminiCLI 保留工具调用 ID、跨 user 消息的结果顺序、结构化结果及逐消息附件错误，Schema 清理不再改写普通工具输入
  JSON
- Gemini 响应保留合法工具续段 signature，连续独立 signature 分别返回
- Gemini 未匹配工具结果转为 user 文本时保留待完成调用的配对，通用 MIME 使用媒体默认类型，拒绝 base64 source 中的非法 data
  URL
- Claude 保留中断调用、晚到结果与冲突 ID 的工具配对，以及图片结果、缓存控制和可逆工具名称
- Claude 的工具添加、删除和内联替换使用声明对应的传输名称，保留调用方 MCP 与服务端工具
- 恢复 redacted reasoning，按模型版本识别 prefill 限制，报告不支持的内容且不记录请求正文；附件转换失败时 byte 请求入口不返回正文
- Gemini 流式与非流式响应中的重复完整工具快照只交付一次，保留调用身份，快照冲突返回 SDK 502 错误
- 保留晚到和交错的 Claude 工具调用，验证分段参数与完整快照一致性，输入冲突返回 SDK 502 错误
- 支持原生 Claude Messages JSON，保留模型、内容顺序、引用、reasoning signature 和缓存用量
- Claude Responses 达到 token 上限或 Provider 暂停回合时返回 incomplete
- Responses 转换使任一 user 消息失去全部可发送内容时，返回请求错误，不调用 Provider
- Responses 与 Chat 的声明、历史、工具选择和响应保留工具 namespace 与可逆名称
- custom apply_patch 调用不一致时返回失败，不返回 completed；HTTP 错误不暴露内部冲突信息
- 保留 Codex 合法音频、文件引用、字符串化图片工具结果和可逆工具名称
- Codex 本地 token 计数应用最终 payload 规则，并根据最终 model 选择 tokenizer
- 从完整快照交付尚未发送的工具参数；冲突快照经 SDK、HTTP 和 WebSocket 返回 502 错误
- Codex 流式与非流式响应交付生成图像
- Gemini 转为 Codex 时保留内联媒体和文件引用
- 保留 Interactions URI 附件与 developer instruction，媒体无法交付且 user turn 无内容时返回请求错误
- Claude 与 Interactions 转换保留 HTTP(S) 图片和文档、工具结果顺序、结构化内容及可逆工具名称
- Claude 上游错误返回 Interactions 失败状态，失败后不再交付后续内容
- Gemini 和 Antigravity 的 Interactions 转换保留并行工具历史及 thought summary
- 保留 Interactions 晚到的工具身份和普通工具参数前缀，拒绝源身份、快照和停止边界矛盾，源流在终态前结束时返回失败
- 保留显式零缓存用量和有效续段签名
- 合法 signature 与文本、工具调用和内联媒体一同保留；附件拒绝时 byte 请求入口不返回正文
- Claude 请求转为 Codex 时保留 HTTP(S)、file ID 和内联图片
- 保留工具结果顺序、指定工具选择及内建搜索来源
- 保留兼容的 Grok reasoning 和 Schema 联合类型；完整工具参数冲突时返回失败，不发送成功终态
- Gemini Responses 收到完整且一致的用量尾帧后返回终态，保留原 finish reason，`MAX_TOKENS` 时将活动消息标为 incomplete；
  `usageMetadata` 缺失时使用 `cpaUsageMetadata`
- Home 独立刷新 Devin 元数据，`local-model` 仍禁止远端目录刷新
- GLM-5.2 1M 请求使用有效模型标识，保留目录中的 thinking 档位与输出 token 上限
- Chat、Responses、Claude Messages 和 Gemini 的首个 token 耗时按有效输出计算，忽略保活与纯元数据帧
- 受保护 TLS 请求遵循逐请求代理选择，向 Google Provider 发送 Codex Desktop 工具参数时保留整数类型
- 图像流完成后保持用量记录中的返回模型，忽略迟到模型元数据，保留原始图像流、用量和 service tier
- quota-aware 调度策略修改即时生效，支持既有别名与 session affinity，无需重启服务
- 旧 watcher 更新到达时保留较新的已保存凭证设置
- Home 模式由 Home 提供账号模型，保留插件模型发现
- 自定义 Claude 模型应用 reasoning 更新，保留 manual 或 adaptive 模式
- Claude 请求保留归一化后的思考设置，摘要显示变化不改变思考强度
- 管理路径不生成普通请求日志，请求标识继续完整保留
- SDK 调用省略 OriginalRequest 时保留入口请求，继续验证客户端工具声明与参数
- 原生工具转换未返回正文时报告失败，不记为成功响应
- Gemini Interactions 失败状态在各响应格式中保持失败，保留已观察用量
- xAI WebSocket 请求取消或交付失败时关闭连接，交付确认后才记录成功
- Meta 订阅额度耗尽按凭证限制，保留实际重试时间
- Meta 转换、EOF、取消和完成过程保留实际失败状态与已观察用量
- 404 响应采用明确有效的重试时间，缺失或无效时保留原默认值
- Devin 连续 user 消息保留可发送文本和工具结果，省略媒体丢弃后无内容的 prompt
- 图像默认值遵循原始 JSON 与 multipart 字段，Codex 自动生图工具遵循最终模型与 tools 配置
- Provider 请求准备完成后应用 payload 配置，本地 token 计数使用相同来源协议与请求路径
- 插件响应转换失败返回请求级错误，保留已观察用量，执行结束时释放源流
- Home Anthropic 模型目录保留类型、显示名、token 上限及 RFC3339 创建时间
- 按最终 Claude 型号设置 Opus 5.5 自动回退，保留调用方及 payload 规则的显式选择
- 非 null Claude thread 从正数 cache-control 预算中预留一个名额
- 为签名 Claude 主会话的 billing 标签添加 cc_turn_origin=human
- AI Studio 请求正文超限时返回 HTTP 413，保持完整正文语义
- AI Studio 翻译失败或输出结束时取消对应 relay 读取
- AI Studio 上游失败响应返回错误并保留已观察用量
- AI Studio 请求准备失败时记录一次失败用量
- 当前凭证无法恢复认证时，按安全重派规则选择健康凭证
- 已向下游交付响应时，按终态处理认证失败结果
- 按有效额度恢复期限决定可选状态，独立处理可用性与重试标志
- Claude 多段消息指纹使用首个真实用户文本块
- Claude 指纹按原生 UTF-16 代码单元取样
- 为精确模型的 HTTP 429 限流设置恢复期限，保留其他模型的可用性
- 保留请求激活前到达的 WebSocket 上游终态错误
- 依据最终模型和服务等级生成 Codex OAuth 路由提示，保留有效请求头覆盖
- Home 模型元数据同时识别 max_context_length 与 maxContextLength
- Claude 工具 ID 在最终 payload 规则应用前完成修复
- 凭证冷却的模型状态展示与实际调度判断保持一致
- 凭证冷却独立维护自身期限与退避，保留独立模型额度状态
- 同 token 凭证成功续期后清除当前拒绝访问指纹
- Responses 流式错误保留显式序号和精确整数详情
- SSE 上游的增量 WebSocket 预热在本地处理，并保留此前回合
- Responses 流式用量记录保留写入和短写失败的实际原因
- 请求清理取消执行时，保留已观察到的上游流式失败
- Claude 配置的 system 内容经自动 reporting 和缓存处理后保持原文，OAuth 仍完成 CCH 签名
- 区分名为 advisor 的客户端工具与服务端 advisor 调用
- 未确认调用方的透传请求排除 Claude 原生提示头，并保留普通传输头部
- 保留 Claude 完整终态交付后的成功结果，尾部读取错误按已完成状态处理
- 验证 Antigravity 凭证删除重建后拒绝旧额度结果
- Claude OAuth 在最终 CCH 签名前清理内部缓存选项，签名与实际发送正文一致
- Gemini 与 Vertex 原生 Interactions 流识别具名完整终态快照，转换响应保持原有完整性校验
- Claude 上游返回空正文时返回 HTTP 502，空响应按失败处理
- Codex HTTP 和 WebSocket 的普通、流式请求保留配置明确指定的 input ID
- Claude 条件规则观察强制工具处理后的 thinking 状态，保留最终模型与工具校验
- Gemini 和 Vertex Interactions 接受完整 requires_action 终态快照，继续拒绝缺失 steps 和未完成快照
- Devin 客户端名称写入 metadata field 1，移除旧 field 28，保留凭证与设备元数据
- xAI compact 在内建清理后应用配置覆盖，HTTP、流式触发与 WebSocket 触发使用同一规则
- xAI 模型能力校验后保留明确配置的 thinking 覆盖值，无配置时保持既有清理行为
- xAI HTTP 响应翻译失败按失败返回并保留已观察 token，转换及流结束成功后发布成功用量
- Kimi 和 Kimi.ai 的 Chat、Responses 普通与流式请求传递翻译失败，保留已观察 token 用量
- Codex HTTP、compact、WebSocket、OpenAI-compatible、Qwen、iFlow、Gemini CLI 和 Devin 拒绝空的非流式翻译结果，并记录失败用量
- xAI compact 响应翻译结果为空时返回 502，并按失败记录已观察 token 用量
- Gemini token 计数请求保留显式配置的生成参数、工具与安全设置
- Codex 图像用量记录实际响应模型，终态缺少模型时保留早期值
- Codex 图像生成和编辑的普通及流式请求保留模型、服务等级与缓存配置的覆盖和字段删除
- 要求 Go 1.27.2，使用 `golang.org/x/net` v0.60.0，更新后的工具链使用 Staticcheck v0.8.2

#### 兼容性

模型目录说明支持的标识与路由能力，实际访问权限仍由账号和 Provider 决定

Go SDK module 保持 `/v6`，二进制发布 tag 不满足 Go module 的版本约束，SDK 依赖应固定发行提交

Linux 和 macOS 的 `CGO_ENABLED=0` 核心包不能加载标准动态库插件，需要这些插件时使用兼容的原生插件构建

Full changelog: https://github.com/Pyrokine/CLIProxyAPI/compare/v7.3.2-aug.1...v8.0.23-aug.2

## v7.3.2-aug.1 - 2026-09-25

### Release Basis

- Upstream semantic basis: v7.3.2 (`7fa443dc8bf8ca2f1ffd81c2472deb31b097b697`)
- Fork point with upstream v7.3.2: `09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- Previous local release: v7.2.127-aug.1
- Local release: v7.3.2-aug.1
- Bundled management panel: v1.23.1-aug.1

### What's Changed

- feat (models): Update sourced model capabilities and prices for Claude, Codex, Gemini, DeepSeek, xAI and image models;
  keep unconfirmed or non-runtime models out of the default requestable inventory
- feat (credentials): Preserve credential identity and configuration across watcher updates, storage backends and
  management changes; restore durable and runtime state after partial plugin OAuth failures
- feat (routing): Carry quota freshness and cooldown identity through scheduling, refresh and retries without consuming
  active-reset credits during status checks; keep session affinity within the highest available credential priority and
  exclude prior-request diagnostics from cooldown responses
- feat (plugins): Extend ABI and RPC compatibility for auth, quota, request observers, affinity and plugin lifecycle
- feat (management): Integrate plugin OAuth, credential refresh, network-scoped proxy calls and guarded update state
  with Home runtime registration
- feat (usage): Preserve request attribution and accounting across asynchronous delivery, diagnostics and logs
- feat (protocols): Update Claude, OpenAI, Gemini, Codex, Antigravity and Interactions translation, including streaming
  tools, signatures and terminal errors
- feat (runtime): Update provider execution, reasoning replay, WebSocket transport, image handling and dynamic request
  headers
- fix (realtime): Revoke client secrets after access-provider changes without rejecting unrelated configuration reloads;
  honor ordinary keys with an `ek_` prefix, enforce API-key restrictions (including rejecting hard-limit policies that
  Realtime cannot meter), and reject malformed session requests
- feat (devin): Add OAuth, model catalog, execution, quota and session isolation support
- fix (server): Connect management and model routes to current runtime state, and retain trusted Codex client versions
  without sending a fabricated version for other clients

### Compatibility

- Docker release builds use the published CPAM v1.23.1-aug.1 `management.html`; publish that panel before the backend
  tag
- Existing credential stores remain supported through the current storage adapters
- Real paid Provider inference and active quota reset were not part of the local release checks

---

### 版本依据

- 上游语义基线：v7.3.2（`7fa443dc8bf8ca2f1ffd81c2472deb31b097b697`）
- 与上游 v7.3.2 的分叉点：`09fec34e1cdfd99ac79be458fff29f94b834dbcc`
- 上一个本地版本：v7.2.127-aug.1
- 本地发布版本：v7.3.2-aug.1
- 内置管理面板：v1.23.1-aug.1

### 更新内容

- feat (models)：更新 Claude、Codex、Gemini、DeepSeek、xAI 和图片模型的来源、能力与价格；未经确认或没有运行时凭证的模型不进入默认可请求目录
- feat (credentials)：在 watcher 更新、存储后端和管理操作之间保留凭证身份与配置；插件 OAuth 部分保存失败时恢复持久化与运行时状态
- feat (routing)：调度、刷新和重试期间传递 quota 新鲜度与 cooldown 身份，状态检查不消耗主动重置次数；会话粘性仅在当前最高可用凭证优先级内生效，冷却错误不向其他请求返回历史诊断
- feat (plugins)：扩展 auth、quota、请求观察、affinity 和生命周期相关的 ABI 与 RPC 兼容能力
- feat (management)：融合插件 OAuth、凭证刷新、限定网络范围的代理请求、更新保护状态与 Home 运行时注册
- feat (usage)：在异步交付、诊断与日志路径保留请求归属和使用统计
- feat (protocols)：更新 Claude、OpenAI、Gemini、Codex、Antigravity 与 Interactions 转译，包括流式工具调用、签名和终态错误
- feat (runtime)：更新 Provider 执行、推理重放、WebSocket 传输、图片处理和动态请求头
- fix (realtime)：认证 Provider 变更后撤销临时密钥，无关配置刷新不误撤销；支持以 `ek_` 开头的普通 API key，执行当前 API key
  限制，无法计量的 Realtime 请求不绕过硬额度策略，并拒绝无效 session JSON
- feat (devin)：增加 OAuth、模型目录、执行、quota 和 session 隔离支持
- fix (server)：管理与模型路由使用当前运行时状态；透传受信 Codex 客户端版本，不为其他客户端伪造版本号

### 兼容性

- Docker 正式构建使用已发布的 CPAM v1.23.1-aug.1 `management.html`，后端 tag 发布前须先发布前端
- 现有凭证存储继续通过当前存储适配器支持
- 本地发版检查没有发起真实付费 Provider 推理或主动重置配额

## v7.2.127-aug.1 - 2026-09-13

### Release Basis

- Upstream semantic basis: v7.2.127
- Previous local release: v7.2.67-aug.3
- Local release: v7.2.127-aug.1
- Bundled management panel: v1.22.2-aug.1

### What's Changed

- feat (providers): Add Astra Codex compatibility and current DeepSeek V4.1 catalog entries for `deepseek-flash` and
  `deepseek-v4-pro`, including retirement aliases that resolve to V4.1 Flash
- feat (images): Support the official GPT Image 2.5 Flare and Sunburst floating and 2026-09-08 snapshot model IDs across
  image generations, edits, inpainting, and Responses image tools without adding an unsupported generic alias
- feat (usage): Record immutable request-time pricing receipts, expose model-price source and refresh metadata, apply
  the
  2026-09-10 default catalog decisions, and report asynchronous historical repricing progress
- feat (policy): Reserve API-key policy capacity before provider dispatch, preserve execution identity across retries
  and
  streams, and record explicit committed, released, or uncertain outcomes
- feat (management): Add guarded update sessions with artifact verification, installation health checks, rollback,
  backup
  retention, and append-only management mutation auditing
- fix (credentials): Preserve credential identity and provider state across subscription changes, refreshes, and
  concurrent
  management requests
- fix (quota): Return provider quota freshness, active-reset availability, remaining reset credits, and expiration
  metadata
  without consuming a reset during status refresh; recover only matching, authoritative, refresh-fresh Codex
  quota-family
  cooldowns so credentials become routable again without a service restart while newer errors remain intact
- fix (streaming): Normalize acknowledged-stream errors, terminal event handling, tool-call state, cancellation, and
  empty
  bootstrap failures across OpenAI, Responses, Claude, Gemini, and compatible provider paths; send shared no-buffer SSE
  headers, flush heartbeats during setup and response gaps, and bound both protocol-to-transport and post-terminal waits
- fix (runtime): Move HTTP/2 handling to the Go standard library while retaining uTLS dialing, proxy support, fixed-IP
  routing, public-host verification, and HTTP/2-only behavior
- chore (toolchain): Target Go 1.27.0, update all root required modules with available compatible releases, and clear
  actionable Staticcheck and vulnerability findings

### Compatibility

- Docker release builds bundle the published CPAM v1.22.2-aug.1 `management.html` asset
- The default DeepSeek inventory uses `deepseek-flash` and `deepseek-v4-pro`; retired V4 Flash identifiers remain
  aliases
  rather than separate inventory entries
- Existing Management API, provider configuration, usage backup, and SQLite data paths remain supported

---

### 版本依据

- 上游语义基线：v7.2.127
- 上一个本地版本：v7.2.67-aug.3
- 本地发布版本：v7.2.127-aug.1
- 内置管理面板：v1.22.2-aug.1

### 更新内容

- feat (providers)：增加 Astra Codex 兼容支持和当前 DeepSeek V4.1 模型目录项 `deepseek-flash`、
  `deepseek-v4-pro`，退役模型标识统一转发到 V4.1 Flash
- feat (images)：支持 GPT Image 2.5 Flare 与 Sunburst 的 floating 和 2026-09-08 snapshot 官方模型 ID，覆盖图片生成、编辑、
  inpainting 和 Responses 图片工具，不增加未发布的通用 alias
- feat (usage)：记录请求时不可变价格凭据，返回模型价格来源与刷新元数据，应用 2026-09-10 默认目录决策，并报告异步历史重算进度
- feat (policy)：Provider 请求前预留 API Key 策略容量，在重试与流式请求中保留执行身份，并记录 committed、released 或
  uncertain 结果
- feat (management)：增加更新会话、发布物校验、安装后健康检查、回滚、备份保留和 append-only 管理写操作审计
- fix (credentials)：套餐变化、数据刷新和并发管理请求期间保留凭证身份与 Provider 状态
- fix (quota)：状态刷新返回 Provider 配额新鲜度、主动重置可用状态、剩余次数和过期时间，刷新状态不会消耗主动重置次数；
  只恢复 matching、authoritative 且早于本次刷新的 Codex quota-family cooldown，额度恢复后无需重启即可重新路由，同时保留较新错误
- fix (streaming)：统一 OpenAI、Responses、Claude、Gemini 和兼容 Provider 的已确认流错误、终态事件、工具调用状态、取消与空
  bootstrap 失败语义；
  共用 SSE no-buffer header，在 setup 和响应空档 flush heartbeat，并限制 protocol terminal 到 transport terminal 及
  terminal 后等待时间
- fix (runtime)：HTTP/2 迁移到 Go 标准库，同时保留 uTLS 拨号、代理、固定 IP、公开主机校验和 HTTP/2-only 行为
- chore (toolchain)：使用 Go 1.27.0，升级根 module 中全部存在兼容更新的 required module，并清除可修复的 Staticcheck 与漏洞告警

### 兼容性

- Docker 正式构建内置已发布的 CPAM v1.22.2-aug.1 `management.html`
- DeepSeek 默认目录使用 `deepseek-flash` 和 `deepseek-v4-pro`；退役 V4 Flash 标识保留为 alias，不作为独立目录项
- 现有 Management API、Provider 配置、使用统计备份和 SQLite 数据路径继续兼容

## v7.2.67-aug.3 - 2026-08-03

### Release Basis

- Upstream semantic basis: v7.2.67
- Previous local release: v7.2.67-aug.2
- Local release: v7.2.67-aug.3
- Required management panel: v1.17.14-aug.2 or newer

### What's Changed

- fix (usage): Limit legacy `/usage` details to 10,000 events and a conservative 32 MiB estimate that includes JSON
  escaping and decoded header structures, then return global and time aggregates with `apis: {}` and an explicit
  truncation warning
- fix (usage): Propagate request cancellation through SQLite and in-memory snapshots, response redaction, response
  encoding, and usage import responses; report post-import maintenance timeouts as successful imports with an explicit
  warning; query totals with a constant-memory SQL aggregate
- fix (usage): Keep degraded in-memory day and hour aggregates in UTC, matching SQLite-backed responses
- fix (tui): Keep dashboard and usage views available when legacy details are truncated, and display the server warning
  in both views
- test (usage): Cover event, structure, escaping and byte limits, high-cardinality aggregate responses, UTC parity, TUI
  warning display, cancellation, import totals, maintenance warnings, and allocations against a 20,000-event SQLite
  dataset

### Migration and Compatibility

- SQLite remains on schema v4; existing events, buckets, costs, and backups are unchanged
- Legacy `/usage` keeps request details only while the dataset is at most 10,000 events and the conservative
  decoded/encoded size estimate is at most 32 MiB; otherwise it returns global and time aggregates with `apis: {}`,
  `details_truncated: true`, and a warning that identifies `/usage/summary` and `/usage/events`
- Management panel v1.17.14-aug.2 already uses the aggregate and paginated APIs for the usage page
- Docker release builds continue to use the published CPAM v1.17.14-aug.2 `management.html` asset

---

### 版本依据

- 上游语义基线：v7.2.67
- 上一个本地版本：v7.2.67-aug.2
- 本地发布版本：v7.2.67-aug.3
- 要求的管理面板版本：v1.17.14-aug.2 或更新

### 更新内容

- fix (usage)：旧版 `/usage` 明细限制为 10,000 个事件和包含 JSON 转义、响应头解码结构的保守 32 MiB 估算，超限后返回全局与时间聚合、
  `apis: {}` 和明确的截断警告
- fix (usage)：SQLite 与内存快照、响应脱敏、响应编码和使用统计导入响应均继承请求取消信号；导入后维护超时改为返回成功并附明确警告；总数查询改用常量内存
  SQL 聚合
- fix (usage)：降级内存路径的日期和小时聚合统一使用 UTC，与 SQLite 响应一致
- fix (tui)：旧版请求明细被截断时继续显示 dashboard 和使用统计，并在两个页面展示后端警告
- test (usage)：覆盖事件、结构、转义和字节限制、高基数聚合、UTC 一致性、TUI 警告展示、请求取消、导入总数、维护警告，以及 20,000 个
  SQLite 事件下的分配量限制

### 迁移与兼容性

- SQLite schema 保持 v4，现有事件、bucket、费用和备份格式不变
- 旧版 `/usage` 仅在事件不超过 10,000 个且保守的解码/编码大小估算不超过 32 MiB 时保留请求明细；超限后返回全局与时间聚合、
  `apis: {}`、`details_truncated: true` 和指向 `/usage/summary`、`/usage/events` 的警告
- 管理面板 v1.17.14-aug.2 的使用统计页面已经使用聚合和分页接口
- Docker 发布构建继续使用已发布的 CPAM v1.17.14-aug.2 `management.html`

## v7.2.67-aug.2 - 2026-08-02

### Release Basis

- Upstream semantic basis: v7.2.67
- Previous local release: v7.2.67-aug.1
- Local release: v7.2.67-aug.2
- Required management panel: v1.17.14-aug.2 or newer

### What's Changed

- fix (usage): Preserve credential-source type information and store API-key sources only as masked values for live
  writes and non-encrypted legacy imports
- fix (management): Conservatively mask untyped historical credential sources in summary, time-series, event, and legacy
  usage responses while preserving typed identity labels and provider grouping
- fix (filters): Resolve raw and masked credential filters, merge API-key mask collisions, disambiguate identity/API-key
  display collisions, preserve provider-qualified filtering, and keep unmatched filters fail-closed
- fix (release): Pin Docker images and source-build helpers to management panel v1.17.14-aug.2

### Migration and Compatibility

- SQLite remains on schema v4; existing events and aggregates are not rewritten
- Existing untyped source values stay unchanged on disk and are conservatively masked at the authenticated management
  response boundary
- Legacy imports store untyped source values only as masked API-key credentials; encrypted backups preserve source
  values exactly for recovery
- Encrypted usage exports remain reversible and keep their existing format
- Docker release builds require the published CPAM v1.17.14-aug.2 `management.html` asset

---

### 版本依据

- 上游语义基线：v7.2.67
- 上一个本地版本：v7.2.67-aug.1
- 本地发布版本：v7.2.67-aug.2
- 要求的管理面板版本：v1.17.14-aug.2 或更新

### 更新内容

- fix (usage)：保存 credential source 类型信息，实时写入和非加密 legacy 导入中的 API-key source 仅以脱敏值保存
- fix (management)：未标记类型的历史 credential source 在 summary、时间序列、事件和旧版 usage 响应中保守脱敏，同时保留已标记的身份标签与
  provider 分组
- fix (filters)：credential filter 同时支持原值和脱敏值，合并 API-key 脱敏碰撞，区分 identity/API-key 展示碰撞，保留
  provider 限定查询，无匹配时继续返回空结果
- fix (release)：Docker 镜像和源码构建脚本固定使用管理面板 v1.17.14-aug.2

### 迁移与兼容性

- SQLite schema 保持 v4，不改写现有事件和聚合数据
- 现有未标记类型的 source 在磁盘中保持不变，在已认证的管理响应边界进行保守脱敏
- legacy 导入仅以脱敏 API-key credential 保存未标记类型的 source；加密备份为恢复用途精确保留 source
- 加密 usage export 保持可恢复能力与现有格式
- Docker 发布构建要求 CPAM v1.17.14-aug.2 已发布 `management.html`

## v7.2.67-aug.1 - 2026-07-31

### Release Basis

- Upstream semantic basis: v7.2.67
- Previous local release: v7.2.50-aug.1
- Local release: v7.2.67-aug.1
- Required management panel: v1.17.14-aug.1 or newer

### What's Changed

- feat (config): Make configuration and auth-file updates transactional, keep last-good recovery data, and update
  dependent runtime state only after persistence succeeds
- feat (plugin): Harden plugin host startup, authenticated private-repository release selection, artifact storage,
  resource cleanup, and scheduler lifecycle handling
- feat (auth): Update provider credentials, quota refresh, exhausted-account routing, model aliases, authentication
  metadata, and concurrency-safe quota status snapshots
- feat (runtime): Refresh provider executors, management handlers, interactions APIs, and protocol translators for the
  v7.2.67 semantic base
- feat (usage): Migrate SQLite usage storage to schema v4, preserve latency and cost aggregates, add encrypted portable
  backups, and enforce database capacity limits
- feat (model-catalog): Refresh catalog metadata and default prices, centralize server-side pricing, and apply catalog
  mutations transactionally
- fix (usage): Run historical cost recalculation in the background, expose task status, and merge concurrent price
  updates into one follow-up pass using the latest prices
- fix (release): Pin Docker images to management panel v1.17.14-aug.1 and reject missing, empty, mismatched, or fallback
  panel assets

### Migration and Compatibility

- The first startup after upgrading an older usage database runs the schema v4 migration before the usage store becomes
  ready; large databases can take several minutes
- Model-price saves and model-catalog price updates return without waiting for historical repricing; use the
  recalculation status endpoint to observe completion
- Version 3 usage backups preserve canonical SQLite event fields and costs; cross-server restores require the same
  management credential or `X-Usage-Backup-Key`
- Docker release builds require the published CPAM v1.17.14-aug.1 `management.html` asset and do not fall back to
  another panel version

---

### 版本依据

- 上游语义基线：v7.2.67
- 上一个本地版本：v7.2.50-aug.1
- 本地发布版本：v7.2.67-aug.1
- 要求的管理面板版本：v1.17.14-aug.1 或更新

### 更新内容

- feat (config)：配置和 Auth file 更新改为事务处理，保留 last-good 恢复数据，只在持久化成功后更新依赖的运行时状态
- feat (plugin)：加强 plugin host 启动、私有仓库 release 认证查询与选择、artifact 存储、资源清理和 scheduler 生命周期处理
- feat (auth)：更新 provider 凭证、quota 刷新、额度耗尽账号路由、模型别名、认证元数据和并发安全的 quota 状态快照
- feat (runtime)：按 v7.2.67 语义基线更新 provider executor、管理 handler、interactions API 和协议 translator
- feat (usage)：SQLite 使用量存储迁移到 schema v4，保留 latency 和成本聚合，新增加密便携备份，并限制数据库容量
- feat (model-catalog)：刷新模型目录元数据和默认价格，统一使用后端价格源，并以事务方式应用目录修改
- fix (usage)：历史费用重算改为后台任务，提供任务状态，并把并发价格更新合并为一次使用最新价格的后续重算
- fix (release)：Docker 镜像固定使用管理面板 v1.17.14-aug.1，拒绝缺失、空白、标签不匹配或 fallback 面板资产

### 迁移与兼容性

- 从旧版使用量数据库升级后的首次启动会在 usage store 就绪前执行 schema v4 迁移，大型数据库可能需要数分钟
- 模型价格保存和模型目录价格修改不再等待历史费用重算，可通过重算状态接口查看完成结果
- 版本 3 使用量备份保留 SQLite 标准事件字段和成本，跨服务器恢复需要相同管理凭证或 `X-Usage-Backup-Key`
- Docker 发布构建要求 CPAM v1.17.14-aug.1 已发布 `management.html`，不会改用其他面板版本

## v7.2.50-aug.1 - 2026-07-07

### Release Basis

- Upstream: v7.2.50
- Previous local release: v7.1.68-aug.1
- Local release: v7.2.50-aug.1
- Required management panel: v1.17.10-aug.1 or newer

### What's Changed

- chore (deps): Upgrade Go dependencies for the v7.2.x release base
- feat (plugin): Add plugin store registry, Home plugin sync/status APIs, plugin resources, and hardened plugin host
  platform handling
- feat (management): Expand config, logs, account inspection, auth-file, quota, version, and plugin management APIs
- feat (runtime): Update Codex/OpenAI image and video paths, xAI/Grok execution, Antigravity grounding, Claude
  signing/uTLS, and provider translators
- feat (auth): Improve quota scheduling, OAuth model alias mapping, auth session affinity, and Codex prompt cache reuse
- feat (models): Refresh model catalog metadata, disable-image-generation mode, and config watcher/synthesizer behavior
- fix (security): Redact sensitive log/download/request outputs and harden plugin download, proxy, and Grok validation
  paths
- refactor (amp): Remove Amp backend module and management routes

### Breaking Changes

- Amp backend management/module support is removed in this release
- Management compatibility is raised to CPAM v1.17.10-aug.1 because the new panel depends on the expanded management API
  surface
- No other public proxy route break is intended by this release

---

### 版本依据

- 上游版本：v7.2.50
- 上一个本地版本：v7.1.68-aug.1
- 本地发布版本：v7.2.50-aug.1
- 要求的管理面板版本：v1.17.10-aug.1 或更新

### 更新内容

- chore (deps)：升级 Go 依赖，匹配 v7.2.x 发版基线
- feat (plugin)：新增 plugin store registry、Home plugin 同步和状态 API、插件资源能力，并加固 plugin host 平台处理
- feat (management)：扩展配置、日志、账号巡检、Auth file、quota、版本和插件管理 API
- feat (runtime)：更新 Codex/OpenAI 图片和视频链路、xAI/Grok 执行、Antigravity grounding、Claude signing/uTLS 和 provider
  translator
- feat (auth)：改进 quota 调度、OAuth model alias 映射、认证会话亲和和 Codex prompt cache 复用
- feat (models)：刷新模型 catalog 元数据、disable-image-generation 模式和配置 watcher/synthesizer 行为
- fix (security)：日志、下载和请求输出脱敏，并加固插件下载、proxy 和 Grok 校验链路
- refactor (amp)：移除 Amp 后端模块和管理路由

### 不兼容变更

- 本版本移除 Amp 后端管理和模块支持
- 管理面板兼容要求提升到 CPAM v1.17.10-aug.1，因为新版面板依赖扩展后的管理 API
- 除已移除的 Amp 集成外，本版本不声明其他公开代理路由契约破坏

## v7.1.68-aug.1 - 2026-06-24

### Release Basis

- Upstream: v7.1.68 / ed52c614
- Previous local release: v7.1.19-aug.2
- Local release: v7.1.68-aug.1
- Required management panel: v1.15.3-aug.1 or newer

### What's Changed

- feat (plugin): Add the plugin host runtime, callback bridge, scheduler hooks, ABI types, and runnable plugin examples
- feat (models): Add model catalog storage, default pricing data, model metadata APIs, and management endpoints
- feat (management): Expand configuration, auth-file, account-inspection, model-price, and plugin management APIs
- feat (runtime): Extend provider execution paths for Codex, Gemini, Claude, Antigravity, OpenAI-compatible, xAI, Kimi,
  Qwen, and Amp flows
- feat (observability): Enrich request logging, request timelines, usage events, source/provider metadata, and usage
  persistence
- fix (release): Keep Docker image builds working when the management panel asset is absent from a clean backend
  checkout
- chore (release): Add a repository changelog and make tag releases consume the matching changelog entry as release
  notes

### Breaking Changes

- Public proxy API routes are not intentionally broken by this release
- Management compatibility is raised to CPAM v1.15.3-aug.1 because the new panel depends on the expanded management API
  surface

---

### 版本依据

- 上游版本：v7.1.68 / ed52c614
- 上一个本地版本：v7.1.19-aug.2
- 本地发布版本：v7.1.68-aug.1
- 要求的管理面板版本：v1.15.3-aug.1 或更新

### 更新内容

- feat (plugin)：新增 plugin host 运行时、callback bridge、scheduler hooks、ABI 类型和可运行插件示例
- feat (models)：新增模型 catalog 存储、默认价格数据、模型元数据 API 和管理端点
- feat (management)：扩展配置、Auth file、账号巡检、模型价格和插件管理 API
- feat (runtime)：扩展 Codex、Gemini、Claude、Antigravity、OpenAI-compatible、xAI、Kimi、Qwen 和 Amp 执行链路
- feat (observability)：增强请求日志、请求时间线、使用事件、source/provider 元数据和使用统计持久化
- fix (release)：后端干净 checkout 缺少管理面板资产时，Docker 镜像构建仍可完成
- chore (release)：新增仓库 changelog，tag release 使用对应 tag 段落作为 release notes

### 不兼容变更

- 本版本不声明破坏公开代理 API 路由契约
- 管理面板兼容要求提升到 CPAM v1.15.3-aug.1，因为新版面板依赖扩展后的管理 API

## v7.1.19-aug.2 - 2026-05-27

### What's Changed

- fix (ci): Publish Docker images to `pyrokine/cli-proxy-api`

---

### 更新内容

- fix (ci)：Docker 镜像发布到 `pyrokine/cli-proxy-api`

## v7.1.19-aug.1 - 2026-05-27

### Release Basis

- Upstream: v7.1.19
- Local release: v7.1.19-aug.1

### What's Changed

- feat (home): Add certificate provisioning and auto-refresh for self-hosted setups
- feat (`openai`): Add image and video endpoint handlers, plus Codex client model listing
- feat (claude): Add request signing and uTLS transport support
- feat (usage): Add SQLite `provider_id` dimension for per-provider usage breakdowns
- feat (cluster): Add Docker Compose template and environment configuration for multi-node deployments
- feat (auth): Update quota handlers, auth-file endpoints, and credit tracking
- refactor (runtime): Update multi-provider executors, translators, thinking logic, registry, config, middleware, and
  logging layers
- test: Expand coverage for credits, quota, headers, auth flows, and flaky Amp cache behavior
- docs: Update README, config example, and ignore rules

---

### 版本依据

- 上游版本：v7.1.19
- 本地发布版本：v7.1.19-aug.1

### 更新内容

- feat (home)：新增自托管场景的证书申请和自动续期
- feat (openai)：新增图片和视频端点处理，以及 Codex 客户端模型列表
- feat (claude)：新增请求签名和 uTLS 传输支持
- feat (usage)：SQLite 使用统计新增 `provider_id` 维度，支持按 provider 分类
- feat (cluster)：新增多节点 Docker Compose 模板和环境配置
- feat (auth)：更新配额处理器、Auth file 端点和 credits 追踪
- refactor (runtime)：更新多 provider executor、translator、thinking、registry、config、middleware 和日志层
- test：扩展 credits、配额、请求头、认证流程和 Amp cache 覆盖
- docs：更新 README、config 示例和 ignore 规则

## v6.10.9-aug.4 - 2026-05-27

### What's Changed

- fix (update): Restart the service after auto-update and refresh release metadata after a successful download

---

### 更新内容

- fix (update)：自动更新完成后重启服务，并刷新 release 元数据

## v6.10.9-aug.3 - 2026-05-27

### What's Changed

- fix (update): Remove the download size cap that blocked large release archives during auto-update

---

### 更新内容

- fix (update)：移除自动更新下载大 release 归档时的大小限制

## v6.10.9-aug.2 - 2026-05-27

### What's Changed

- fix (update): Match versioned release archive filenames during auto-update

---

### 更新内容

- fix (update)：自动更新下载时正确匹配带版本号的 release 归档文件名

## v6.10.9-aug.1 - 2026-05-27

### Release Basis

- Upstream: v6.10.9
- Local release: v6.10.9-aug.1

### What's Changed

- feat (usage): Migrate usage statistics to SQLite for persistence and query efficiency
- feat (management): Add quota status and auth-file operation endpoints
- feat (models): Expose model context length and compatibility metadata through APIs
- refactor (translator): Normalize provider registration and adapter layering
- chore (build): Align repo tooling, CI config, and documentation

---

### 版本依据

- 上游版本：v6.10.9
- 本地发布版本：v6.10.9-aug.1

### 更新内容

- feat (usage)：将使用统计迁移到 SQLite，提升持久化能力和查询效率
- feat (management)：新增配额状态和 Auth file 操作端点
- feat (models)：通过 API 暴露模型上下文长度和兼容性元数据
- refactor (translator)：规范化 provider 注册和 adapter 分层
- chore (build)：对齐仓库工具链、CI 配置和文档

## v6.9.0-aug.1 - 2026-05-27

### Release Basis

- Upstream: v6.9.0
- Local release: v6.9.0-aug.1

### What's Changed

- feat (usage): Add persistent SQLite-backed usage tracking with management API queries by model, credential, and time
  range
- feat (security): Harden auth endpoints with TLS enforcement, constant-time key comparison, rate limiting, SSRF
  protection, DNS pinning, OAuth CSRF/nonce validation, and CSP headers
- feat (oauth): Consolidate OAuth constants and provider implementations across Anthropic, Gemini, Codex, and
  Antigravity
- refactor (translator): Extract shared translator layers, byte pipelines, and tool-call continuation helpers
- refactor (config): Split config loading and logging modules
- chore (build): Migrate Go module path and upgrade dependencies

---

### 版本依据

- 上游版本：v6.9.0
- 本地发布版本：v6.9.0-aug.1

### 更新内容

- feat (usage)：新增 SQLite 持久化使用统计，管理 API 支持按模型、凭证和时间范围查询
- feat (security)：加固认证端点，覆盖 TLS 强制、常量时间 key 比较、限流、SSRF 防护、DNS pinning、OAuth CSRF/nonce 校验和 CSP
  响应头
- feat (oauth)：统一 Anthropic、Gemini、Codex 和 Antigravity 的 OAuth 常量及 provider 实现
- refactor (translator)：抽取共享 translator 层、字节管线和 tool-call continuation helper
- refactor (config)：拆分配置加载和日志模块
- chore (build)：迁移 Go module 路径并升级依赖
