# 子代理与后台作业语义（subagents）

引用约定见 [README.md](README.md)。

覆盖：dsh 子代理（`subagent` / `fork` 工具）、dsh 后台作业（bash `run_in_background`、`job_*` 工具）、本机 CLI 的后台任务，
以及 Godbot 的 `backgroundWork`、`backgroundTasksOf`、`background-output`、`background-stop` 和子代理在工作树里的结算。

> 说明：dsh 0.2.2-rc.5 中**没有** `agent.backgroundWork` / `backgroundTasksOf` 这样的 API；它们是 Godbot 的函数（`core/turns.js:350-375`）。
> dsh 的作业工具叫 `job_output` / `job_list` / `job_kill`，没有 “background-output / background stop” 工具；后两者是 Godbot 团队通道端点。

## 1. dsh 子代理 [dsh]

### 1.1 启动

- 工具名可配置，默认 `subagent`（spawn 提供方）与 `fork`（fork 提供方）（`dsh/dsh-tool-subagent/src/index.ts:84`、`162`、`208`；`dsh/dsh-subagent-spawn-in-process/src/index.ts:29`；`dsh/dsh-subagent-fork-in-process/src/index.ts:35`）。
- 参数：`description`（必填，3–5 词，用于展示）、`prompt`（必填）、`name`（可选，小写字母开头、≤32、兄弟间唯一，`lead` 保留给根；缺省 `agent-1`、`agent-2`…）、`cwd`、`agent_preset`、`provider/model/reasoning_effort`（`dsh/dsh-tool-subagent/src/index.ts:218-259`）。
- **模型工具总是后台运行**：调用 `subagents.startActivation({delivery:'parent'})`，子代理收件箱接受首条消息后立即返回 `{kind:'activation', name}`（渲染为 “started subagent <name>”）（`dsh/dsh-tool-subagent/src/index.ts:261-271`、`326-334`；`dsh/dsh-subagent/src/manager.ts:300-306`）。
- spawn 从空上下文开始；fork 以父会话截至最后一个 `turn/end` 的日志为种子，进行中的回合不含（`dsh/dsh-subagent-fork-in-process/src/index.ts:46-53`、`72-78`）。
- 子会话：新 UUID；头部 `parentSession`、`origin:'subagent'`、`delegationDepth`、`cwd`、`agentPreset`（`dsh/dsh-subagent/src/child-agent.ts:142-153`）。首条消息为 prompt + 固定说明，以 followup 进入（`dsh/dsh-subagent/src/manager.ts:406-411`；`continuation-messages.ts:83-96`）。
- 父会话日志写 `subagent/catalog`（Godbot 用 `data.childId`、`data.label`，`core/turns.js:1070-1075`；dsh 定义见 `dsh/dsh-subagent/src/catalog.ts:52`、`135`）。
- 限制：深度默认 1（`dsh/dsh-subagent/src/index.ts:189-197`），超出抛 `SubagentDepthError`（`child-agent.ts:49-55`）；整棵树并发 `maxActiveSubagents` 默认 8，超出 `ACTIVATION_LIMIT_REACHED`（`dsh/dsh-subagent/src/index.ts:187-197`；`activation.ts:15-35`）。

### 1.2 生命周期事件（cordis 事件，不是会话事件）

- `subagent/start {runId, provider, parentSessionId, id, local}`：子代理常驻、收件箱监听就绪后发出；每个常驻周期一次，冷恢复会得到新 `runId`（`dsh/dsh-subagent/src/manager.ts:881`、`915-936`；`types.ts:95-109`）。分发按树根作用域，`this` 携带委派父 Agent（Godbot 用 `carrierKeyOf(this)` 取父会话，`core/turns.js:1622-1624`）。
- 结算：子代理 idle 且两张收件箱都空 → flush 会话并释放 Agent（冷）（`manager.ts:970-1036`）。之后 `send_message` 会从持久化恢复它。
- `subagent/end`：资源释放、父通知已发之后、result promise 兑现之前发出；载荷 = RunInfo + `stopReason` + 可选 `lastAssistantMessage`（`manager.ts:1102-1114`；`types.ts:115-124`）。
- `stopReason` 由子会话日志推导：max-tokens → `max-tokens`；aborted/interrupted → `aborted`；error → `error`；blocked → `refusal`；completed 或无回合 → `completed`（但排队工作被取消未运行则 `aborted`）（`dsh/dsh-subagent/src/lifecycle.ts:81-107`；`dsh/dsh-agent/src/consumed-work.ts:69-109`）。

