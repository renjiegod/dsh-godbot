# Godbot 回合语义规格（P0.5）

本目录把 Godbot 0.2.71 在 dsh 之上实现的回合、收件箱、引导、子代理、中断、压缩与换段、审批语义写成规格，
供 Go 重写（`GO_REWRITE_IMPLEMENTATION_PLAN.md` 的 P2「回合引擎」「内置 Agent 循环」「工具与审批」）逐条实现和测试。
读者不需要再读 JS 源码；但每条规范性陈述都带源码出处，便于核对。

## 基线

- Godbot：`29dc3dd`（Release Godbot 0.2.71）。
- dsh：0.2.2-rc.5（MIT）。Godbot 的 `package.json:47` 声明 `dsh >=0.2.2-rc.2 <0.2.3-0`。worktree 的 `node_modules`
  只含部分 dsh 包；agent loop、压缩、子代理、作业、审批的完整源码取自全局安装的 dsh 0.2.2-rc.5。
- 许可证结论不在本目录，见 `contracts/dsh-license.md`。

## 引用约定

| 写法 | 实际路径 |
|---|---|
| `core/X.js:N` | `src/host/team-runtime/core/X.js` 第 N 行 |
| `rt/X.js:N` | `src/host/team-runtime/X.js` |
| `shared/X.js:N` | `src/host/team-runtime/shared/X.js` |
| `host/X.js:N` | `src/host/X.js` |
| `client/X.js:N` | `src/client/team-ui/X.js` |
| `team/X.js:N` | `src/team/X.js` |
| `dsh/<pkg>/src/<file>:N` | dsh 0.2.2-rc.5 的 `@deepseek-ai/<pkg>/src/<file>` |

行号以基线提交为准。`a:N-M` 表示一段。

## 规范用语

- **MUST / MUST NOT**：Go 版必须照做，否则可观察行为（推送事件、会话日志、送达结果、模型请求）与 JS 版不一致。
- **SHOULD**：建议照做；偏离需在对齐台账登记原因。
- **[dsh]**：描述 dsh 的行为。Go 版不再依赖 dsh，但要在自己的 Agent 运行时里重现这些行为（Godbot 的逻辑建立在它们之上）。
- **[Godbot]**：Godbot 插件自己的行为。
- **歧义**：源码行为不明确或看起来是缺陷的地方。Go 版先按「现状行为」实现，并在对齐台账跟踪；不要擅自“修正”。

## 文件

| 文件 | 内容 |
|---|---|
| [turns.md](turns.md) | 回合生命周期；输入入口（queue / steer / inject、`sessionController.prompt`）；排序与合并；取消与中断；回合结束路由（回复谁、重试、补投）；故障切换（含 §8.3 五类触发）；工作（handoff）树；请求去重；重启恢复；§13 Go 回合引擎要自己承担的部分 |
| [inbox.md](inbox.md) | Bot 间直接消息的持久收件箱（`state.botInbox`）；引导与排队的选择；忙碌处理；群聊轮次与成员会话的投递 |
| [subagents.md](subagents.md) | dsh 子代理与后台作业；`backgroundWork` / `backgroundTasksOf`；完成通知如何回到父会话 |
| [approvals.md](approvals.md) | 审批请求 → 卡片 → 回答；权限预设；取消与重启；本机 CLI（Claude Code / Codex / ACP）的原生审批桥接 |
| [compaction.md](compaction.md) | dsh 压缩引擎；Godbot 接管 Bot 会话的压缩：管家（steward）决定原地检查点或换段；交接包；会话 ID 规则 |
| [session-log.md](session-log.md) | 会话日志写路径与投影：事件编号、surface 标记与替换、模型视图与对话视图、未知事件、被打断回合的补齐（P2 准备补写） |
| [test-cases.md](test-cases.md) | 编号用例清单 `SEM-*`，每条含前置、动作、预期、出处、现有测试覆盖 |

## 模块安装顺序（MUST 保持）

dsh 的事件监听按注册顺序执行（带 `{ prepend: true }` 的排到前面）。Godbot 的模块按 `rt/runtime.js:79` 的
`MODULES` 顺序安装：`… permissions, governance, turns, failover, steer, handoffs, requests, delivery, inbox, …, tools, …, groups, …, approvals, resume, memory, parts, botGoals, …`。
由此产生的依赖（Go 版若改成显式管线，MUST 保持同样的先后）：

