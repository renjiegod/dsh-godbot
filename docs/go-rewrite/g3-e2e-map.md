# G3：本机 CLI Bot 在 Go 宿主上运行

门槛 G3（实施方案 P3）：Claude Code、Codex、Antigravity 等本机 CLI 作为一等回合执行者接入可写 Go 宿主。协议层在 `internal/cli`
（[cli.md](cli.md)），本文说明它怎么接进宿主、冻结 e2e 用例在 Go 上跑到哪里，以及还剩什么。

## 1. 宿主里的接线

| 部分 | 位置 | 说明 |
|---|---|---|
| 回合执行者 | `internal/cli/executor.go`（`cli.Executor`）、`internal/host/localwire.go`（`routedExecutor`） | 引擎的执行者按会话分派：Bot 的模型是 `local-…/…` 的会话交给 `cli.Executor`，其余交给 Agent 循环。CLI 的回合是这个 Godbot 回合的若干步：CLI 的文字和思考流进步的 assistant/message（经 `agent.Executor.ExternalStep`，与模型 Bot 共用请求头、流记录、实时帧和工具批），CLI 经回环服务器调用的团队工具或它请求的权限结束当前步，Godbot 跑完这次调用（含审批卡片），下一步把结果交还 CLI |
| 回环团队 MCP | `internal/cli/mcp.go`（`TeamServer`） | 每个 CLI 会话一个：`127.0.0.1` 随机端口、每会话 Bearer 令牌、Streamable HTTP；`tools/list` 列出会话工具集里的团队工具和 `approve_agent_action`（schema 先展平），`tools/call` 以 SSE 回答，等结果时每 20 秒发进度通知 |
| 审批 | `approve_agent_action`（`internal/tools`）、`cli.Runner.Approve` | 预设能答的由运行器直接答（完全访问允许、只读拒绝改动）；其余成为 `approve_agent_action` 调用，走审批卡片；只有 `{"decision":"allow"}` 选 CLI 的一次性允许 |
| 恢复 | `localAgents.saveRecord` → `state.localAgents.sessions[会话]` | 原生会话绑定按 JS 的字段名保存（`route`、`cliSessionId`、`handedId`、`cwd`、`model`、`promptHash`）。下一回合用 `--resume`、`thread/resume`、`session/load` 恢复，失败时运行器新开会话并回放最近 12 条或 24 KB；宿主重启时运行中的回合以 disposed 结束，恢复后的续跑经原生恢复送达 CLI |
| 模型目录与推理强度 | `internal/cli/models.go`、`internal/host/local.go` | 首次需要时问 CLI（Codex `model/list` 加 `config/read`），写进 `state.localAgents.models`，读路径据此给出模型、推理强度和选项（Codex 服务等级即“速度”）。`update-bot` 校验 `modelOptions`（不提供的值 “… is not available”），每回合按 Bot 的选择给 CLI（`serviceTier`，无选择时为 `null`） |
| 运行中切换 | `cli.Runner.Start`（`retune`） | 模型变了：Claude Code 发 `set_model`、Codex 发 `thread/settings/update`，会话不重开；其他 CLI 重开并恢复。推理强度：Codex、ACP 每回合带上，Claude Code 用 `apply_flag_settings` 的 `effortLevel` |
| 登录 | `internal/host/signin.go`、`internal/cli/terminal.go`（PTY） | `local-agent-login-*` 端点：管道登录（Claude Code 浏览器链接与粘贴代码、Codex 设备码）和终端登录（伪终端，页面读写与调整大小）。CLI 自己的检查确认后解除该 CLI 上 Bot 的登录阻塞（`UnblockBots{LocalSignedIn}`），被挡住的问候重新发出，登录失败的那条消息由宿主接着回答。登录检查先读输出（JSON `loggedIn`、常见措辞），再看退出码 |
| 执行历史 | `internal/host/history.go`、`internal/host/nativehistory.go` | CLI 回合的事件（输入、文字、团队工具调用）和 CLI 自己的工具调用写进 `history.db` 的 `execution_turns`/`execution_events`，`turn-process`、`chat-tool` 和聊天的内联工具从这里读。执行历史没有的回合，从 CLI 自己的记录（Claude Code 转录文件、Codex `thread/read`）里找开始时间相近、最后一段文字相同的唯一回合 |
| 原生终端 | `internal/host/terminals.go`、`internal/host/board_terminal.go`、`internal/cli/native_terminal.go`、`screen.go`、`folder_trust.go` | dsh 的 `godbot/terminalStatus`、`terminalOpen`、`terminalRead`、`terminalWrite`、`terminalResize`、`terminalClose` 与 `godbot/dispatch` 的 `terminal.history`（bot-terminals.js、terminal-service.js、terminal-launch.js、terminal-lease.js、terminal-history.js）。每个 Bot 私聊一个终端，打开时取得该聊天的租约：只有 Bot 当前私聊、路由是 Claude Code / Codex / Antigravity、有原生会话（UUID 与绝对目录）、权限为 workspace-write 或 danger-full-access、聊天空闲（没有回合、排队、审批、提问、切换，CLI 没有自己的回合）、工作目录与原生会话一致时才能接管；接管时关掉该聊天的 CLI 进程（诊断记 `terminal-handoff`），记 `terminalSessionId`，再以 `--resume`/`resume`/`--conversation` 恢复同一原生会话，加模型、推理强度和预设对应的模式。租约期间该聊天的回合停在 PreStep（`routedExecutor.PreStep` → `waitForChat`），回合照常算“运行中”，页面据此显示“打开终端并交还”；终端关闭或程序退出即交还，等着的回合接着跑。重开同一聊天复用原终端（`reused`），读回 1 MiB 窗口内的输出（每次至多 64 KiB，等至多 5 s）。Claude Code 的“信任此文件夹”提示由宿主读屏幕（小型 VT 屏幕：打印与延迟换行、光标、擦除、滚动）后按下方向键再回车，规则同 claude-folder-trust.js；用户自己输入后不再代答。从工作项“在原生终端继续”打开时先核对工作项（`terminalWork`），首次输入把它转为 running（`startTerminal`），交还后回到 waiting 等 Bot 的报告（`endTerminal`）。终端的聊天在实时状态的 `nativeTerminals` 里。`terminal.history`：Claude Code、Codex 先读 CLI 自己的记录，否则读该聊天的消息。插件方法在 DSH 壳调用的路径 `/api/godbot/<方法>` 上也可用（`internal/httpapi`），Web 壳的传输层走这些路径 |
| 后台回复 | `cli.Executor`（`Background`）、`localAgents.background` | CLI 自己开的回合（后台任务结束、Monitor 触发）开一个 role=background 回合显示，不向 CLI 发提示；用户停止后 CLI 的话不再显示 |
| 故障切换到 CLI | `localModels`、`cli.Executor.Stream` | 模型 Bot 的故障切换选中本机 CLI 路由时，模型请求交给 CLI。CLI 读的提示词改写为本机 Agent 的版本：只取 Bot 身份（`agent.BotPrompt`），不发 Godbot 模型循环的系统提示词（JS `localAgentPresentation`） |
| 上下文 | `agent.Config.LocalContext`、`custodian.checkLocal` | 回合结束后，CLI 自己压缩过且仍低于检查线：不换段，`partBase` 移到 CLI 留下的位置，诊断 “The agent CLI condensed the conversation on its own; it goes on in the same part” |
| 设置页 | `internal/host/accounts.go`、`internal/host/custom_agents.go`、`internal/team/local_usage.go` | `godbot/dispatch` 的 `provider-accounts`、`provider-account-check`、`provider-usage`、`automation.setup.view`：本机账号（每个可登录 CLI 一个）。自定义 ACP Agent 的 `local-agent-add`、`-update`、`-remove`：存进 `state.localAgents.custom`（`id` 为 `agent-<毫秒的 36 进制>`，路由 `local-acp-<id>`，改名改命令不换 id），命令先经 `cli.ValidateCustom`，裸程序名找不到时拒绝（“No program named … was found”）；宿主的查找（模型目录、`create-bot` 的模型校验）和 CLI 运行器（`RunnerConfig.CustomFor`）读当下的列表，Bot 可以在自定义 Agent 上运行。`local-agent-usage`（仅资料所有者）：用量页列出每个内置 CLI（找到即 installed）和自定义 Agent，从账本与其后提交的事件（`meterGroups`）统计 `local-…` 路由的调用：今天、近 7 天、本月（UTC）与最近 7 个 UTC 日；页面不再列出的路由记为 archived；带 `botId` 时只算该 Bot 自己的调用，并给出它当前所用的 Agent。沙箱账号属 P6 |
| 页面 | `web/src/shell/SessionView.js`、`Composer.js` | 失败回合在 Bot 私聊里画修复卡片（共享的 `FailureCell`：本机登录、密钥、重试），后续回合出现后卡片收起。单个工具调用直接展开，两个以上才折叠成计数（tool-call-groups.js）。输入框里打完整的 `@名字` 标为引用（`data-composer-text-ref`），从 @ 菜单选的 Bot 成为标签（`data-composer-chip`），发送时都是 `@名字`；发送按钮的名字同 DSH（“发送消息”），P4.1 套件的 E9 据此通过 |
| 收件箱与 CLI 回合 | `internal/turns/native.go`、`internal/host/localinbox.go`、`cli.Runner.SteerTarget`/`SteerNative` | P4.1 收件箱与 CLI 回合的接缝（core/inbox.js、adapter.js）。CLI 回合的模型请求也经收件箱过滤（`turns.Step.External`）：Claude Code、ACP 在首个内容时 accepted；Codex 在 `turn/start` 前存原生绑定（路由、线程、目录），输入末尾带 `[Godbot message ID: …]`，Codex 给出回合 id 时 accepted。Bot 的请求（`steer`）在 Codex 原生回合运行时以 `turn/steer` 送进同一回合并 accepted，明确拒绝时回到队列，回执丢失时 `ENGINE_RECEIPT_UNKNOWN` 待查。重启后的复核用 `thread/read` 按标记找原生回合（completed 即回复，interrupted 且可续跑时以 `resume/<id>/<token>` 续跑同一线程）。投递前检查推理强度是否仍在 CLI 列出的范围（`UNSUPPORTED_REASONING_EFFORT`，重试时重读目录）。Codex app-server 先收 SIGTERM 再关输入（codex.js close） |
| 委派进度与工具详情 | `turns.Engine.Delegated`、`TraceNativeTool`，`internal/host/live.go`，`internal/team/session.go` | `work.delegated`（core/turns.js delegatedWorkView）：私人请求的回合、工具数、CLI 自己正在跑的工具、`work_progress` 写下的里程碑。接收方聊天里触发消息的事件行带 `delegatedTools`，Web 壳在其下画“查看工具详情”。`work_progress` 记录私人请求的进度（看板工作项属后续步骤） |
| 回合中的聊天 | `cli/activity.go`、`host.LiveAttempt`、`team.withLiveAttempt` | CLI 的每条消息是独立文本块，CLI 自己的工具在推理块里留活动行（`▸ Shell · cat · 调用\ttool="id"`），聊天据此把工具放在两段文字之间；回合未结束时 `chat` 读到当前步已说的内容（`live`），Web 壳的流式气泡只显示其后的部分。用户在私人请求回合中引导后，旧宿主隐藏的跟进回合在打开聊天时恢复（`restoreUserTurnVisibility`） |

