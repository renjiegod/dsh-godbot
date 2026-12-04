# 本机 CLI 驱动：Go 实现说明（P3 协议层）

P3 的目标是让 Claude Code、Codex、Antigravity 等本机 CLI 作为一等回合执行者接入（实施方案决策 4：CLI Bot 由驱动直接执行，
不再伪装成模型适配器）。本文说明 `internal/cli` 现在做到哪里、怎么和 P2.2 回合引擎接上、哪些还没做。
行为参照冻结 JS 0.2.71：`src/drivers/external/*`、`src/host/team-runtime/core/local-agents/*`、`local-agents.js`，
以及 `test/external/*.test.js` 驱动夹具的方式。

## 1. 验收（G3 第一项）

`test/external/fixtures` 里的全部假 CLI 都由 Go 测试作为真实子进程运行（需要 Node 24，找不到 `node` 时测试跳过）：

| 夹具 | Go 测试 | 覆盖 |
|---|---|---|
| `fake-claude.mjs` | `TestClaudeApprovalTurnSteerAndInterrupt`、`TestClaudeShellReceiptKeepsOutputAndExitCode`、`TestClaudeHistoryFromTheTranscript`、`TestRunnerApprovalsFromThePresetFirst`（SEM-APR-008）、`TestRunnerIdleReaping` | `can_use_tool` 审批、工具、思考、引导并入等待中的提示、中断、shell 回执、转录文件读回历史、预设自动应答、空闲回收后 `--resume` |
| `fake-claude-turns.mjs` | `TestClaudeSelfStartedTurnsAndSteering`、`TestClaudeResumedCLIAnswersThePromptNotTheLeftoverTask`、`TestClaudeBackgroundTasks`、`TestRunnerBackgroundReplies`、SEM-SUB-006 | `command_lifecycle` 归属、CLI 自发回合、STREAM/MERGE 两种引导、恢复后先报告遗留任务、后台任务列表/输出/停止/过期、空闲 2 小时上限 |
| `fake-claude-dead.mjs` | `TestClaudeThatDiesBeforeReadingFailsTheTurn`、`TestRunnerRollsBackAnUnreadPrompt` | 读提示前退出 → `LOCAL_AGENT_EXIT`，已交付标记回滚 |
| `fake-claude-flaky.mjs` | `TestClaudeResumeOfAGoneConversation`、`TestRunnerReplayThenDelta`、`TestRunnerResumeFallsBackToAReplay` | 会话已不存在的恢复失败；新会话回放、之后只发增量；恢复失败后新开会话回放一次 |
| `fake-claude-lazy-init.mjs` | `TestClaudeLazyInitAndResume` | 首条消息后才报 `system/init`；`--resume` |
| `fake-claude-record.mjs` | `TestClaudeLaunchArgumentsInstructionsAndCompaction`、`TestRunnerCountsTheCLIsOwnCompaction` | 启动参数、`--append-system-prompt-file`（按 `--help` 探测）与私有文件、CLI 自压缩 |
| `fake-claude-signed-out.mjs` | `TestClaudeSignInFailureIsTyped` | 登录过期 → `LOCAL_AGENT_SIGNIN`（故障切换读为 authentication），登录后恢复 |
| `godbot-child-tree.mjs` | `TestClaudeForceCloseEndsTheWholeTree` | 进程组内外的孙进程都被结束，只结束本会话的进程树 |
| `fake-codex.mjs` | `TestCodexSteerInterruptAndTools`、`TestCodexQuestionsAndLateAnswers`、`TestCodexApprovalsAndThreadPolicy`、SEM-APR-009、`TestCodexShellReceiptsAndSelfCompaction`、`TestCodexResumeAndFallback`、`TestCodexSharedProcessAndRelease`、`TestCodexHistoryFromThreadRead`、`TestCodexProcessExit`、SEM-INBOX-005、`TestRunnerStallAndTimeout` | 按 `expectedTurnId` 引导、拒绝引导、中断确认、提问、迟到的审批、预设对应的 `approvalPolicy`、自家 MCP 征询自动接受、用量与上下文、`thread/resume` 与回退新线程、共享进程与 `thread/unsubscribe`、`thread/read` 读历史、回合超时 |
| `fake-acp.mjs` | `TestACPCancelAndPermission`、`TestACPToolsUsageAndThoughts`、`TestACPTeamToolCalls`、`TestACPResumeModesAndCustomAgents`、`TestACPAgentThatExits`、SEM-APR-008、SEM-APR-010、`TestRunnerStallAndTimeout` | `session/cancel`、`session/request_permission`、工具合并与退出码、Devin 用量口径、图片块、`/compact`、自家 MCP 调用（四种 CLI 标记方式）自动允许、`session/load`、预设 → 模式（含 Antigravity 自己的模式与按目录进程）、自定义定义、登录要求、停滞检测、权限收紧 |
| `fake-local-startup.mjs` | `TestJSONRPCStartupIsSharedAndRetried` | Codex 与 ACP 并发打开共用一次握手；握手被拒后可重试 |
| `echo-argv-env.mjs` | `TestMinimalEnvironmentAndPrivateHome` | 最小环境、私有 HOME 与 `CLAUDE_CONFIG_DIR`/`CODEX_HOME`、宿主密钥不外泄、参数原样传递 |
| `fake-claude-login.mjs`、`fake-codex-login.mjs`、`fake-gemini-login.mjs` | `TestClaudeSignInOnPipes`、`TestCodexDeviceSignIn`、`TestTerminalSignIn` | 管道登录：BROWSER 截获链接、粘贴代码或回调地址、设备码、失败文案脱敏、凭据文件检查 |

