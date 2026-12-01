# 回合与收件箱语义：Go 实现指引（P2）

回合、收件箱、引导、子代理、中断、压缩与审批的语义规格是 P0.5 写的 [`contracts/semantics/`](../../contracts/semantics/README.md)，
以冻结 JS 0.2.71（`29dc3dd`）和 dsh 0.2.2-rc.5 为准，每条规范性陈述带源码出处。本文不重复规格，只说明 Go 版怎么按它实现、
用例由哪个包负责、现在做到哪里。G2 的 e2e 入口见 [g2-e2e-map.md](g2-e2e-map.md)。

## 1. P2 准备补了什么

P0 已有完整规格和 143 条用例。P2 准备逐条对照源码复核后补写：

| 补写 | 位置 | 用例 |
|---|---|---|
| 五类故障切换触发的判定顺序、每类的码、状态与文案，以及码的来源 | turns.md §8.3 | SEM-FAIL-008 至 013 |
| 排队、引导、追加三种输入与 dsh 原语的对应；追加不唤醒 | turns.md §13.1 | SEM-TURN-017 |
| 后台作业与子代理是回合的输入；作业的编号、上限、转后台、重启不恢复 | turns.md §13.2；subagents.md §2 | SEM-SUB-009 至 011 |
| 去掉 dsh 后的事件处理顺序（显式管线） | turns.md §13.3 | — |
| `inflight` 存进主库、导入的记录在首次启动时接续 | turns.md §13.4 | SEM-RES-015 |
| 回合号来自日志 | turns.md §13.5 | SEM-TURN-018 |
| 会话日志写路径：编号、surface 标记与替换、两种投影、未知事件、被打断回合的补齐、与导入日志读法相同 | [session-log.md](../../contracts/semantics/session-log.md) | SEM-LOG-001 至 008 |

合计 163 条用例：24 条已有 JS 测试覆盖，30 条部分覆盖，109 条缺口（统计表在 test-cases.md 末尾，由测试核对）。

## 2. 任务清单上的语义在哪里

| 语义 | 规格 | 用例 |
|---|---|---|
| 排队（queue） | turns.md §3.1–§3.3、§4.1、§13.1 | SEM-TURN-002、012、013 |
| 引导（steer） | turns.md §3.2、§4.1、§4.4、§13.1 | SEM-TURN-003、004、014，SEM-CANCEL-008 至 010 |
| 追加（append / inject） | turns.md §3.1、§13.1 | SEM-TURN-017 |
| 取消 | turns.md §4.3、§4.4 | SEM-CANCEL-001 至 007 |
| 回合结束路由 | turns.md §6、§7 | SEM-ROUTE-001 至 023 |
| 子代理 | subagents.md §1、§3 | SEM-SUB-001 至 005 |
| 后台作业 | subagents.md §2、§4；turns.md §13.2 | SEM-SUB-006 至 011 |
| `inflight` 恢复 | turns.md §11、§13.4；session-log.md §6 | SEM-RES-001 至 015，SEM-LOG-007 |
| 五类故障切换触发 | turns.md §8.3 | SEM-FAIL-001、008 至 013 |
| 换备用 Agent / 备用 Bot | turns.md §8.1、§8.2 | SEM-FAIL-002 至 007 |
| Bot 收件箱与群聊投递 | inbox.md | SEM-INBOX-*、SEM-ROOM-* |
| 审批 | approvals.md | SEM-APR-* |
| 压缩与换段 | compaction.md | SEM-CMP-* |

## 3. 包分工

