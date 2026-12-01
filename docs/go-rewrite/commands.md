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
| E4 | 未通过 | `E4.mjs:11` → `tickets.mjs:84` `connector-add`：MCP 连接器（P4/P6） |
| E4-FULL | 未通过 | `E4-FULL.mjs:9` → `tickets.mjs:84` `connector-add` |
| E5 | 未通过 | `E5.mjs:10` → `automation-client.mjs:25` → `native-ui.mjs:40`：设置里的任务板页（“分配任务”）与 CI 凭据（P4.3、P4.4） |
| E6 | 未通过 | `E6.mjs:12` → 同上 |
| E8 | 未通过 | `E8.mjs:18` `dispatch` `task.create`：主人的任务接口（P4 任务）。之后的备份、恢复、回滚由 E8-WORKSPACE 跑通 |
| E8-WORKSPACE | 通过 | `test/e2e/go/E8.mjs`：E8 去掉任务分配，改为 Bot 在私聊里回复证据，其余照冻结文件 |
| E10 | 环境失败 | `E10.mjs:204` 缺 Docker 镜像 `dsh-godbot-browser:1`；用例不用命令行，测的是 Bot 浏览器（P4/P6） |
| E11 | 未通过 | `E11.mjs:11` → `tickets.mjs:84` `connector-add` |
| E17 | 未通过 | `E17.mjs:79` → `automation-client.mjs:25` → `native-ui.mjs:40` 任务板页 |
| WORKSPACE-CAPABILITIES | 未通过 | `WORKSPACE-CAPABILITIES.mjs:331` → `automation-client.mjs:25` → `native-ui.mjs:40` 任务板页 |

这些用例里命令行本身只在 `ciTeam` 之后用到；`/runs` 自动化接口、CI 凭据和任务属 P4.4 与 P4 任务，接口就绪后用例会走到命令行这一步。

## 5. 还没做

- `godbot sandbox list|login`（P6 沙箱账号）。
- 宿主侧的自动化 API（`/runs`、`/hooks`、CI 凭据），任务与工作流（P4.4、P4.3）：命令行已对照 JS 命令，但 Go 宿主还没有可连的接口。
- Go 主目录不在 JS 团队目录位置时，Go 备份给 JS 恢复，主目录内的路径映射到 JS profile 目录（见 §3）。