1. `governance` 的 `session/event` 监听是 prepend（`core/governance.js:147`），在 `turns` 之前记录回合来源。
2. `turns` 先于 `resume` 处理同一事件：`resume` 读取 `rt.live.get(id).info` 作为触发源（`core/resume.js:383-384`、`core/resume.js:400-401`）。
3. `resume` 安装在 `delivery` 之后，并**包裹** `rt.deliver`（`core/resume.js:289-312`），所以所有投递先写 `inflight.json` 再送达。
4. `failover` 的 `llm/stream` 是 prepend（`core/failover.js:182-188`）；`parts` 的 `agent/pre-step` 与两个 `agent/request-error` 都是 prepend（`core/parts.js:1508`、`1664`、`1679`）；
   `approvals` 的 `approval/request` 是 prepend（`core/approvals.js:27`、`99`），要先于 dsh 自带的回答方。

## Godbot 订阅的 dsh 事件

### A. `session/event`（会话日志每追加一条事件触发一次；共 22 个常驻监听点，另有 1 个按需注册）

| # | 监听点 | 关心的事件类型 | Godbot 做什么 |
|---|---|---|---|
| 1 | `core/turns.js:1058` | `subagent/catalog`、`tool/call`、`tool/ptc-dispatch-start`、`tool/ptc-dispatch`、`tool/result`、`turn/start`、`user/message`、`agent/inbox/spliced`、`assistant/message`、`turn/end` | 回合跟踪的核心：活动状态、触发源认领、joined/later、群聊排队、回合结束路由（见 turns.md §5–§7） |
| 2 | `core/resume.js:370` | `user/message`、`turn/start`、`turn/end` | 维护 `inflight.json`：投递被读到即清除、运行中回合记录、问题卡回答（见 turns.md §11） |
| 3 | `core/inbox.js:662` | `model/selection`、`turn/end` | 模型切换唤醒收件箱；回合结束时推进收件箱行状态（见 inbox.md §4） |
| 4 | `core/steer.js:228` | `step/start`、`assistant/message`、`step/end`、`turn/start`、`turn/end`、`job/registered`、`job/settled`、`tool/call`（`job_kill`）、`agent/inbox/spliced` | 私聊引导的“立即切断”：跟踪阶段，必要时取消模型调用或把前台 shell 转后台（见 turns.md §4.4） |
| 5 | `core/failover.js:151` | `turn/start`、`user/message` | 为有故障切换策略的回合建记录，收集任务输入（见 turns.md §8） |
| 6 | `core/governance.js:131`（prepend） | `turn/start`、`user/message`、`turn/end` | 维护回合来源（origin），供执行策略与审批使用（见 approvals.md §5） |
| 7 | `core/parts.js:2196` | 任意 | 维护会话列表的末条预览 |
| 8 | `core/parts.js:2267` | 「对话」类事件 | 标记一个分段是否有人说过话（决定新会话是否复用） |
| 9 | `core/parts.js:2357` | 首条提示 | 从第一条用户提示生成分段标题 |
| 10 | `core/feed.js:91` | `assistant/message`、`assistant/attempt`、`turn/end`、`tool/call`、`tool/result` | SSE 推送 `message` 与时间线变更（契约见 `contracts/feed-events.json`） |
| 11 | `core/mobile.js:252` | `tool/call`、`tool/result`、`user/message`、`assistant/message` | 手机通知 |
| 12 | `core/changes.js:13` | `turn/start`、`turn/end` 等 | 记录每个回合的工作区变更 |
| 13 | `core/bot-goals.js:364` | `user/message`、`turn/end` | Bot 目标的单次尝试结算 |
| 14 | `core/tools.js:1413` | `goal/change` | dsh 原生 goal 进入 active 时阻止（Godbot 用自己的目标） |
| 15 | `core/im/index.js:1431` | `turn/start`、`user/message` | IM 会话的来源路由 |
| 16 | `core/computer/index.js:935` | `turn/end` | 结束本回合的电脑操作租约 |
| 17 | `rt/execution-history.js:703` | 全部 | 执行历史库（回合过程、工具详情、重启状态） |
| 18 | `rt/local-agents.js:885` | `permission/preset`、`sandbox/mode`、`approval/policy` | 原生 CLI 会话权限被收紧时关闭其进程（见 approvals.md §6.4） |
| 19 | `rt/connector-tools.js:229` | 全部 | 连接器工具目录 |
| 20 | `host/usage-policy.js:172` | `request/header`、`request/context`、`llm/retry-started`、`assistant/message`、`assistant/attempt` 等 | 用量与预算计量 |
| 21 | `host/work-board-lifecycle.js:192`（prepend） | 全部 | 工作看板生命周期观察 |
| 22 | `host/full-team-runs.js:238` | `turn/end` 等 | 团队运行与看板讨论；非重启中断的回合结束时结算 |
| (23) | `rt/terminal-lease.js:141` | `permission/preset`、`sandbox/mode`、`approval/policy` | 仅在终端租约存在期间注册；权限变化时撤销租约 |

### B. 其他 dsh 钩子与事件