| 包 | 负责 | 现状 |
|---|---|---|
| `internal/session` | 会话事件库：追加（编号、校验、批量原子）、打开时补齐被打断的回合、模型视图与对话视图的投影、回合号；附件存放 | P2.1 已实现：`DB`（主库 `session_events`，`Create`/`Append`/`Read`/`Open`/`LastTurn`）、`Validate`、`Repair`、`State`、`ModelView`、`Transcript`、`Attachments`；过 SEM-LOG-001 至 008、SEM-TURN-018 |
| `internal/turns` | 回合引擎：每个会话的收件箱（排队、引导、追加）、回合生命周期与取消、结束路由、故障切换、请求去重、`inflight` 恢复。模型 Bot 与 CLI Bot 共用 | P2.2 已实现：`Engine`（`Prompt`/`UpdateQueue`/`Cancel`/`Followup`/`Steer`/`Inject`、`StopChat`、`StopBot`、`Deliver`、`Start`/`Recover`、`UnblockBots`/`ResumeBot`），执行器接口 `Executor`（P2.3 的 Agent 循环与 P3 的 CLI 驱动接在后面），§13.3 的显式管线，`inflight` 存 `settings.inflight`（`SettingsJournal`），`OutcomeOf`、`RestartInterrupted`、`FailoverTrigger`、`ValidateFailover`；过 65 条 P2.2 用例。P4.1 起引擎自己运行持久 Bot 收件箱（`inbox.go`：入队必须落盘、对话内按序、未读合并、流过滤与首个内容即 accepted、回合结束迁移、重启复核与已接受请求续跑、回复幂等、进度）、请求去重（`requests.go`）、工作树持久化与长结果文件、放弃等待与启动时清理（`works.go`）、`message_bot` 与对话路由（`messagebot.go`、`routing.go`），持久字段经 `Store`（`durable.go`）；群聊轮次经 `RoomHooks` 交给 `internal/team`；过 33 条 P4 用例。账本（pair ledger）仍经 `Ledger` 接口留给后续 |
| `internal/agent` | 内置 Agent 循环：一步之内的请求装配、模型调用、工具执行与结果提交；系统提示词；压缩与换段 | P2.3 已实现：`Executor`（`turns.Executor` 与 `turns.PreStepper`，`Attach` 接引擎、`Notify` 接 `turns.Config.Notify`、`NoteCutOffTurn` 接 `Hooks`）；一步之内：系统提示词（dsh 的 harness 身份、`BotPrompt` 即 `core/prompt.js`、记忆段、按天的运行时事实）放 `system/message`，文件与已卸载图片投影成句柄文字，经 `Step.Stream`（故障切换）调用模型，流写成 `assistant/message` 的紧凑 `stream` 记录并有实时帧 `Live`；纯交接包用固定回执不调模型；工具经 `Tool`/`Toolset` 接口，并行安全的最多 10 个同时跑、结果按模型顺序提交，取消时 `ABORTED`/`ABORTED_BEFORE_DISPATCH`；max-tokens 不执行工具；请求错误链：管家换段、图片卸载、dsh 溢出压缩（团队外会话）、`dsh-llm-retry`（`llm/retry`、`llm/retry-started`）；子代理工具 `subagent`（子会话跑在同一引擎，结算通知按父会话空闲/运行中 followup/steer）。管家：线、步前硬线、回合结束检查、原地检查点、换段与交接包、输入转发与回滚、重启滞留输入、New session、目录与引擎换段，团队的分段记录经 `Parts` 接口（`Folders`、`Engines` 可选）。过 27 条 P2.3 用例 |
| `internal/llm` | 模型网关：四种协议的流式客户端、错误分类、重试与计量、供应商与模型目录 | 四种协议都可用（P2.4）：Anthropic Messages 与 DeepSeek 对 `test/e2e/model.mjs` 验证，OpenAI Chat 与 Responses 对 Go 假模型 `internal/testutil/fakeopenai` 验证；DeepSeek 含 Files API、tool-change 块与 beta 头、`deepseek-messages` 回放、推理强度映射、压缩标记；OpenAI 两种协议按 pi-ai 的兼容开关（`Compat`）组装请求并写 `pi-ai` v2 回放状态；`RetryPolicy`、`Meter`、`Catalog` |
| `internal/secrets` | 密钥库：主密钥放系统钥匙串的加密库文件、JS `secrets.json` 两种格式、`$DSH_SECRET_<名称>` 展开与出站脱敏 | 可用（P2.4）；与 JS `secrets-crypto.js` 双向互通已测 |
| `internal/tools` | 内置工具、团队工具、审批、权限预设、后台作业、OS 沙箱 | P2.5 已实现（见 [tools.md](tools.md)）：`Set`（`agent.Toolset`，按会话种类给出与 golden 一致的工具名：模型路由的 Bot 71 个、本机 CLI 72 个、带连接器 76 个），调用管线（`GODBOT_TEST=1` 审批策略文件、执行策略 `Governance`、参数校验、结果去密钥），dsh 内置工具（bash、文件、glob/grep、web_fetch、todo、作业等，宿主负责的经 `Service`），团队与浏览器工具经 `Team` 接口，`Approvals`（卡片、竞答、`never`、取消），`Presets`（三档），`SeatbeltArgs`/`BwrapArgs`/`DetectRunner` 与升级，`Jobs`，`RedactModels` 与 `$DSH_SECRET_<名称>`；过 12 条 P2.5 用例与 P4 的 SEM-APR-003 |
| `internal/team` | 团队通道：P1 的读端点；写端点经 `Writer` 交给可写宿主，只读宿主照旧以 `bot/read-only` 拒绝；P4 起承担群聊 | P1 读路径；P2.6 加 `Writer`、`send` 的 requestId 校验（SEM-REQ-006）；P4.1 加群聊轮次 `Rounds`（`rounds.go`、`rounds_hooks.go`：成员并发、240 s 无响应与 15 s 工作宽限、忙碌成员引导、审批让出、有序与无序召唤、轮次中并入用户消息、迟到回复与失败、帮手失败行，群自身会话以合成的 `group_relay` 步运行、不调用模型），过 7 条 P4 用例 |
| `internal/host` | 可写宿主（`godbot serve --writable`）：在主库会话库上组装回合引擎与 Agent 循环，按存储的团队状态实现 `turns.Team`/`Hooks` 与 `agent.Parts`/`Routes`/`Prompts`/`Attachments`；模型路由读导入的 `model_config`，密钥经 `internal/secrets`；审批卡片；写端点与 `session/*` RPC；SSE 实时事件 | P2.6 已实现；G2 收口接上 `internal/tools.Set`（`toolset.go`：`Sessions`、`Team` 中的 `ask_user`/`list_bots`/记忆工具、`tools.Approvals`、作业通知与引导转后台、审批策略文件、`RedactModels`），记忆段（`memory.go`），空 home 的首个 Main Bot、`create-bot`、`bot-new-part` |
| `internal/cli` | 本机 CLI 驱动与 CLI Bot 的回合执行者 | P3 协议层与 G3 接入（[cli.md](cli.md)、[g3-e2e-map.md](g3-e2e-map.md)）：Claude Code、Codex、ACP 驱动与运行器，`Executor`（`turns.Executor`，经 `agent.Executor.ExternalStep` 写日志），回环团队 MCP；8 条用例全部通过 |