`recorded/` 是录下的协议样本，`windows-shims/` 是 Windows 专用，Go 版只支持 Unix，二者不是可运行的 CLI。

## 2. 包结构

| 层 | 文件 | 职责 |
|---|---|---|
| 协议引擎 | `claude.go`（`claude_turns.go`、`claude_tasks.go`）、`codex.go`、`acp.go`、`jsonrpc.go` | Claude Code stream-json（每个会话一个进程）；Codex app-server JSON-RPC 与 ACP（一个进程多路复用线程/会话）。各自保留原生审批协议 |
| 会话 | `session.go`、`events.go` | 一个 CLI 会话，一次一个回合：开始、引导、中断、应答请求、关闭；事件归一化为回合事件，结束原因用 `turns.EndReason` |
| 运行器 | `runner.go`、`replay.go` | 每个 Godbot 会话一个活会话：已读标记与回放、预设先答、空闲回收、停滞与超时、权限收紧、后台任务与 CLI 自发回复 |
| 外围 | `definitions.go`、`env.go`、`process.go`、`history.go`、`signin.go`、`clock.go` | 24 个内置定义（22 个 ACP）与自定义、最小环境与私有 HOME、进程组、执行历史、管道登录、可注入时钟 |
| 接入（G3） | `executor.go`、`mcp.go`、`models.go`、`terminal.go`（`pty_*.go`） | 回合执行者与故障切换的流、回环团队 MCP、模型目录与模型选项、登录用伪终端 |

从 LoopForge（`d458451`）借鉴的是进程组清理与停滞/超时（`process.go`、`runner.go`）、按账号的私有 HOME（`env.go`）和
Codex/ACP 客户端的结构；代码按 Godbot 的 JS 行为重写，文件头写明来源，`THIRD_PARTY_NOTICES` 与 `licenses/LoopForge-MIT.txt`
已补。审批没有沿用 LoopForge 的“跳过权限再用钩子拉回”，而是保留各 CLI 的原生协议。

## 3. 事件与回合结束

`Event.Type`：`session`（原生会话 id）、`accepted`、`started`、`text`/`thought`（增量）、`tool`（开始、更新、结果，含输入、
输出、退出码）、`request`（权限或提问）、`usage`、`context`、`compaction`、`tasks`、`background`（CLI 自发回合的输出，
不属于任何提示）、`done`、`delivery-error`、`disconnected`。

`done` 带 `End *turns.EndReason`，按 turns.md §2.3 的归一化表设计：