测试接缝：`GODBOT_TEST=1` 时宿主的 `FAKE_*` 变量传给 CLI 进程（冻结用例的假 CLI 从这里取控制目录），真实 CLI 仍只拿最小环境。

## 2. 冻结用例（`node scripts/e2e.mjs --host go --suite g3`）

G3 套件 `test/e2e/go-g3.mjs` 原样运行冻结文件；单独 `--case` 也跑冻结文件。`--suite g2` 仍跑 G2 部分（`test/e2e/go-g2.mjs`）。

| 用例 | 结果 | 停在哪里（如未通过） |
|---|---|---|
| AGENT-MODEL-OPTIONS | 通过 | — |
| LOCAL-SIGNIN | 通过（Claude Code 卡片与设置页登录、Codex 设备码、Gemini 页面终端） | — |
| BOT-RESTART-RESUME | 通过（模型路由，冻结文件本身）；CLI 路由由 `TestG3CLIRestartResume` 覆盖 | — |
| E1 | 见集成分支 | 连接器部分（P6，[connectors.md](connectors.md)）通过：`connector-add`、`offFor` 的成员看不到工具、DSH/Claude/Codex 三个成员各读一次、`connector.tools` 回执与抽屉“最近调用成功”、终端按钮与改名。停在 `E1.mjs:59` → `E1.mjs:152`：Codex 经 `message_bot` 委派，`exchange`（P4 收件箱） |
| DELEGATED-TOOL-DETAILS | 通过（Web；Android 部分需 `GODBOT_ANDROID_E2E`） | — |
| BOT-DELIVERY-INBOX | 通过 | — |
| BOT-USER-FOLLOWUP | 通过（Web；Android 部分需 `GODBOT_ANDROID_E2E`） | — |