### 1.3 结果如何回到父会话

结果**不是工具结果**，而是一条注入父会话收件箱的消息（`createSettlementMessage`，`dsh/dsh-subagent/src/continuation-messages.ts:141-176`）：

- `source = {kind:'subagent-settled', form:'notice', summary, stopReason, senderSessionId: childId}`。
- 正文首行如 “Background subagent X finished and will do no further work unless you send it more.”；其他原因首行为 `was stopped` / `ran out of room` / `declined` / `failed` / `ended abnormally (…)`；然后 “Its closing message:” + 子代理最后文本，或 “It left no closing message.”（`continuation-messages.ts:106-129`）。
- 投递（`dsh/dsh-subagent/src/manager.ts:1119-1135`）：目标是直接创建者。父不存在、fiber 不活跃或不在同一棵树 → **静默丢弃**；父所在树正在拆除 → `inject`（不唤醒）；父 idle → followup（开新回合）；父 running → steer（并入当前回合下一步）。
- 子代理中途用 `send_message` 给父发的消息 source 为 `agent-message`。

### 1.4 取消

- 父回合取消**不会**传给已接受的子代理（dsh-subagent 无对应监听；推断自代码缺失）。
- 显式中断 `interrupt(childId, cause)`：本地子代理 `cancel({kind:'parent'|'user'}, {keepInbox:true})`（`dsh/dsh-subagent/src/manager.ts:194-233`）。
- 中间层父会话消失，其子代理继续运行，通知被丢弃。

## 2. dsh 后台作业 [dsh]

- bash `run_in_background:true` 立即返回 `{kind:'background', jobId, cwd}`；前台调用超时会“升级”为 `{kind:'promoted'}` 继续运行；前台被中止则杀掉作业（`dsh/dsh-tool-bash/src/index.ts:318-370`、`522-548`）。
- 作业 ID `<kind>-<16 hex>`；状态 `running | stopping | completed | killed | failed`；每个 owner 最多 10 个运行中（`JOB_LIMIT_REACHED`）（`dsh/dsh-jobs-local/src/index.ts:33-34`、`230-243`；`dsh/dsh-tool-jobs/src/index.ts:84-88`）。日志事件 `job/registered`、`job/settled`（`dsh/dsh-jobs/src/types.ts:53-66`）——Godbot 的 steer 模块读这两个事件（`core/steer.js:248-259`）。
- 工具：`job_output{job_id, wait?, timeout_ms?}`（默认等 30 s，上限 10 min，读出增量）、`job_list`、`job_kill{job_id, reason?}`（`dsh/dsh-tool-jobs/src/index.ts:432-612`）。
- **完成通知**是收件箱消息 `source {kind:'tool-jobs', form:'notice', summary}`：输出 ≤ 2048 字节则内联，否则提示用 `job_output` 读（`dsh/dsh-tool-jobs/src/index.ts:153-182`、`380-394`）。默认 `wakeup`：owner idle → followup（开新回合），否则 inject（`index.ts:398-410`）。被 `job_kill`、被等待释放、或拆除导致的结算不通知（`index.ts:358-371`、`424-428`）。
- Agent 释放时取消其作业（cause=teardown）并等待结算（`dsh/dsh-jobs-local/src/index.ts:651-725`）。作业注册表是进程内的，**重启不恢复**（`dsh/dsh-jobs/src/index.ts:6-8`）。
- 回合**从不等待**子代理或作业结束（`dsh/dsh-tool-subagent/src/index.ts:376`；`dsh/dsh-tool-jobs/src/index.ts:319`）。

## 3. Godbot 的子代理跟踪 [Godbot]

### 3.1 运行中子代理表（`core/turns.js:263-381`）

