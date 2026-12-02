# 连接器：Go 实现说明（P6 连接器部分）

MCP 连接器在可写 Go 宿主上的实现，行为参照冻结 JS 0.2.71 的 `src/host/team-runtime/core/connectors/`（`index.js`、`gateway.js`、
`oauth.js`、`catalog.js`）与 `connector-tools.js`，MCP 客户端参照 dsh 0.2.2-rc.5 的 `dsh-mcp-client` 与 `dsh-mcp-resources`。
邮箱账号配置、只读搜索与按 UID 读信由 GB-190 接入。

## 1. 包结构

| 位置 | 内容 |
|---|---|
| `internal/connectors/client.go` | JSON-RPC 会话：`initialize`（请求 2025-06-18，接受 2024-10-07 至 2025-11-25）、`notifications/initialized`、分页 `tools/list`、`tools/call`、任意请求（资源）、服务器的 `ping`、`notifications/tools/list_changed`；ctx 结束时发 `notifications/cancelled`，超时文案 `MCP error -32001: Request timed out`；JSON-RPC 错误照 SDK 写成 `MCP error <code>: <message>` |
| `internal/connectors/stdio.go` | 子进程按行收发 JSON-RPC；环境是宿主环境去掉凭据形名字（`KEY|PASSWORD|SECRET|TOKEN`，同 dsh-subprocess）、`DSH_*` 与 `GODBOT_*`，再加连接器自己的变量；独立进程组，关闭时先关 stdin，再 SIGTERM、SIGKILL |
| `internal/connectors/http.go` | Streamable HTTP：POST，答复是 JSON 或事件流；`Mcp-Session-Id`、`Mcp-Protocol-Version`；初始化后开独立 GET 流收通知（405 即没有）；关闭时 DELETE；会话 404 视为连接断开 |
| `internal/connectors/schema.go` | `BridgeSchema`（`connectorSchema`）：给本机 CLI 的输入 schema 展开本地 `$ref`、`const` 变单值 `enum`，联合类型、外部或递归引用等拒绝（中文原文）；`PublicToolName`（`mcp__<服务器>__<工具>`，非法字符替换、超 64 字符截断并加 12 位 SHA-256） |
| `internal/connectors/content.go` | 工具结果给模型的文字（`extractText`）与资源结果（`MCP server: <名>` 加 JSON，二进制只写长度） |
| `internal/connectors/catalog.go`、`catalog.json` | 服务目录全文，由 `scripts/go-rewrite/generate-connector-catalog.mjs` 从 `catalog.js` 生成；GitHub 的 OAuth 应用在运行时读 `GODBOT_GITHUB_OAUTH_CLIENT_ID`；密钥名与自定义连接器 id 的规则 |
| `internal/connectors/oauth.go` | OAuth：未认证探测的 `WWW-Authenticate` → 受保护资源元数据（含 well-known 回退）→ 授权服务器元数据（RFC 8414 与 OIDC，按路径）；客户端依次取目录、上次保存、客户端元数据文档（`GODBOT_OAUTH_CLIENT_METADATA_URL`）、动态注册，都不行时行显示 needs-client；PKCE S256、`resource`、`state`、RFC 9207 `iss` 校验；换取与刷新令牌（客户端认证方式照 SDK 选择）；GitHub 设备码 |
| `internal/host/connectors.go` | 挂载与对账（`sync`，`force` 全部重挂）、连接断开后的重连（500 ms 起翻倍、上限 30 s、10 次后清空工具）、每个会话能用的工具（`tools.Connectors`）、工具执行、资源、系统提示词的 MCP 段、设置页的行 |
| `internal/host/connector_endpoints.go` | `connector-*` 端点、OAuth 浏览器与设备码流程、401 后刷新、从 Claude Desktop、Cursor、VS Code 导入、`request_connector` 卡片的结算与通知 |
| `internal/host/connector_tools.go` | `connector.tools`（详情抽屉的“连接器工具”）、观察 Bot 实际拿到的工具与调用回执、`list_connectors` 与 `request_connector`、会话线程（`threads.js`）的几个判断 |
| `internal/host/secretstore.go` | 连接器凭据存成团队密钥：`settings.secrets` 里的条目，值在 vault 的 `godbot-secret:<NAME>`，新条目 scope 为 `[]`（没有 Bot 能用）。值读一次后留在内存，模型请求与工具结果都按全部已存值脱敏 |

## 2. 与 JS 的对应

- **网关**：JS 在插件进程里起本地网关，`dsh-mcp-client` 只拿到 `127.0.0.1` 地址和随机 nonce。Go 的客户端就在宿主进程里，
  网关的规则直接放在传输层：凭据每次请求现取（刷新后立即生效，换令牌不重挂），只允许 HTTPS 或本机 HTTP，不跟随重定向，
  401 先刷新一次再重试，仍 401 时以 JSON-RPC 错误回答（“The <id> connector needs sign-in again…”），地址里的用户名口令转 Basic。