| 事件 | 监听点 | Godbot 做什么 |
|---|---|---|
| `agent/inbox/inserted` | `core/resume.js:332` | 把用户/定时/问题回答类输入记入 `inflight.json` 的 `inputs`（turns.md §11.2） |
| `agent/inbox/claimed` | `core/inbox.js:647`；`core/resume.js:340` | 收件箱行记下被哪个回合认领；`inflight` 的 queued 记下 `claimed` |
| `agent/inbox/discarded` | `core/resume.js:348`；`host/work-board-lifecycle.js:196`；`host/full-team-runs.js:235` | 被丢弃的投递从 `inflight` 清除；看板与讨论标记 stopped |
| `agent/status` | `core/inbox.js:655`；`core/parts.js:1811`；`core/feed.js:87`；`core/images.js:209`；`core/learning.js:422`；`core/memory-review.js:379` | 变 idle 时：收件箱复核、上下文检查（换段/检查点）、推送、记忆与学习的空闲任务 |
| `agent/pre-step`（waterfall） | `core/parts.js:1508`（prepend）；`core/memory.js:914`；`core/time-context.js:19`；`core/bot-goals.js:328`；`rt/local-agents.js:881`（prepend）；`host/bot-budget.js:43`（prepend）；`host/work-board-lifecycle.js:187`；`core/browser/mount.js:79` | 换段与硬线检查（compaction.md §4）；记忆/时间上下文注入；预算拦截；终端租约等待 |
| `agent/request-error`（waterfall） | `core/parts.js:1664`、`core/parts.js:1679`（均 prepend） | `IMAGE_OFFLOAD_REQUIRED` 救援换段；`CONTEXT_WINDOW_EXCEEDED` 溢出换段（compaction.md §5） |
| `agent/created` | `core/parts.js:379`；`core/tools.js:1305`；`core/capabilities.js:507`；`core/agent-commands.js:232`；`core/computer/index.js:337`；`core/models.js:461` | 接管压缩引擎；挂团队工具、能力、命令 |
| `agent/disposed` | `core/agent-commands.js:233`；`core/computer/index.js:345`；`rt/connector-tools.js:233`；`host/usage-policy.js:222` | 清理 |
| `agent/assistant-stream` | `core/feed.js:104` | 流式推送 |
| `llm/stream`（waterfall） | `core/failover.js:182`（prepend）；`core/inbox.js:583`；`core/parts.js:1821`；`core/groups.js:2034`；`core/memory.js:100`；`core/images.js:195`；`core/secrets.js:760`；`core/tools.js:1372`；`core/usage.js:635`；`rt/connector-tools.js:225`；`rt/sandbox-privacy.js:129` | 故障切换改路由；收件箱过滤过期投递并确认送达；交接包固定回执；群聊自身会话合成 `group_relay` 调用；密钥脱敏；计量 |
| `tools/execute`（waterfall） | `core/governance.js:200`（prepend）；`core/tools.js:550`；`core/secrets.js:748`；`core/computer/index.js:871`；`rt/browser-viewer.js:366`（prepend）；`rt/privacy.js:311`；`host/full-team-runs.js:227` | 执行策略 deny/ask（approvals.md §5）；密钥占位符；隐私 |
| `tools/pre-execute` | `core/computer/index.js:773` | 电脑操作前检查 |
| `tools/result` | `core/turns.js:1637` | 子代理工具结果命名子工作（subagents.md §3.3，含歧义） |
| `tools/change`、`commands/change` | `core/tools.js:1293`；`core/computer/index.js:355`；`core/agent-commands.js:234` | 工具/命令集合刷新 |
| `system-prompt/assemble` | `core/parts.js:1589`（prepend）；`core/tools.js:1148`、`1323`；`core/computer/index.js:293`；`rt/local-agents.js:903` | 工作目录失效修正；团队工具段落；本机 CLI 的提示词裁剪 |
| `subagent/start` | `core/turns.js:1020`；`core/turns.js:1623` | 记录父会话的运行中子代理；为子代理运行开子工作 |
| `subagent/end` | `core/turns.js:1031`；`core/turns.js:1633`；`host/full-team-runs.js:220` | 移除运行中记录；群聊里非 completed 发失败行；结算子工作 |
| `approval/request`（waterfall） | `core/approvals.js:27`（prepend） | 审批卡片与竞答（approvals.md §3） |
| `user-questions/request` | `core/computer/index.js:722` | 电脑操作的问题卡 |
| `api-session/added`、`api-session/activity` | `core/channel.js:89-90` | 会话摘要与活动时间 |
| `workspace/session-stop`、`workspace/session-activity` | `core/parts.js:1805-1806` | dsh 侧归档当前 Bot 分段时立刻反归档 |

Godbot 还**替换**了 `ctx.sessionController.prompt`（`core/turns.js:1652-1687`），只为把被拒原因写入诊断并附到错误上，不改变语义。