冻结用例读 JS 宿主的 `<home>/godbot/web/team-workspace/state.json`（BOT-USER-FOLLOWUP 重建旧宿主的标记）：Go 宿主驱动
（`test/e2e/go-host.mjs`）在宿主停止后把 `team_fields` 写成这个文件，用例停机时改过的字段在下次启动前写回。

## 3. Go 入口

```sh
GODBOT_SEM_PENDING=1 go test ./internal/cli                      # 8 条语义用例，含 SEM-RES-012、SEM-SUB-007、SEM-CMP-018
go test -race -run 'TestExecutor|TestRunnerRetunes' -v ./internal/cli
go test -race -run TestG3CLIRestartResume -v ./internal/app      # CLI 路由的 SIGKILL 重启续跑
go test -run TestTurnProcessFromTheCLIsOwnRecord -v ./internal/team
node scripts/e2e.mjs --host go --suite g3 --jobs 4
```

## 4. 还没做

ACP 的 stdio MCP 桥（`godbot mcp --bridge`）已在 P4.5 接上，见 [commands.md](commands.md) §2。


- 真实 CLI 冒烟 L-CLAUDE、L-CODEX（需要本机已登录的 Claude Code 与 Codex，由用户运行）：
  `node scripts/e2e.mjs --case L-CLAUDE` 与 `node scripts/e2e.mjs --case L-CODEX`（JS 宿主的 live 用例）；Go 宿主上用
  `go test -race -run 'TestExecutor|TestG3' ./internal/cli ./internal/app` 加真实 CLI 尚无入口。
