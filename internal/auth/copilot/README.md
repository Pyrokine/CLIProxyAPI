# Copilot 授权和账号目录

设备登录、模型发现和额度查询共用这里的 GitHub 客户端。登录时，管理端调用 `StartDeviceFlow` 取设备码，再用 `PollDeviceFlow`
等待用户同意。成功后用 `GetAccount` 读取稳定的 GitHub 账号 ID，再交凭证存储处理

`Exchange` 换取短期推理凭证，`FetchCatalog` 用该凭证读取当前账号目录。`FetchAccountQuota` 读取 GitHub 账号额度，管理端只返回脱敏后的额度字段

部署时为获得授权的设备应用设置 `CPA_COPILOT_OAUTH_CLIENT_ID`，再使用管理页或 `--copilot-login`。本包不含预设应用 ID

[凭证和目录的边界](DESIGN.md)
