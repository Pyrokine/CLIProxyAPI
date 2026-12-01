# Copilot 模型读取 SDK

维护工具已有 Copilot 短期推理凭证时，可调用 `FetchModels(ctx, client, base, accessToken)` 读取该账号的模型
JSON。应用通过自己的授权流程获取短期凭证，不把长期 GitHub 令牌传给模型目录端点

`TrustedAPI(base)` 检查目标是否是受支持的 Copilot API 地址。`HTTPError` 可用于识别上游 HTTP 状态

设备登录使用 `sdk/auth.CopilotAuthenticator`，服务和 CLI 对应入口分别为管理页和 `--copilot-login`

[SDK 设计](DESIGN.md)
