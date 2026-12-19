# CLI 代理 API

[English](README.md) | 中文

CLIProxyAPI 为 CLI 工具和 SDK 提供 OpenAI、Gemini、Claude 与 Codex 兼容 API

支持 OAuth 与 API Key 提供商、多账户路由、流式响应、工具调用、多模态输入、可配置的上游转发，以及包含当前 DeepSeek V4.1
模型标识的内置模型目录

## 赞助商

[![bigmodel.cn](https://assets.router-for.me/chinese-5.png)](https://www.bigmodel.cn/claude-code?ic=RRVJPB5SII)

本项目由 Z智谱 提供赞助, 他们通过 GLM CODING PLAN 对本项目提供技术支持。

GLM CODING PLAN 是专为AI编码打造的订阅套餐，每月最低仅需20元，即可在十余款主流AI编码工具如 Claude Code、Cline、Roo Code
中畅享智谱旗舰模型GLM-4.7（受限于算力，目前仅限Pro用户开放），为开发者提供顶尖的编码体验。

智谱AI为本产品提供了特别优惠，使用以下链接购买可以享受九折优惠：https://www.bigmodel.cn/claude-code?ic=RRVJPB5SII

---

<table>
<tbody>
<tr>
<td style="width:180px;"><a href="https://www.packyapi.com/register?aff=cliproxyapi">
<img src="./assets/packycode.png" alt="PackyCode" style="width:150px;"></a></td>
<td>感谢 PackyCode 对本项目的赞助！PackyCode 是一家可靠高效的 API 中转服务商，提供 Claude Code、Codex、Gemini 等多种服务的中转；PackyCode
为本软件用户提供了特别优惠：使用
<a href="https://www.packyapi.com/register?aff=cliproxyapi">此链接</a>注册，并在充值时输入 "cliproxyapi" 优惠码即可享受九折优惠</td>
</tr>
<tr>
<td style="width:180px;"><a href="https://www.aicodemirror.com/register?invitecode=TJNAIF">
<img src="./assets/aicodemirror.png" alt="AICodeMirror" style="width:150px;"></a></td>
<td>感谢 AICodeMirror 赞助了本项目！AICodeMirror 提供 Claude Code / Codex / Gemini CLI 官方高稳定中转服务，支持企业级高并发、极速开票、7×24 专属技术支持；
Claude Code / Codex / Gemini 官方渠道低至 3.8 / 0.2 / 0.9 折，充值更有折上折！AICodeMirror 为 CLIProxyAPI 的用户提供了特别福利，通过
<a href="https://www.aicodemirror.com/register?invitecode=TJNAIF">此链接</a>注册的用户，可享受首充 8 折，企业客户最高可享 7.5 折！</td>
</tr>
</tbody>
</table>

## 核心能力

- 提供 OpenAI、Gemini、Claude 与 Codex 兼容 API
- 支持已接入提供商的 OAuth 与 API Key 认证，包括 Meta Muse 账户和 Meta Model API Key
- 支持 Kimi.com、Kimi.ai 设备授权，以及通过 `--devin-login` 登录 Devin 账户
- 配置已获准的 OAuth 客户端后，可通过 `--copilot-login` 登录 GitHub Copilot，模型取自登录账号的目录
- 支持多账户路由、轮询选择和提供商前缀
- 支持流式与非流式响应、函数调用、工具和多模态输入
- 返回动态 OpenAI 模型元数据，并提供兼容的 Responses 端点
- 内置当前 DeepSeek V4.1 模型目录项：`deepseek-flash` 与 `deepseek-v4-pro`
- 模型目录包含 [Kimi K3](https://platform.kimi.com/docs/guide/kimi-k3-quickstart) 和 Kimi K3 256K，支持 OAuth 或兼容 API
  接入
- 通过配置接入 OpenAI 兼容上游
- 提供管理 API 和内置控制面板
- 提供可嵌入代理的 Go SDK

## 快速开始

完整用户手册位于 [help.router-for.me](https://help.router-for.me/cn/)

### Docker Compose

首次启动前创建专用配置目录：

```bash
mkdir -p config
cp config.example.yaml config/config.yaml
```

将 `config/config.yaml` 中的 `host` 设为 `""`，让服务监听容器网卡，再启动容器：

```bash
docker compose up -d
```

Compose 默认把端口发布到宿主机的 `127.0.0.1`，访问范围保持在宿主机本地

Compose 会把 `./config` 挂载到 `/CLIProxyAPI/config`，管理接口可以原子替换 `config.yaml`，并保留 `config.yaml.last-good`

已有根目录 `config.yaml` 的部署可以把文件迁移到 `config/config.yaml`，也可以暂时设置 `CLI_PROXY_CONFIG_DIR=.`；Compose
文件定义默认镜像，使用其他兼容镜像时设置 `CLI_PROXY_IMAGE`

将服务开放到本机之外前，先阅读[生产部署指南](docs/production-deployment_CN.md)

### 安全自更新

systemd 自更新在替换程序前暂停新推理，HTTP 上传和 SSE 响应完成后才计为结束，Responses WebSocket
按每次推理计数，空闲连接不阻止更新；已有实时媒体会话保留到会话结束
等待最长两分钟，超时后恢复接收并报告更新失败，现有流继续执行；暂停期间管理与健康查询保持可用，新推理收到 503 和
`Retry-After`

更新固定目标版本、完整 commit SHA、程序 SHA-256、OS/architecture 与更新协议标识，候选程序必须支持当前暂停恢复协议，旧协议发布物在安装前拒绝，上一个版本仍可作为受控回滚备份
安装前再次确认当前进程已完成等待，确认后持续暂停接收直到安装、验活或恢复结束，新进程在开始监听前恢复安装阶段的暂停
Guard 最长运行五分钟，服务核实 guard 已退出且重启任务已结束后恢复接收，查询 systemd 状态失败时保留暂停；状态数据库不可用时同样暂停接收，修复持久化后重启服务

自动更新在安装前核对目标程序与回滚程序支持的数据库格式，现有数据库保持相同写入格式；缺少格式声明或需要变更格式时，先完成显式迁移评估
重启后的验活会读取管理配额和用量事件，并核对当前 PostgreSQL 存储的表结构，通过后才接受更新

验活和回滚继续核对同一身份，程序备份按更新 attempt 隔离，只清理已成功更新的备份，恢复失败时保留备份与恢复信息，并要求核实后再开始下一次更新
旧版 session 可按原路径恢复备份，身份信息不足时明确要求人工核实

更新兼容性查询会声明当前后端是否支持客户端提供的 attempt ID。从尚不支持 `/v0/management/session`
的后端升级时，用旧版面板或现有维护方式先升级后端，再安装新版面板。首次升级使用旧后端已有的守护程序，新版更新保护从后端升级后的下一次升级开始生效

### 上游地址重定向

OpenAI 兼容、Claude 和 Codex 的 HTTP 请求跟随协议、主机与端口均相同的重定向。上游迁移到另一地址时，将 Base URL
更新为最终地址。显式配置的私有上游和代理仍可使用

### Codex 重置次数核查（v8.0.23-aug.6）

`POST /v0/management/quota/fetch` 接受
`{"auth_index":"<credential-index>","provider":"codex","purpose":"codex_reset_credit"}`
，实时只读核查指定凭证的原生重置次数，返回凭证标识、目标代次、检查时间、资格和计数数据；该用途不经过插件，不查询订阅，不发布配额缓存，也不清理冷却，原有配额查询行为保持

重置要求当前至少持有一次有效可用的机会，适用次数不代替持有次数，昨天查询成功也不作为今天消费的许可；每次重新核查期限和明确的已消费状态，缺少可选明细不表示永久有效

`POST /v0/management/reset-quota` 在消费前再次核查资格，凭证或代理变化、并发重置、查询失败、非法或冲突数据均阻止消费；只有上游明确确认后才清理同一凭证的本地冷却，结果不明确时保留状态并提示，不自动重发消费

## 视频任务与插件资源会话

视频任务由创建任务的 CPA API key 独立持有，同一 key 可查询状态和下载结果，其他 key 或未知任务统一返回 404，`/openai/v1`
别名与原生 xAI 查询遵守相同规则，编辑和扩展引用任务 ID 时也会检查归属

归属和上游路由保存在 `management-state.db`，独立于使用量记录与路由缓存；保留该数据库，缓存过期、容量淘汰或服务重启后仍按创建者授权，更换
API key 不继承原任务，升级前缺少归属记录的任务返回 404；归属存储不可用时返回 503，创建成功前保存失败也返回错误，通过 SDK
直接构造视频 handler 时需用 `SetVideoTaskStore` 注入持久存储

面板退出通过 `DELETE /v0/resource/plugins/session` 撤销当前浏览器的插件资源会话，该接口接受管理 key 或有效资源
cookie，并清除对应 cookie，其他会话保持有效；管理 key、本机管理密码或远程管理许可变化会使旧资源 cookie 失效，无关配置变更保持现有会话，静态管理
key 通过配置轮换撤销

## 相关项目

- [CPA-Manager-Plus](https://github.com/seakee/CPA-Manager-Plus)：请求监控、用量与费用估算、账号池管理
- [Panopticon](https://github.com/eltmon/panopticon-cli)：使用 CLIProxyAPI 本地代理的编程代理编排工具
- [AIUsage](https://github.com/sylearn/AIUsage)：原生 macOS SwiftUI AI 订阅看板，可管理官方 CLIProxyAPI 发布版

## 文档

- [用户手册](https://help.router-for.me/cn/)
- [生产部署：Nginx、Cloudflare、超时与排查](docs/production-deployment_CN.md)
- [管理 API](https://help.router-for.me/cn/management/api)
- [使用量 SQLite 容量、保留、备份与迁移](docs/usage-sqlite-capacity_CN.md)
- [模型目录、媒体调用与 Fast／Ultrafast 设置](internal/modelcatalog/MODEL_SOURCES.md)
- [模型价格来源与请求时价格记录](internal/modelcatalog/PRICE_SOURCES.md)
- [Go SDK 使用](docs/sdk-usage_CN.md)
- [Go SDK 高级执行器与翻译器](docs/sdk-advanced_CN.md)
- [Go SDK 认证](docs/sdk-access_CN.md)
- [Go SDK 凭据加载与更新](docs/sdk-watcher_CN.md)
- 自定义 Provider 示例：[`examples/custom-provider`](examples/custom-provider)

## 开发检查

根 module 要求 Go 1.27.5，包含 GO-2026-6809 的标准库证书校验修正；按 `go.mod` 安装依赖，并在提交 Pull Request 前执行基础检查：

```bash
go mod verify
go mod tidy -diff
go test -count=1 ./...
go vet ./...
go build ./cmd/server
```

发布候选验证还会执行 race detector、Staticcheck v0.8.2、govulncheck v1.9.0，以及 Linux AMD64 和 ARM64 的 `CGO_ENABLED=0` 构建

### 格式化改动文件

Go 文件使用 SDK 自带的 `gofmt`。JSON、YAML、Markdown 等文件使用仓库固定版本的 Prettier，通过 `npm ci` 安装：

```bash
gofmt -w cmd/server/main.go
npm ci
npm run format -- config.example.yaml
npm run format:check -- config.example.yaml
```

编辑器使用项目的 `node_modules/prettier`，与命令行共用版本和规则。Go 的构建和测试继续使用 Go 工具链

## 版本与发布行为

本地源码构建和 Docker 构建通过 `git describe --tags --always --dirty` 确定显示版本。正式构建通过 linker flags
写入发布版本、完整 commit SHA 和 UTC 构建时间；没有发布元数据时，服务分别显示 `dev`、`none` 和 `unknown`

本地增强版本使用 `v<upstream>-aug.N` tag，基于新上游版本的首个本地版本从 `aug.1` 开始

所有 tag 都会触发 GoReleaser，`v*` tag 还会触发多架构 Docker 构建；发布资产前，`CHANGELOG.md` 必须包含与 tag 匹配的条目

## 贡献

欢迎贡献，请保持变更范围清楚，执行相关检查，并在 Pull Request 中说明行为变化与验证结果

## 许可证

CLIProxyAPI 使用 [MIT License](LICENSE)

## 社区

QQ 群：188637136

Telegram 群：https://t.me/CLIProxyAPI