- `subagentsByParent: parentSessionId → Map<childId, {childId, label?, since}>`，`subagentParent: childId → parentSessionId`。进程内，不持久化。
- **登记**（`noteSubagentStart`，`core/turns.js:302-315`）：父会话必须是 Bot Session 或群自身会话，子代理未被停止。label 优先级：给定 label → 已有 label → 父会话最近一个 `subagent` 调用参数中的 `description/label/prompt/task`（压空白、截 120）。群成员会话登记时通知等待者“开始干活”。
  - 来源一：父会话日志 `subagent/catalog`（`core/turns.js:1070-1075`）。
  - 来源二：`subagent/start` 事件（`core/turns.js:1020-1030`），父 = 已知映射 → 子 Agent 头部 `parentSession` → 有运行中 `subagent` 调用的会话；重新开始时清除该子代理的“已发失败行”标记。
  - 来源三：热重载时从 running 的 Agent 头部接管（`core/turns.js:420-443`）。
- **注销**（`noteSubagentEnd`，`core/turns.js:320-332`）：从表中删除，label 暂存到 `endedSubagentLabels`（最多 100）——因为 settled 通知可能先于 `subagent/end` 到达。触发点：`subagent/end`（`core/turns.js:1031-1043`）与父会话收到 `subagent-settled` 消息（`core/turns.js:1161-1164`）。`agent-message` 不注销（子代理仍在工作）。
- `hasSubagents(id)`、`subagentDoingOf(id)`（最新一个，`{since, tool:'subagent', note: label≤120}`）用于活动视图（`core/turns.js:344`、`377-381`、`712-717`、`757-764`、`824-828`）。

### 3.2 `backgroundWork` / `backgroundTasksOf`（`core/turns.js:346-375`）

- `backgroundWork(id)` = 有运行中子代理，或本机 CLI 报告有后台工作（`rt.localAgentBackground`）。含义：该会话没有运行中回合，但仍有回复会到来。群轮次投递时把它视为忙（`core/groups.js:764`）。
- `backgroundTasksOf(id)`：本机 CLI 的后台任务（带 `command`、`output`、`stop` 能力位）+ 子代理（`{id: childId, kind:'agent', title: label≤200, since}`），按 `since` 升序；CLI 读取失败只告警（`core/turns.js:357-364`）。团队状态 `work.background[sessionId]` 为每个 Bot 私聊的当前分段与后台分段列出任务（`core/channel.js:236-271`）。客户端展示规则见 `team/background-tasks.js:8-46`（种类标签 shell / monitor / agent / workflow / mcp / remote / teammate / task）。
- `background-output {sessionId, taskId}`：任务仍在列表且 `output===true` → `rt.localAgentTaskOutput`，返回 `{output, totalBytes, truncated}`；否则 `bot/stale` “That background task has ended”（`core/turns.js:367-370`；`core/channel.js:494-498`）。
- `background-stop {sessionId, taskId}`：任务仍在列表且 `stop===true` → `rt.localAgentStopTask`，true 才算成功，否则 `bot/stale`（`core/turns.js:372-375`；`core/channel.js:500-504`）。CLI 会自己告诉模型。
- **dsh 子代理与 dsh bash 后台作业不提供 output/stop 能力位**；它们在 `backgroundTasksOf` 里只作为展示（子代理），或根本不出现（dsh bash 作业）。**歧义**：dsh 作业不出现在后台任务列表中，但 `rt.runningJobs` 会列出（`core/steer.js:38-45`），只用于群视图“声称在工作”的判断。

### 3.3 子代理与工作树（`core/turns.js:1616-1641`）

子代理的一次运行（run，而不是子代理本身）是一项子工作：

- `subagent/start`：父会话是 Bot 私聊、本回合有 work 且本 Bot 拥有它、事件带 `id` 与 `runId` → `openWork(runId, {from: self, parent: work, name:'subagent', child: childId})`（`core/turns.js:1623-1630`）。父工作因此“等待”这次运行。
- `subagent/end`：`settleSubWork(runId ?? id, subEndText(info), id)`（`core/turns.js:1633-1636`）。`subEndText`：无文本 → “subagent ended (reason) without a closing message.”；completed → 原文；其他 → “subagent ended (reason) before it finished. What it had written:\n…”（`core/turns.js:147-152`）。`settleSubWork` 找不到工作（等待已被放弃）→ 作为迟到回复投给原等待者（`core/handoffs.js:162-186`）。
- 父会话读到 `subagent-settled` 通知：按子代理 ID 找最早一个已结算未读的运行（否则仍在进行的运行），标记已读，按 turns.md §5.3 第 6 步认领 / 加入 later（`core/turns.js:1284-1303`；`subWorkRun`，`core/handoffs.js:146-158`）。
- `tools/result`：工具名 ∈ {`subagent`, `subagent_fork`} 且结果 `value.subagentId` 为字符串 → 用 “subagent <description>” 命名子工作（`core/turns.js:1637-1641`；`core/handoffs.js:188-194`）。**歧义**：dsh 0.2.2-rc.5 的子代理工具返回 `{kind:'activation', name}`（`dsh/dsh-tool-subagent/src/index.ts:334`），fork 工具默认名为 `fork`，这段代码在当前 dsh 上不会命中，子工作名保持 `subagent`。Go 版 SHOULD 用自己的工具结果字段实现同样的命名，并登记差异。

