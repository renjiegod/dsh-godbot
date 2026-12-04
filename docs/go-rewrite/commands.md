# 命令行与工作区备份（P4.5）

`godbot` 的 `run`、`wait`、`inspect`、`export`、`mcp` 与 `workspace` 接替 JS 的 `bin/godbot.mjs`：命令、参数、JSON 输出、
错误输出和退出码不变（`contracts/cli-mcp.json`）。另有 `godbot mcp --bridge`：ACP CLI Bot 用的 stdio MCP 桥。
`serve`、`migrate` 照旧。

## 1. 自动化命令（`internal/runs`）

| 命令 | 说明 |
|---|---|
| `godbot run --title T --criteria C [--bot ID] [--request-id ID] [--wait]` | `POST /runs`，没给请求 ID 时生成一个并在 stderr 打印 `Request ID: …` |
| `godbot run --workflow ID --revision N …` | 运行已保存的工作流（`revision` 按 JS `Number()` 解析，须为正整数） |
| `godbot wait RUN_ID [--timeout S]` | 轮询 `GET /runs/<id>`，超时、网络错误和 502/503/504 重试，等不到时返回 `state: "timeout"` |
| `godbot inspect RUN_ID`、`godbot export RUN_ID [--output FILE]` | `--output` 以 `wx`、0600 写文件 |
| `godbot mcp` | stdio MCP 服务器，5 个工具 `run`、`run_workflow`、`wait`、`inspect`、`export` |

环境变量 `GODBOT_URL`（HTTPS，或回环 HTTP）、`GODBOT_TOKEN_FILE` / `GODBOT_TOKEN`。退出码：0 成功，1 failed/stopped，2 请求错误，
3 needs_input，4 等待超时，5 结果未知。

为了逐字节一致，输出走 `internal/jsvalue`（JS 的 `JSON.parse`/`JSON.stringify` 规则：数字按 `Number#toString`、对象按 JS 属性顺序、
字符串按 JS 转义），参数解析与 fs 错误文本走 `internal/nodecompat`（Node 的 `util.parseArgs` 严格模式与 `ENOENT: …` 措辞）。

`go test ./internal/runs` 的 `TestMatchesTheJSCommand` 在同一个假自动化 API 上跑本仓 `bin/godbot.mjs` 和 Go 命令共 45 种调用
（成功、各状态的等待、超时、网关重试、拒绝、非 JSON 回复、URL 与令牌校验、参数错误、MCP 各方法），比较 stdout、stderr、退出码和
发出的请求，全部一致。`TestToolDefinitionsMatchTheContract` 对照 `contracts/cli-mcp.json`。

`godbot --help` 打印 JS 的帮助文本，加上 `serve`、`migrate`、`--version` 三行。`godbot sandbox list|login` 属沙箱账号（P6），
现在返回错误。

## 2. ACP 的 stdio MCP 桥（`godbot mcp --bridge`）

`internal/cli/bridge.go` 移植 `src/drivers/external/mcp-stdio.js`：从 `GODBOT_MCP_URL`、`GODBOT_MCP_TOKEN` 读回环团队服务器的地址和令牌
（不进命令行参数），把 stdin 上每行 JSON-RPC 发给 `TeamServer`，SSE 回复（进度通知与结果）逐条写到 stdout。

可写宿主把 `[<本程序>, "mcp", "--bridge"]` 作为 `host.Config.MCPBridge` 交给 `cli.ExecutorConfig.StdioBridge`，执行者给 CLI 会话的
`MCP.StdioCommand` 就是它。ACP 会话的传输顺序不变：Streamable HTTP → stdio 桥 → 无团队工具；不支持 HTTP MCP 的 ACP CLI 现在经桥
拿到团队工具（以前没有）。

- `TestBridgeRelaysTheTeamServer`：桥在真 `TeamServer` 上转发 initialize、tools/list、带进度通知的 tools/call，解析错误回 -32700。
- `TestACPTeamToolCallsThroughTheStdioBridge`：`fake-acp.mjs --no-http-mcp` 经桥完成单次、并发两次和需审批的团队工具调用；不给桥时没有团队工具。
- `TestACPBotTeamToolsThroughTheBridge`（`internal/app`）：可写宿主上的 Devin CLI Bot（假 CLI 只认 stdio MCP），团队工具调用经宿主自己
  启动的桥回到宿主并拿到回答。

## 3. 工作区备份（`godbot workspace`，`internal/migrate`）

```sh
godbot workspace backup   --home GODBOT_HOME --file ARCHIVE --password-file FILE
godbot workspace restore  --home GODBOT_HOME --file ARCHIVE --password-file FILE [--map FROM=TO ...]
godbot workspace recover  --home GODBOT_HOME
godbot workspace rollback --home GODBOT_HOME
```

`--home` 是 Go 的 Godbot 主目录（须为绝对路径；`--state-dir` 可覆盖，`--profile` 只做校验）。宿主须已停止：命令拿不到
`godbot.lock` 时报 `Stop this Godbot Host before backup or restore`。

