# fetch_copilot_models

导出一个已启用的 Copilot OAuth 账号的 `/models` 目录，供离线查看，保留上游返回的隐藏模型、策略、未知字段和数值精度

## 使用方法

在仓库根目录运行，使用已授权的 Copilot 凭证文件

```bash
go run ./cmd/fetch_copilot_models --config config.yaml --auth-id copilot-gh42.json --output ./out/copilot_models.json
```

| 参数          | 默认值                        | 行为                                                  |
| ------------- | ----------------------------- | ----------------------------------------------------- |
| `--config`    | `config.yaml`                 | 读取凭证目录和代理配置                                |
| `--auths-dir` | 配置中的 `auth-dir`           | 指定本地凭证目录                                      |
| `--auth-id`   | 首个启用的 Copilot OAuth 凭证 | 按相对于凭证目录的文件 ID 选择账号，支持子目录        |
| `--output`    | `copilot_models.json`         | 指定凭证目录之外的 JSON 文件                          |
| `--pretty`    | `true`                        | 缩进 JSON；使用 `--pretty=false` 保留响应的 JSON 格式 |

短期凭证过期或首次抓取返回 `401` 时，命令按选定账号申请短期凭证。命令保持凭证文件原样；抓取或校验失败时保留已有输出

合成测试使用临时文件和模拟 HTTP 传输

```bash
go test ./cmd/fetch_copilot_models
```

[设计文档](DESIGN.md)
