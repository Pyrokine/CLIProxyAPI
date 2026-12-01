# Copilot 响应转换

## 使用方式

Copilot 执行器按当前账号允许的接口选用 OpenAI Chat、Responses 或 Claude Messages。调用 `RegistryFor`
时传入客户端格式及实际出站格式，沿现有转换器交付工具、正文、用量和终态

[转换边界](DESIGN.md)

[执行器测试](../../runtime/executor/copilot_executor_test.go)使用合成响应覆盖协议选择、工具和终态