**格式**：与 JS 0.2.71 的 `dsh-godbot-workspace/v2` 相同（`GODBOT1\n` + scrypt 盐 + nonce + AES-256-GCM 标签 + gzip JSON），
所以 JS 的备份能恢复到 Go 主目录，Go 的备份也能用 JS 的 `godbot workspace restore` 恢复。包内各字段照 JS：可移植的团队状态（去掉连接器、
供应商、密钥、手机、IM 等，能力只留技能）、`records`（不含凭据集合，进行中的例程暂停）、看板、团队目录的受管文件、Bot 会话的 v4 日志
（Go 会话按头行加事件行写成 `session.v4.jsonl`）、附件、工作区登记、归档与置顶、定时任务。Go 另写 `godbotHome`，Go 恢复时直接映射。

Go 主目录与 JS 的对应：

| JS 团队目录里 | Go 主目录里 |
|---|---|
| `state.json` | `godbot.db` 的 `team_fields`/`entities`（备份时按 `meta.teamFieldOrder` 排序，`revision` 取 `meta.revision`） |
| `godbot.sqlite3` 的 `records`、`board_*` | `godbot.db` 同名表 |
| `usage.sqlite`、`execution.sqlite` | `godbot.db` 的 `calls` 等、`history.db`；备份时按 JS 表结构生成这两个 SQLite 文件 |
| `memory/`、`ledger/`、`skills/`、`avatars/`、`handoff-results/`、`group-lines/`、`group-logs/`、`workspace/` | 主目录下同名目录 |
| dsh 会话日志、`attachments/v1`、`storages/*.json` | `sessions`/`session_events`、`files/`、`dsh_storages` |

**恢复替换什么**：与 JS 恢复替换团队目录一致——团队状态、记录与看板、用量与执行历史、旧团队的会话（`sessionRefs` 加后代）、
受管目录，以及团队目录里的其他目录（`learning`、`browser-profiles` 等，挪开）和团队目录的设置文档（`inflight`、`ocr`、`secrets`、
`update-settings`、`update`）。主目录的模型配置、凭据引用、密钥库和原 profile 级设置（供应商账号、手机、沙箱）保留。不属于旧团队的
会话保留；包里的会话若与它们撞 ID 则拒绝。`meta.revision` 取两边较大者加一，客户端一定刷新。

**路径映射**：沿用 JS 的规则（最长前缀优先、经真实路径匹配系统别名、只改 `cwd`/`path`/`workDir` 等字段）。主目录若放在 JS 团队目录的位置
（`<dsh>/godbot/<profile>/team-workspace`，e2e 驱动就这样放），三层对应完全一致；放在别处（如 `~/.godbot`）时整个主目录对应 JS 的团队目录。
Go 备份给 JS 恢复时，这种主目录下的路径映射到 JS profile 目录而不是团队目录（JS 只认两个团队目录名），其余一致。

**原子性**：每个目标先在旁边生成 `.godbot-new-<token>`，写好 `.godbot-restore.json`（applying）后逐个改名，原文件改名为
`.godbot-old-<token>`；完成后标 complete。两个数据库先做 TRUNCATE 检查点并去掉 WAL/SHM，改名时不会带上旧 WAL。中途被杀时，
`recover`（以及下一条 workspace 命令）按日志撤回；`rollback` 撤回最近一次完成的恢复。

测试（`go test ./internal/migrate -run TestWorkspace`）：

- `TestWorkspaceBackupRestoreRollback`：Go→Go 恢复的每一部分，机器设置保留，`rollback` 后两库全表与全部文件与恢复前逐字节一致。
- `TestWorkspaceRecoverAfterAnInterruptedRestore`：在第 3 个改名前中断，`recover` 后与恢复前一致。
- `TestWorkspaceRestoresAJSBackup`：`scripts/go-rewrite/workspace-archive-fixture.mjs` 用本仓 JS 代码建 profile（zstd 与明文日志、子代理、无关会话、
  记录、看板卡、图片与文件附件、账本、两个 SQLite 账本、定时任务、工作区登记）并用 JS 命令备份，Go 恢复后逐项核对。
- `TestWorkspaceBackupRestoresInJS`：Go 备份用 JS 命令恢复，核对状态、会话日志、团队目录和附件。
- `TestWorkspaceCommandRefusals`：参数、锁、空口令、`--map` 等错误文本与 JS 一致。

## 4. 冻结用例（`node scripts/e2e.mjs --host go --case <id>`）

`test/e2e/go-host.mjs` 在 JS 安装路径 `<home>/profiles/web/node_modules/dsh-godbot/bin/godbot.mjs` 放一个启动器，
原样转交参数、标准输入输出和退出码给 Go 构建的 `godbot`；`workspace … --home <home>` 换成 Go 主目录（驱动把它放在 JS 团队目录的位置）。
`test/e2e/go-p45.mjs` 登记下列用例，`--case` 跑冻结文件。