- `work_progress` 先写工作项（P4.3），也记录私人请求的进度（G3 收口）；两者都没接收时更新派工的进度，与 core/tasks.js 相同。
- 执行策略（`executionPolicies`）在 Go 宿主上还没有接入工具调用，原生引导的策略比较只读规则本身。
- Codex `/review` 与 `/compact` 命令、沙箱账号（P6）。接管原生会话已接上（§1 原生终端），冻结用例 E2 整条通过；还没做的部分：
  沙箱账号路由的终端（`sandboxTerminal`，P6）、自定义 Agent 启动参数的核对（Go 宿主只用找到的 CLI 本身启动）、终端调整大小后
  旧游标的屏幕重建（读者落在窗口外时从窗口开头重放原始字节，不发序列化屏幕）、重启时把仍开着终端的工作项标为中断
  （work-board-lifecycle.js recover）、看板派发与评论运行遇到终端持有的聊天时跳过（work-board-runs.js、work-board-discussion.js）。
  SANDBOX-ACCOUNT-SWITCH 停在 `SANDBOX-ACCOUNT-SWITCH.mjs:43` 的 `sandbox-settings-set`（沙箱账号，P6）。
- 自定义 Agent 的增删改与 `local-agent-usage` 已接上（§1 设置页）。冻结用例 E13 停在 `E13.mjs:90`（添加账号的提示打开沙箱设置页，
  P6）；`node scripts/e2e.mjs --host go --case E13-AGENTS` 跑 E13 不涉及沙箱账号的部分（`test/e2e/go/E13-AGENTS.mjs`：提供商列表、
  OpenCode 与“刷新”发现新装的 CLI、自定义 Agent 的增删改与用量页、新建 Bot 选择器），已通过。`local-agent-usage` 的
  `refreshHistory` 不扫描旧日志（`historyScanning` 恒为 false），账号只有本机一个（`attribution: host`）。
- 记忆以运行时上下文送给 CLI：P4.2 已做（`internal/host/contexts.go`，`godbot-memory` 随回合第一条输入附上；分组上下文进 CLI 的说明），见 [p4-2.md](p4-2.md)。
- 上下文过检查线后 CLI 部分的换段决策（steward 对 CLI 部分的判定）未移植：CLI 自己压缩。