依赖方向：`llm` ← `session` ← `turns` ← `agent` ← `cli`（CLI 的步骤经 Agent 循环的 `ExternalStep` 写日志）；`tools` 由 `agent` 调用；`host` 组装 `turns`、`agent` 并实现 `team.Writer`；`httpapi` 调 `team`。

P1 的 `internal/team` 读路径的 `turnOutcome`（`session.go`）在 P2.2 改为调用 `turns.OutcomeOf`，只留一份。

## 4. 用例登记与测试约定

- 每条 SEM 用例在 `internal/semspec/cases.go` 登记归属包和步骤：P2.1–P2.7 是 P2 的七步，P3 是 CLI 驱动，P4 是团队协作。
  当前分布：`internal/session` 9（P2.1，含 SEM-TURN-018：回合号由会话库从日志读出）；`internal/turns` 65（P2.2）+ 33（P4）；`internal/agent` 27（P2.3）；`internal/tools` 12（P2.5）+ 1（P4）；
  `internal/team` 1（P2.6）+ 7（P4）；`internal/cli` 8（P3）。
- 归属包的测试调用 `semspec.Run(t, "<包>", impl)`：`impl` 里有的用例运行，其余跳过并写明“pending <步骤>: <编号> <标题>”。
  归属包还没建时，由 `internal/semspec` 的 `TestOwnersRunTheirCases` 代为列出并跳过。所以 `go test -v ./...` 能看到全部 163 条。
- `GODBOT_SEM_PENDING=1` 让 P2 各步（G2 门槛）待实现的用例失败而不是跳过，用来列出 G2 的缺口；P3、P4 的用例仍跳过并写明步骤。
  `GODBOT_SEM_PENDING=all` 让所有步骤待实现的用例都失败。未实现的函数和方法都返回 `ErrNotImplemented`，
  错误信息写明函数名、步骤和用例编号，不会返回零值冒充成功。
- `go test ./internal/semspec` 核对：登记表与 test-cases.md 的编号、顺序、标题一致；归属包和步骤合法；统计表与文件内容相符；
  已存在的归属包确实调用了 `semspec.Run`。
- 新增用例：先写进 test-cases.md（含前置、动作、预期、出处、覆盖），更新统计表，再在 `cases.go` 加一行，最后在归属包的
  `impl` 里实现。

## 5. 现在能跑什么

```sh
go test -race -count=1 ./internal/llm ./internal/turns ./internal/session ./internal/semspec ./internal/app
GODBOT_SEM_PENDING=1 go test ./internal/turns     # P2.2 的 65 条用例全部实现（P4 的 33 条跳过）
GODBOT_SEM_PENDING=all go test ./internal/turns ./internal/team ./internal/tools   # P4.1 起 P4 用例全部实现
node scripts/e2e.mjs --host go --suite p4-1 --jobs 3   # 群聊与交接的冻结用例原样在 Go 宿主上运行
GODBOT_SEM_PENDING=1 go test ./internal/session   # P2.1 的 9 条用例全部实现
GODBOT_SEM_PENDING=1 go test ./internal/agent     # P2.3 的 27 条用例全部实现（部分用 Node 起冻结假模型）
go test -race -run 'TestG2|TestWritable|TestReadOnlyHost' -v ./internal/app   # G2 的六个入口与写端点（可写 Go 宿主 + Go 假模型）
GODBOT_SEM_PENDING=1 go test ./internal/tools     # P2.5 的 12 条用例与 SEM-APR-003；工具名对照 golden（有 dsh 安装时重新生成 schema 比对）
go test -run TestProtocolConformanceWithFixtureModel -v ./internal/llm   # 需要 Node 24
# 用导入的真实数据副本（会被迁移，务必用 APFS 克隆）检查折叠、投影、补齐与逐字节重编码，只输出汇总：
GODBOT_SESSION_HOME=<副本> go test -run TestImportedCorpus -v ./internal/session
```
