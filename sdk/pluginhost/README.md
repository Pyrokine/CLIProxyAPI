# 嵌入式插件宿主

`github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginhost` 供管理自身进程和用量事件的 Go
应用使用，应用可以加载受信来源的原生插件，并将应用已有的用量事件交给对应的消费插件

## 使用方式

1. 调用 `pluginhost.New()` 创建宿主，使用 `ApplyConfig(ctx, cfg)` 加载应用选定的插件配置，检查返回错误
2. 发送新事件前用 `HasUsagePlugins()` 检查是否有消费插件，使用 `UsageRecord.RequestID` 放入稳定的执行 ID，再调用
   `HandleUsage(ctx, record)`
3. 有消费插件时，`HandleUsage` 返回 `nil` 表示本次事件的所有已选插件已确认，返回错误时保留同一执行 ID
   和事件内容；同进程重投会跳过已经确认的插件
4. 退出时使用带期限的 `ShutdownAllContext(ctx)` 停止插件，调用方负责保留未确认的记录

`ErrUsageDeliveryPending` 表示本次调用未取得最终回执，已开始的原生回调仍可完成；`ErrUsageDeliveryUnavailable`
表示已选插件暂时不可用。应用重投已保留的事件时沿用原执行 ID，即使 `HasUsagePlugins()` 暂时返回 `false`

用量事件由调用方提供，宿主不会替应用写入账本。每次重投使用相同执行 ID
和内容，跨进程重启和回执窗口以外的去重由调用方与插件负责，详见[设计说明](DESIGN.md)

## 凭证调度

自行构建 `cliproxy/auth.Manager` 的应用可以调用 `manager.SetPluginScheduler(host)`，在已通过 Manager
筛选的凭证中使用插件调度。未启用调度插件时，Manager 继续使用自身的选择策略

## 调用范围

仓内 CLIProxyAPI 服务通过内部宿主和自身的用量调度器投递原生插件用量。当前仓内没有通过这个公开包投递外部事件的生产入口，Home
对端消费未验证