| CLI 的结束 | `End` |
|---|---|
| 正常结束 | `completed` |
| 调用方以 `cause` 中断后 CLI 确认停止 | `aborted`，`reason = cause` |
| CLI 自己中断、Godbot 关闭会话 | `error`，`LOCAL_AGENT_INTERRUPTED`（关闭时的文案与 `legacyNativeClose` 一致） |
| 宿主重启（`Runner.Shutdown(recover=true)`） | `error`，`INTERRUPTED`（`restartInterrupted` 为真） |
| 失败 | `error`，码为 `LOCAL_AGENT_MISSING/EXIT/SIGNIN/QUOTA/ERROR/MODEL`、`CONTEXT_WINDOW_EXCEEDED` 或停滞/超时的 `TIMEOUT`，`turns.FailoverTrigger` 可直接分类 |

团队工具令牌和 `gbturn_` 回合键在事件离开会话前替换为 `[redacted]`。

## 4. 审批

- Claude Code：`--permission-prompt-tool stdio`，`can_use_tool` 控制请求；`AskUserQuestion` 变成提问。自家团队工具用
  `--allowedTools mcp__godbot` 免审批。
- Codex：`approvalPolicy` 随预设，danger-full-access 为 `never`，其余为 `on-request`（SEM-APR-009）；命令、文件变更审批
  与 `requestUserInput` 变成请求；`godbot` 服务器的 `mcp_tool_call` 征询自动接受，其他服务器的征询拒绝。
- ACP：`session/request_permission`；调用 Godbot 自家服务器时（`providerIdentifier`、`_meta` 的权限规则、`mcp__godbot__`
  等名称前缀）直接选一次性允许。
- 运行器先按预设答：danger-full-access 选一次性允许，read-only 拒绝会改动的操作；其余作为 `request` 事件交给引擎做审批卡片。
  `Runner.Approve` 只有在审批工具返回 `{"decision":"allow"}` 时选一次性允许，其他文本、错误或拒绝都拒绝；用户消息
  （`Steer`）不会解答审批（SEM-APR-008）。等人回答的请求不计入停滞。

## 5. 会话

- **恢复**：`--resume`、`thread/resume`、`session/load`。Codex 线程或 ACP 会话已不存在时新开；Claude 恢复失败（无此会话）时
  运行器丢弃原 id，新开会话重跑一次。新会话都回放：最近 12 条或约 24 KB，最新一条和交接说明完整保留，旧消息截到 2000 字；
  ACP 新会话在回放开头带团队指令。之后只发已读标记（`Record.Handed`）之后的增量。指令变化时 Codex 用
  `thread/inject_items`，其余在输入前加“Updated team instructions”。
- **记录**：`OnRecord` 每次变化时给出 `Record{Route, NativeID, Handed, Cwd, Model, PromptHash}`，由宿主持久化；读提示前就死掉的
  Claude 会把 `Handed` 回滚。
- **空闲回收**：无回合 10 分钟后关闭进程，原生会话保留，下一回合恢复；进程里还有后台任务或未显示的自发回复时延到最多 2 小时
  无输出。时钟可注入（`RunnerConfig.Clock`）。
- **停滞与超时**：Go 宿主在无进展时使用十分钟的 `RunnerConfig.Stall`。正在运行的工具与待答审批暂停计时。
  触发时关闭会话，回合以 `TIMEOUT` 失败。`TurnTimeout` 可限制整个回合，宿主默认关闭。
  具体行为和各路由验收见 [Agent reply lifecycle](agent-reply-lifecycle.md)。
- **权限收紧**：以 danger-full-access 运行的会话在预设改窄时关闭，运行中的回合以“会话权限已收紧，请在新的权限下重新运行。”
  结束（SEM-APR-010）；模型或预设变化时，空闲会话下一回合重开并恢复。
- **ACP 一次一个提示**：回合中的新输入排队，当前提示结束后作为同一回合的下一个提示发出。Codex 拒绝引导时返回
  `ErrSteerRefused`，输入未送达，由调用方放到之后的回合（SEM-INBOX-005）。

## 6. 进程与环境

进程以 `Setpgid` 起在自己的进程组；停止时先 SIGTERM 再 SIGKILL，并用 `ps`（只读 pid、ppid、pgid、启动时间）跟踪换了进程组的
后代，确认整棵树退出。环境只保留 HOME、USER、LOGNAME、SHELL、TERM、TMPDIR、TZ、LANG、LANGUAGE、`LC_*`，PATH 换成宿主 PATH 加
常见安装目录，再叠加定义自带的变量和宿主的启动配置；账号的私有 HOME（0700）优先，Claude 另设 `CLAUDE_CONFIG_DIR`、Codex 另设
`CODEX_HOME`。