| 用例 | 结果 | 停在哪里 |
|---|---|---|
| E4 | 通过 | — |
| E4-FULL | 通过 | 原样运行，含 Bot 派工、群轮次回执、验收、断电式重启与历史证据访问限制 |
| E5 | 通过 | — |
| E6 | 通过 | — |
| E8 | 通过 | — |
| E8-WORKSPACE | 通过 | `test/e2e/go/E8.mjs`：E8 去掉任务分配，改为 Bot 在私聊里回复证据，其余照冻结文件 |
| E10 | 通过 | 本地与 Docker 阶段原样通过，包括两个 Bot 登录状态隔离、接管、过期与重启、虚拟桌面逐操作审批、崩溃后收回容器及原数据卷重开。专用云端 Docker 未执行 |
| E11 | 未通过 | `E11.mjs:34`：任务板页的「多人共享与审计」邀请（`automation.people.*`，P4.6） |
| E17 | 通过 | — |
| WORKSPACE-CAPABILITIES | 部分通过 | 已通过组件发布与回复、浏览器接管与电脑设置、录制网页示范和审核 Skill。`WORKSPACE-CAPABILITIES.mjs:339` → `:200`：执行策略中「规则名称」不可编辑 |

本机 Docker 容器浏览器由宿主环境变量 `GODBOT_BROWSER_CONTAINER_IMAGE` 指向本机已安装镜像后启用，仅使用本机 Unix socket。运行冻结 E10 时可以用 `GODBOT_E2E_BROWSER_IMAGE` 指定本机镜像摘要。

## 5. 冻结团队通道注册盘点

在仓库中运行 `go run ./scripts/go-rewrite/report-team-dispatch.go -source HEAD`。JSON 逐个列出冻结团队通道名称及 Go 分派位置，并给出 Android 调用名称的合计。`-source` 可指向已提交的候选或旧版本，`-contract` 默认固定到 212 个团队端点的冻结清单。`-require-registered` 在有未注册名称时返回非零。

盘点只识别显式分派。已注册名称仍可能有关闭态、占位返回或不同的可用范围。权限、错误码、响应和推送要通过对应的跨端测试验证。

在候选归档的 E2E 命令加 `--capture-trace`，把各用例的归一化观测存入报告目录。用 `node scripts/go-rewrite/report-contract-observations.mjs --dispatch DISPATCH_JSON --report-dir E2E_DIR --output FILE` 查看各冻结端点在哪些用例出现成功回执或错误码，以及 JS 基线可用的样本。报告要求分派清单、Go 归档和用例来自同一提交。

要比较冻结 SSE 清单，运行 `node scripts/go-rewrite/compare-feed.mjs --baseline dsh-godbot-0.2.71.tgz --candidate candidate.json --go-publisher-key PUBLIC_KEY --output FILE`。脚本从实际启动的两个包读取公开流，对比十种事件的代表样本，包括聊天流的开始、累计文本和结束。Web 独有的 `turn-end` 需要通过 `view=standalone` 订阅。

## 6. 无图形远程电脑

`godbot computer serve --headless --home DIR --relay URL` 可单独运行有用户审批的远程终端。目录须由当前用户独占。同一目录重新启动可继续使用已保存的身份和配对。首次配对由目标电脑的所有者执行 `godbot computer pair --home DIR` 生成一次性链接。用 `godbot computer sessions --home DIR` 查询审批请求，再执行 `godbot computer approve --home DIR SESSION_ID` 或 `deny`。用 `godbot computer controllers --home DIR` 查已配对设备及授权，`revoke` 可撤销设备并关闭其终端。

所有者可在 Web 工作台的 **远程访问 → 终端与桌面** 查看目标状态并复制配对链接。在 macOS 上可通过面板启用或停用受管终端服务。默认使用该 Web 宿主资料目录中的 `computer-host`，已有独立终端用户服务可用 `GODBOT_COMPUTER_HOME=DIR` 指定其目录。忙时停用请求保留到会话结束，也可以在面板取消。终端宿主由独立进程管理。

macOS 可以用 `godbot computer install --home DIR --relay URL` 启用单独的终端用户服务。使用同一目录执行 `godbot computer uninstall --home DIR` 时，正在请求审批、已批准或仍在运行的终端会阻止卸载。服务保留原身份、配对和授权。

在有 macOS 图形登录的测试机设置 `GODBOT_RELAY_BIN`，执行签名测试归档专项：

```sh
node scripts/go-rewrite/smoke-managed-computer.mjs --candidate candidate.json --go-publisher-key PUBLIC_KEY --output managed-computer.json
```

该专项使用隔离账号目录、唯一 LaunchAgent、回环中继和两个启动自同一归档的宿主。浏览器验证启用、忙时请求停用、跨宿主重启的原终端读写及取消请求，最后关闭终端并确认服务已经自动移除。原生屏幕录制和辅助功能需要单独验收。

## 7. 还没做

- `godbot sandbox list|login`（P6 沙箱账号）。
- 整队 CI 运行（绑定到 Bot 或群的凭据）：Go 宿主答 503（见 p4-4-schedule.md §6）。
- Go 主目录不在 JS 团队目录位置时，Go 备份给 JS 恢复，主目录内的路径映射到 JS profile 目录（见 §3）。