- **只读**：同步工具目录时只发布带 `readOnlyHint` 的工具；调用时不带 `readOnlyHint` 的工具在本地拒绝（-32600 原文）。打开只读开关不重挂，
  已发布的写工具在下次挂载前仍在列表里，调用被拒，与 JS 一致（E2 依赖这一点）。本地命令型连接器开了只读则整个不可用。
- **授权**：`offFor` 里的 Bot 拿不到 `mcp__<id>__*`；三个资源工具只要有服务器挂载就在列表里（与 JS 的工具名一致），
  但资源请求不接受对该 Bot 关闭的服务器（JS 这里不检查，Go 收紧）。审批等待期间授权或挂载变了，调用以
  “此会话的连接器授权或挂载已变更，请重新检查成员工具。”失败。
- **本机 CLI**：回环团队 MCP 服务器（`internal/cli/mcp.go`）列出会话工具集里的连接器工具，schema 用 `BridgeSchema`，
  无法表示的工具不列出；调用回到 Godbot 的工具管线（审批卡片照常）。`tools/list` 被记为该会话观察到的目录。
- **观察**：模型路由的 Bot 每次自己的模型请求（不含带 `Purpose` 的辅助请求）记下提供了哪些连接器工具；会话事件的
  `tool/call`、`tool/result` 记下最近一次调用回执。`connector.tools` 据此给出 `listed`、`result` 和不可用原因。
- **行**：`connectors` 字段（`state` 与 `connector-*` 的回答）每行 `state` 为 off、connecting、ready、error、needs-sign-in、needs-client，
  外加 `pending`（浏览器地址或设备码）、`readOnly`、`offFor`、`account`、`custom`。`tools` 恒为 0：JS 网关没有 `toolCount`，Go 保持一致。
- **系统提示词**：MCP 段（dsh 顺序 MCP_SERVERS，在 Bot 段与记忆之后）列出资源工具可用的服务器名和各服务器自己的说明。
- **差异**：启动一次连接加首个工具目录最多 60 s（JS 不限时，挂住的服务器会让 `connector-add` 一直等）；图片结果写成文字占位，不存附件；
  断线重连期间行仍显示 ready（与 JS 相同，dsh 的内部状态不进行）。

## 3. 测试

```sh
go test -race -count=1 ./internal/connectors                       # stdio、Streamable HTTP（JSON 与事件流）、401 刷新、超时取消、schema、OAuth、设备码
go test -race -count=1 -run TestConnector ./internal/host          # 经宿主的 OAuth 浏览器登录、令牌不落库、刷新、撤销后要求重新登录、GitHub 设备码
go test -race -count=1 -run TestP6Connectors ./internal/app        # 可写宿主：connector-add、模型 Bot 读写、审批、只读、offFor、重启、导入的密钥头、移除
node scripts/e2e.mjs --host go --case E1 --report-dir <目录>       # 冻结 E1：三种后端读连接器、抽屉、终端按钮，停在 message_bot 委派
```

所有测试只用回环假服务（`127.0.0.1`），不连真实 MCP 服务器或 OAuth 提供方。

## 4. 邮箱和剩余差异

- Web 所有者可新增、替换和移除应用密码账号。保存前验证 IMAP 与 SMTP 登录，口令只进 vault。自定义外部服务器使用 TLS，或者先升级 STARTTLS。
- Bot 的 `mail_search` 只读查询邮件标题和地址，沿用 `connector-set` 的 `offFor` 授权。已提供的工具每次执行仍检查会话归属与当前授权。
- `mail_read` 用同一授权按目录和 UID 读取单封邮件。IMAP 以 `EXAMINE` 选目录，读取邮件头、正文结构及最多 64 KiB 的纯文本 MIME 段，`BODY.PEEK` 保留原未读状态。结果正文最多 16 KiB，附件仅列最多 20 个名称和 MIME 字节数。
- `go test -race ./internal/mailbox ./internal/host -run 'Test(ReadMail|Mailbox|SearchFetches)'` 使用回环 IMAP/SMTP 验证认证、搜索、按 UID 读信、未读状态、限幅、撤权和移除。SMTP 用例只校验登录。
- 邮件线程、保存附件、HTML 正文及 UTF-8/ASCII/ISO-8859-1 之外的正文编码待实现。`mail-rule-set`、`mail-send-answer`、`mail-sign-in-code`、`mail_draft`、`mail_send` 和 `mail_update` 待实现。当前 IMAP 搜索和读信各自连接，真实服务商与 Google OAuth 尚待验收。
- 团队密钥面板的写端点（`secret-set` 等）仍属 P4；连接器自己的凭据经本文件的密钥存储写入。
- 真实 CLI 的 L-CLAUDE、L-CODEX 未运行（需要用户本机登录）；连接器部分与 E1 用的是同一条路径。
