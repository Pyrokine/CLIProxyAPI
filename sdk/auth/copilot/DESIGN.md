# Copilot SDK 设计

## 设计决策

SDK 复用 CPA 内部的目录读取和目标地址校验；调用方传入已有的短期凭证和 `context.Context`，响应大小、目标地址和重定向沿用同一套限制

`FetchModels` 返回该次成功读取的 JSON。账号归属、令牌持久化、模型可见性和推理调度由调用方所在的服务处理。调用方应按上游返回的字段消费目录，并单独处理空目录和读取错误

[目录测试](../../../internal/auth/copilot/catalog_test.go)检查 SDK 复用的端点校验、空目录和传输错误
