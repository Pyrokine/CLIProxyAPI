# 插件示例

- [主机模型回调](host-model-callback/README.md)：从插件资源调用主机模型执行器
- [调度器](scheduler/README.md)：选择凭证或委托内置调度器
- [Codex 服务等级](codex-service-tier/README.md)：规范化发往 Codex 的请求
- [JS 处理器](jshandler/README.md)：通过脚本拦截请求和响应

宿主通过统一的请求生命周期管理请求完成、取消和资源释放，插件开发使用上方列出的受支持示例，原 `request-lifecycle`
独立示例已退出当前支持范围

通过 `request.complete` 发送完成通知时，保留可序列化为 JSON 的 metadata 和回调身份，channel、func 等仅供本地使用的值保留在调用方的
metadata 中，发送给插件的内容省略这些值

## 构建供其他机器使用的动态库

构建 JS 处理器时，运行 `make -C examples/plugin/jshandler build`，并设置宿主的 `GOOS` 和 `GOARCH`；准备分发制品时，可将
`BUILD_DIR` 指向已存在的输出目录，构建同时设置 Go 和 C 的指令集基线

| 目标架构 | Go 参数        | C 编译参数       |
| -------- | -------------- | ---------------- |
| `amd64`  | `GOAMD64=v1`   | `-march=x86-64`  |
| `arm64`  | `GOARM64=v8.0` | `-march=armv8-a` |

其他示例执行 `go build -buildmode=c-shared` 时使用相同参数；Makefile 保留显式 Go 架构等级、`PLUGIN_ARCH_CFLAGS` 和
`CGO_CFLAGS` 设置，只有目标机器都支持时才提高基线，动态库的操作系统、架构和 C 库仍须与宿主一致，例如 GNU libc 制品对应 GNU
libc 环境；CPA 服务端流水线构建服务端压缩包，分发插件动态库需要单独制作并验证制品

## 主机 HTTP 回调取消

需要在 `host.http.do` 或 `host.http.do_stream` 返回响应或 `stream_id` 之前取消请求时：

1. 调用 `host.http.operation_open`，若 HTTP 请求携带 `host_callback_id`，此处使用同一个仍有效且属于调用插件实例的 ID
2. 调用 `host.http.do` 或 `host.http.do_stream`，传入返回的 `operation_id` 和相同的 `host_callback_id`
3. 从同一插件实例调用 `host.http.cancel` 并传入该 `operation_id`，已打开的主机 HTTP 数据流也会被移除

每项 operation 只能被使用一次，HTTP 数据流属于创建它的插件实例，未使用的 operation 需要取消，使用完的数据流通过
`host.http.stream_close` 关闭，打开 operation 不会设置新的单次调用期限，插件自行指定期限时需要安排取消调用，主机现有的 HTTP
超时及父 context 期限继续生效

## 执行器错误状态

动态库插件的 `executor.execute` 和 `executor.execute_stream` 发生上游调用失败时，需要在 RPC 错误信封中序列化错误，如果上游返回了
HTTP 状态码，将其写入 `error.http_status`，Go 插件可使用 `pluginabi.NewErrorEnvelope`：

```go
raw, err := pluginabi.NewErrorEnvelope("rate_limit", "upstream rate limit", http.StatusTooManyRequests)
```

主机将该字段解码为带 `StatusCode()` 的错误，缺少状态码时，错误到达 HTTP 处理器后默认使用
500，路由层也可能先尝试其他凭证，流式请求在打开数据流之前返回的错误可以设置 HTTP 状态码；响应一旦提交，后续流错误无法修改该状态，单独返回
Go `error` 不会把状态码传过动态库 ABI，必须写入 JSON 错误信封
