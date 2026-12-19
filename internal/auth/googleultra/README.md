# Google AI Ultra 授权

使用有权申请 `generative-language.peruserquota` 的 Google OAuth 应用，
在本地配置 `google-ultra.client-id`、`google-ultra.client-secret` 和 `google-ultra.client-version`，
版本字段填写当前应用的客户端标识，缺少任一项时本地登录关闭

运行 `--google-ultra-login` 或在管理端选择 Google AI Ultra，默认回调地址为 `http://127.0.0.1:8787/oauth2callback`，
命令行可以用 `--oauth-callback-port` 指定其他本地端口

用户同意后，服务校验 Google 签发的 ID token，再由凭证存储保存绑定设备密钥的授权，推理使用 Interactions 的个人额度，管理端显示每月剩余百分比和 Google 提供的重置时间

[授权与刷新流程](DESIGN.md)