## 7. 执行历史

Claude Code 读账号配置目录下与工作目录对应的那一个转录文件（不跨项目搜索、不跟随符号链接）；Codex 用 `thread/read` 读绑定的线程，
核对 cwd，只读不订阅；Antigravity 1.5.13 从会话库按 ACP 工具 id 读通用工具的结果（`ReadAntigravityToolResult`）。

## 8. 语义用例

`go test -v -run TestSemantics ./internal/cli` 经 `semspec.Run` 跑归属本包的 8 条，全部实现：

| 用例 | 状态 |
|---|---|
| SEM-INBOX-005 Codex 原生回合引导 | 通过 |
| SEM-SUB-006 后台任务读取与停止 | 通过 |
| SEM-APR-008 本机 CLI 审批桥接 | 通过 |
| SEM-APR-009 Codex 线程审批策略 | 通过 |
| SEM-APR-010 权限收紧关闭原生会话 | 通过 |
| SEM-RES-012 原生后台回合保留记录 | 通过（G3）：执行者在回合引擎里，后台回合运行时 `inflight` 有记录，结束或停止后没有，重启切断时保留（`engine_test.go`） |
| SEM-SUB-007 本机 CLI 自发回复单独成回合 | 通过（G3）：CLI 自己开的回合以 role=background 的回合显示，不向 CLI 发提示；停止后 CLI 的话不再显示 |
| SEM-CMP-018 本机 CLI 自己压缩 | 通过（G3）：CLI 在回合内自压缩、结束时低于检查线，不换段，`partBase` 移到 CLI 留下的位置，记诊断 |

`GODBOT_SEM_PENDING=1 go test ./internal/cli` 通过。

## 9. 接入宿主（G3）

`cli.Executor`（`executor.go`）是 CLI Bot 的 `turns.Executor`，宿主的 `routedExecutor` 按会话的 Bot 路由分派给它或 Agent 循环。一步就是
CLI 回合的一段：CLI 的文字和思考经 `agent.Executor.ExternalStep` 写成 assistant/message（请求头、流记录、实时帧与模型 Bot 相同）；CLI
经回环服务器（`mcp.go` 的 `TeamServer`，每会话一个，`127.0.0.1` 随机端口加 Bearer 令牌）调用团队工具，或请求一个预设不能答的权限
（`approve_agent_action`），这一步就以这次调用结束，Godbot 用会话的工具集跑它（审批卡片照常），结果交回 CLI，下一步接着读 CLI。下一步
认领的引导输入经 `Runner.Steer` 送进 CLI 的回合；CLI 的回合已结束时，在它结束后作为下一回合发出。停止的步骤会停掉 CLI 的回合并撤回
等待中的调用。故障切换到本机 CLI 时，`Executor.Stream` 把模型请求交给 CLI，提示词改写为只有 Bot 身份。

其余接线（模型目录、运行中切换、登录与伪终端、执行历史、原生记录回读、设置页的账号）在宿主，见 [g3-e2e-map.md](g3-e2e-map.md)。

## 10. 还没做

ACP 的 stdio MCP 桥已做（P4.5）：`bridge.go` 是 `godbot mcp --bridge`，宿主经 `ExecutorConfig.StdioBridge` 填进 `MCP.StdioCommand`，见 [commands.md](commands.md)。

- 用真实 CLI 跑 L-CLAUDE、L-CODEX（需要本机已登录的 Claude Code 与 Codex，由用户运行；所需的 MCP 连接器已在 P6 接上，见 [connectors.md](connectors.md)）。
- Codex 只读工作区的 MCP 隔离校验、接管原生会话
  （终端与对话切换）、Codex `/review` 与 `/compact` 命令。
- Claude Code 与 ACP 的模型目录（只问 Codex 的 `model/list`；其他 CLI 只列“CLI default”和 Bot 正在用的模型）。

## 11. 运行

```sh
go test -race -count=1 ./internal/cli                   # 全部夹具，约 10 秒
go test -v -run TestSemantics ./internal/cli            # 8 条语义用例
GODBOT_SEM_PENDING=1 go test -run TestSemantics ./internal/cli   # 待办用例失败而非跳过（现在没有待办）
```