### 3.4 停止子代理（`stopSubagents`，`core/turns.js:383-412`）

1. 子代理集合 = 表中记录 + 所有头部 `parentSession === sid` 且 `origin === 'subagent'` 的 Agent（fork 出来的用户会话也写 parentSession，但 origin 不同，不算）。为空 → false。
2. 删除表记录，父会话加入 `stoppedSubagentParents`；每个子代理加入 `stoppedSubagents`（两个集合各最多 200，FIFO，`core/turns.js:284-288`）；`subagents.interrupt(childId, {kind:'user', parentSessionId})`（异常忽略），再对子 Agent `cancel({kind:'user'})`。
3. 从父收件箱两张列表中移除 `subagent-settled` 通知和来自已停子代理的消息。
4. 之后（§3.5）迟到通知仍会被压制。

调用方：`stopChat`、`stopRoomTurn`、`releaseBot`（`core/turns.js:450`、`476`、`668`）。

### 3.5 迟到通知压制（#701）

- 父会话收件箱插入 settled 通知或来自已停子代理的消息 → 移除（`core/turns.js:1338-1344`）。
- 若仍以 `user/message` 写进了父会话（已开回合）：`suppressedSubagent=true`，以 `godbot/stopped` 取消该回合；回合结束时只调用 `finishFailoverTurn(switched)`，不回复、不发群（`core/turns.js:1165-1168`、`1425-1428`）。
- 用户或 relay 消息到达父会话 → 清除父会话的“已停”标记（`core/turns.js:1178-1180`）。

### 3.6 群里的子代理失败行（#973）

群成员会话的子代理以非 completed 结束（父会话与子代理都未被停止）→ 群里发一条“后台帮手失败”行，含原因、label、结束文本；同一子代理只发一次（`noteSubagentFailure`，`core/turns.js:336-342`、`1036-1041`）。若 `subagent/end` 丢失（热重载），settled 通知摘要能推出原因时同样发（`noticeStopReason`，`core/turns.js:157-168`、`1172-1177`）。子代理结束后结算群目标（`core/turns.js:1042`、`1163`）。

## 4. 本机 CLI 的后台任务与自发回复 [Godbot]

- 本机 CLI（Claude Code 等）在一个模型请求内部自己跑工具，dsh 看不到 `tool/call`；适配器逐个上报，计为本回合工具、显示为工作（`noteNativeTool`，`core/turns.js:555-585`）。
- CLI 的后台任务结束、CLI 自己说话时：`deliverBackground` 以 `role:'background'` 开一个新回合，正文 `BACKGROUND_NOTE`（`core/constants.js:47-50`），带上留下工作的那个回合的来源；该消息只用于开回合，不会送到 CLI（`core/delivery.js:228-248`）。会话忙则排在后面。
- 群成员会话的回合（包括后台作业或新分段开启的回合）说的话都发到群里（`speaksInGroup`，`core/turns.js:637-640`）。

## 5. 歧义与风险

1. 子代理工具结果字段不匹配（§3.3）。
2. 父回合取消不传给子代理（§1.4），Godbot 只在 Stop 时显式中断；Go 版自带子代理 MUST 同样“取消父回合不连带子代理”，否则与 Stop 语义不同。
3. dsh 作业重启不恢复，`job/registered` 无对应 `job/settled` 的残留无人修复（§2）。
4. 子代理运行表不持久化，重启后只能靠 settled 通知恢复失败行；`subagent/start` 的父会话回退规则（找“有运行中 subagent 调用的会话”）在多个会话同时委派时可能认错（`core/turns.js:1023-1025`）。
