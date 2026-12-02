# P4.3：工作看板与工作流在 Go 宿主上运行

实施方案 P4 第 3 项。可写 Go 宿主（`godbot serve --writable`）运行工作看板与工作流，数据仍在 JS 用的表里
（`godbot.db` 的 `records` 与 `board_*`，格式不变），对照的 JS 源码是 `src/host/work-board*.js`、
`bot-task-workspace.js`、`team.js`、`workflows.js`、`team-templates.js` 与 `src/team/` 下的同名模块。

## 1. 结构

| 部分 | 位置 | 说明 |
|---|---|---|
| 读路径 | `internal/team/board.go`、`board_discussion.go` | P1 的只读实现照旧服务 `board-view`、`board-item`、`board-runs`、`board-discussion`、文件与交付物。可写宿主经 `team.BoardLive` 补上只有运行中团队知道的部分：动作、待回答的问题与审批、能否停止或重试某次运行、讨论的 `activeRuns`，`readOnly` 为 `false` |
| 索引 | `internal/host/board.go`、`board_sources.go` | `board_dirty` 队列（触发器由迁移建好）与群任务、运行卡片的投影；每次读前先追平（`warm`），一万条历史的冷启动在首次读时分批完成 |
| 卡片动作 | `board.go`、`board_planning.go` | `board-action`：新建（含来源消息去重 `origin_key`）、编辑、归档、派工（草稿变为任务卡片或等待前置项）、验收、退回、重试、转交、完成、重开、撤回，`configure`（状态、属性、视图）与 `bulk`；请求 ID 与指纹防重 |
| 派工 | `board_tasks.go` | `TeamActions` 与 `BotTaskWorkspace`：任务、派工消息、每 Bot 一次一个的投递；派工进入卡片自己的会话（`board_comment_routes`），回合的回复即报告；`work_submit` 的证据优先 |
| 工作项生命周期 | `board_lifecycle.go` | `work` 卡片的状态机；步前绑定输入（`PreStep`）、回合事件开始与结束；`work_open`、`work_link`、`work_context`、`work_progress`、`work_submit`；委派（`message_bot` 的 `work_intent`）的子卡片与跟进会话 |
| 讨论 | `board_discussion.go` | 评论、回复、附件版本、表态、解决、批注；评论唤醒的 Bot 运行（排队、并入当前运行、停止后重跑），回复写在评论下；Bot 的活动评论 |
| 自动化运行 | `board_automation.go` | `schedule.Runs`：例程、Webhook、GitHub 事件源与 `/runs` 的派工（`assignRun`）、工作流运行（`startWorkflowSnapshot`）与 `inspectRun`；派工、`automationRuns` 与触发者回执同一事务提交，派工回合用运行记下的来源 |
| 运行 | `board_runs.go` | 运行列表的实时状态，`run-stop` 精确停止某次回合或撤下排队输入，`run-retry` |
| 工作流 | `board_workflows.go` | 图校验（并行、all/any 汇合、包含/不包含条件、成环检测）、`workflow.list`、`workflow.save`、`workflow.run`；`Runtime.RunWorkflow` 是调度器（P4.4）按固定版本启动运行的入口 |
| 团队模板 | `board_templates.go` | `team-workspace.templateExport`、`templatePreview`、`templateImport`、`templatePlans`；计划保持暂停草稿，启用属调度器 |
| 接线 | `board_wire.go`、`localwire.go`、`toolset.go`、`workspace.go` | 引擎事件经串行队列进入看板；`turns.WorkObserver`（派工与评论运行的工作关闭或丢弃）、`turns.WorkTracker`（委派与跟进）；`godbot/dispatch` 的 `team-workspace.management`、`task.*`、`workflow.*` |

锁的顺序：引擎锁 → 看板锁 → 团队状态锁 → 数据库写事务。看板持锁时从不调用引擎，引擎的事件经队列异步到达，
对投递、取消等引擎操作在看板锁外进行。

## 2. 冻结用例（`node scripts/e2e.mjs --host go --suite p4-3`）

`test/e2e/go-p43.mjs` 登记，原样运行冻结文件。WORK-BOARD-SCALE 的 `seedHistory` 直接写 JS 的
`godbot.sqlite3`，Go 驱动把这个路径链接到 `godbot.db`（同一套表）。

| 用例 | 结果 | 停在哪里 |
|---|---|---|
| WORK-BOARD-SCALE | 通过（G4 要求） | — |
| WORK-BOARD-LIFECYCLE | 通过 | — |
| WORK-BOARD-DISCUSSION | 通过 | — |
| WORK-BOARD-MANAGEMENT | 通过 | — |
| WORK-BOARD-COMMENT-CONTROLS | 通过 | — |
| E16 | 通过（含团队模板往返） | — |
| WORK-BOARD | 群聊部分（`:214` 起）已通过：群聊视图按 DSH 外壳的群会话绘制（用户消息 `.bt-umsg`，成员消息带工具数 `.bt-group-work`，点开成员工作面板），群行记录产生它的回合 `work`。整条在 6 次运行中通过 2 次 | 其余 4 次停在 `WORK-BOARD.mjs:286`（看板详情在 360 px 深色下 `scrollWidth` 超出），原因未查明 |
| WORK-BOARD-TOOL-DETAILS | 未通过 | `DELEGATED-TOOL-DETAILS.mjs:49`：看板评论运行已开出会话，停在 `work.delegated` 实时视图（Go 宿主恒为空，与 G3 的 DELEGATED-TOOL-DETAILS 同一处） |
| E2 | 未通过 | `tickets.mjs:84` `connector-add`：MCP 连接器（P6） |
| WORK-BOARD-COMPARE | 未登记 | 需要 `--previous` 的 JS 正式包作对照，Go 驱动不接受 |
| BOT-FAILOVER-SECTIONS（P4.1 套件） | 未通过 | ROOM-BACKUP 与其后的 `work_open`、`work_submit`、`board-view` 已通过；停在 `:275`：本机 Claude Code Bot 登录过期（`LOCAL_AGENT_SIGNIN`）后没有切到备用模型 Agent |

## 3. 还没做

- 群任务卡片（`room`）的 `note`、`cancel` 与整队 CI 运行卡片（`run`）的验收、停止与重试：答 `bot/unavailable`（整队 CI 运行未实现，群任务由 `group_task` 建，Go 尚无此工具）。
- 目标（`syncGoal`，P4.2）、预算等待（P4 第 6 项）、原生终端接管（`startTerminal`）、故障切换转交（`transferForFailover`）
  与旧收件箱回填没有移植；工作项提示词段（`work_context` 之外的运行时上下文）未注入。
- 后台工作认领的定时清理（`sweep`）未移植：重启时仍在跑的工作项等待续跑，续跑回合开始时回到运行中。
