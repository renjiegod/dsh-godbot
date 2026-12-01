# 回合语义（turns）

引用约定与规范用语见 [README.md](README.md)。本文件覆盖：回合生命周期、输入入口、排序与合并、取消与中断、
回合结束路由（回复谁、重试、补投）、Godbot 级重试、故障切换、工作（handoff）树、请求去重、重启恢复。
Bot 间直接消息的持久收件箱单独见 [inbox.md](inbox.md)；换段见 [compaction.md](compaction.md)。

## 1. 术语

| 术语 | 含义 |
|---|---|
| Session / 会话 | dsh 的事件溯源会话，每个 Bot 私聊分段、每个群聊成员会话、每个群聊自身会话各是一个 |
| Bot Session | `rt.isBotSession(id)` 为真：Bot 私聊的当前分段（`rt.chatOwners`）或群聊成员会话（`rt.groupOwners`） |
| 群聊自身会话 | `rt.roomOf(id)` 为真；从不调用模型，`llm/stream` 被合成为 `group_relay` 调用（`core/groups.js:2030-2060`） |
| 分段（part） | 一个 Bot 对话里的一个 Session；换段后旧分段归档（compaction.md） |
| live entry | Godbot 进程内每个会话的回合跟踪记录 `live.get(id)`（`core/turns.js:252-253`），不持久化 |
| 触发源（trigger / `info`） | 本回合在回答的那条消息的 `source`（`entry.info`） |
| relay 源 | `source.kind === 'bot'`（`SOURCE_KIND`，`core/constants.js:42`）的消息，由 `rt.relayMessage` 生成（`core/delivery.js:108-153`） |
| exchangeId | 一次 Bot 间交换的 ID；回复用 `replyTo` 指向请求的 exchangeId |
| work | 工作树中的一项（`state.works`），见 §9 |

### 1.1 消息来源（`source.kind`）

| kind | 产生者 | 说明 |
|---|---|---|
| `user` | dsh `sessionController.prompt`（`dsh/dsh-api-session-controller/src/index.ts:485-490`） | 带 `rpcId`（= requestId）、可选 `principal`、`clientTimeZone` |
| `retry` | dsh 空内容续跑（`dsh/dsh-api-session-controller/src/continuation.ts:9-49`） | 内容为空的 `user/message` |
| `bot` | Godbot `relayMessage` | 字段见 §1.2 |
| `user-question-reply` | Godbot 问题卡回答（`core/channel.js:1153-1171`）、dsh timed ask 回答 | `REPLY_KIND`（`core/constants.js:57`） |
| `schedule` | 定时任务 | |
| `session-reference` | 引用其他会话的快照 | `REFERENCE_KIND`（`core/constants.js:60`） |
| `subagent-settled`、`agent-message` | dsh 子代理（`dsh/dsh-subagent/src/continuation-messages.ts:15-51`） | 见 subagents.md |
| `tool-jobs` | dsh 后台作业完成通知；Godbot 的引导转后台通知沿用（`core/steer.js:91-96`） | Godbot 路由忽略它 |
| `compact-checkpoint` | dsh 压缩检查点 | 见 compaction.md |
| `runtime-context`、`working-directory` | dsh 运行时上下文 | 不是输入 |

### 1.2 relay 源字段（`core/delivery.js:116-141`）

`kind:'bot'`、`form:'relay'`、`role`、`exchangeId`、`senderName`，以及按需出现（MUST 省略 undefined 字段，`core/delivery.js:115`）：
`inboxAttempt`、`work`、`boardInline`、`workIntent`、`senderSessionId`（发送方 Bot ID）、`senderPart`、`replyTo`、`roomId`、
`audience:'user'`、`deferred`、`resumed`、`resumeOf`、`restartOfTurn`、`joined`、`retried`、`askedBy`、`senderRoomId`、`abandoned`、
`title`（仅 role=request），`godbotInitiator`（来源，`core/delivery.js:142-144`）。消息正文第一行是由 `headerFor` 生成的方括号头
（`core/delivery.js:20-43`），之后是正文，再附 image / file 块（`core/delivery.js:146-150`）。

`role` 取值与含义：`request`（要回复的请求）、`reply`、`stopped`（被停止后的通知，同样要回复）、`room`（群聊轮次召唤）、
`report`（群聊回帖给发帖 Bot）、`post`（成员在群里发帖）、`kickoff`、`goal`、`handoff`（换段交接包）、`resume`（重启续跑）、
`retry`（工具调用写成文字时的重试）、`continue`（故障修复后继续）、`update`（资料更新）、`secret`、`background`（本机 CLI 自发回复，`core/delivery.js:238-248`）。

## 2. dsh 回合模型 [dsh]

### 2.1 状态

- Agent 对外状态只有 `idle | running`（`dsh/dsh-agent/src/runtime-types.ts:129-136`）。内部阶段为 `idle | maintenance | running`，
  `maintenance` 对外报告为 `idle`（`dsh/dsh-agent-loop/src/agent.ts:53-61`、`157-159`）。
- `agent/status` 只在可见状态变化时发出（`dsh/dsh-agent-loop/src/agent.ts:162-169`）。连续多个回合之间**不会**回到 idle
  （`dsh/dsh-agent-loop/src/agent.ts:433-438`）。Go 版 MUST 保持这一点：Godbot 的“回合结束检查”挂在 idle 上（compaction.md §4.1、inbox.md §4）。
- `runMaintenance(job)` 只能在 idle 时调用，否则同步抛错（`dsh/dsh-agent-loop/src/agent.ts:204-205`）；维护期间到达的唤醒被锁存，结束后重放（`dsh/dsh-agent-loop/src/agent.ts:221`、`236-245`）。

### 2.2 一个回合的事件顺序（`dsh/dsh-agent-loop/src/agent.ts:333-439`）

1. `turn/start {turn}`，`turn = lastTurn + 1`，从 1 开始（`agent.ts:340-342`）。
2. 认领：`inbox.claim()` 先取走 next-step 全部，再取 next-turn **一条**；追加 `agent/inbox/spliced`（无 `outcome`），每条消息发 `agent/inbox/claimed {message, turn}`（`dsh/dsh-agent-loop/src/inbox.ts:106-112`）。空则不写事件。
3. 解析工具、装配系统提示、运行 `agent/pre-step` waterfall（`agent.ts:298-312`）。返回 `{kind:'reject'}` → `turn/end {kind:'blocked'}`，无 step（`agent.ts:354-356`）；首步零消息 → `turn/end {kind:'completed'}`，无 step（`agent.ts:362-365`）。
4. `step/start {turn, step}`（`agent.ts:367`），step 每回合从 1 起。
5. 步内：首次尝试为每条认领消息追加一条 `user/message`（`agent.ts:469-483`）；`request/header`、可选 `request/context`；模型流；结束为 `assistant/message {…, interrupted?}` 或 `assistant/attempt`（`agent.ts:580-589`）；每个工具调用 `tool/call` 与 `tool/result`，结果按模型顺序提交（`dsh/dsh-tools/src/batch.ts:139-149`、`247-265`）。
6. `step/end` 总在 finally 里追加（`agent.ts:392-395`）。
7. 若本步结束了回合（completed / max-tokens）且 next-step 为空，运行 `agent/turn-stopping`，再查一次，仍空则结束（`agent.ts:401-405`）；否则下一步以 `'next-step'` 认领（`agent.ts:406`）。
8. `turn/end {turn, reason}` 总在 finally 里追加（`agent.ts:425-432`）。
9. 收件箱仍有待处理则同一驱动开下一回合，否则退出（`agent.ts:433-438`）。

**没有最大步数限制**（dsh 0.2.2-rc.5 中未找到 maxSteps）；唯一的循环参数是 `maxParallelToolCalls`，默认 10（`dsh/dsh-agent-loop/src/constants.ts:6`）。

### 2.3 `turn/end.reason`（`dsh/dsh-session/src/types.ts:206-238`）

| `kind` | 字段 | 何时 |
|---|---|---|
| `completed` | — | 正常结束 |
| `aborted` | `reason: {kind:'user'} \| {kind:'parent'} \| {kind:'hook', reason} \| {kind:'disposed'}` | 取消（`dsh/dsh-session/src/types.ts:194-198`） |
| `blocked` | — | pre-step 拒绝 |
| `error` | `error: {message, code, status?, providerRetryAfterMs?, requestId?, offloadImages?}`（`dsh/dsh-llm/src/types.ts:48-66`） | 失败；非 LlmError 的异常编码为 `UNKNOWN`（`agent.ts:415-424`） |
| `max-tokens` | — | 任一步触顶即粘滞（`agent.ts:374-379`）；该步的工具调用**不执行**（`agent.ts:590-593`） |
| `interrupted` | — | 仅崩溃修复时合成（`dsh/dsh-agent-loop/src/index.ts:796-804`） |
| `forked` | — | fork 种子 |

Godbot 用 `turnOutcome`（`shared/turn-outcome.js:15-35`）把它归一化，Go 版 MUST 等价实现：

| reason | status | cause / code |
|---|---|---|
| aborted，cause ∈ {`user`, `godbot/stopped`, `ds-bot/stopped`} | `stopped` | cause |
| aborted，cause ∈ {`godbot/steer`, `ds-bot/steer`} | `interrupted` | `steered` |
| aborted，其他（`parent`、`disposed`、其他 hook） | `interrupted` | cause |
| interrupted | `interrupted` | `host-interrupted` |
| max-tokens | `interrupted` | `output-limit` |
| error / failed，code=`INTERRUPTED` | `interrupted` | `host-interrupted` |
| error / failed，code ∈ {`LOCAL_AGENT_INTERRUPTED`, `LOCAL_AGENT_EXIT`} | `interrupted` | `agent-interrupted` |
| error / failed，其他 | `failed` | code |
| completed | `completed` | — |

`restartInterrupted(reason)`（`shared/turn-outcome.js:5-7`）：`interrupted`，或 `aborted` 且 cause=`disposed`，或 error 且 code=`INTERRUPTED`。
`legacyNativeClose`（`shared/turn-outcome.js:9-11`）：error，code=`LOCAL_AGENT_INTERRUPTED`，且 message 为固定文案。
这两个判定决定“这个回合是被重启切断的、由恢复流程接管”，多处 MUST 一致使用。

### 2.4 错误与重试 [dsh]

- dsh 循环本身不重试。`dsh-llm-retry` 作为 `agent/request-error` 监听实现重试：仅对 `retryableCodes`、最多 `maxRetries` 次，等待前追加 `llm/retry`，等待后追加 `llm/retry-started`，计数在 `step/start` 与 `turn/end` 重置（`dsh/dsh-llm-retry/src/index.ts:128`、`160-249`）。
- `agent/request-error` 只能返回 `{kind:'retry'}` 或 `undefined`；retry 重做同一步但**不**重追加 user 消息（`dsh/dsh-agent-loop/src/agent.ts:548-569`）。它不能替换响应或失败。
- 流式中途抛出的异常跳过该钩子（`agent.ts:505-545`）。
- 错误结束后驱动停止，剩余输入等下一次唤醒（`agent.ts:274-286`）。**歧义**：dsh 未文档化，按现状实现。
- 空内容续跑：只在 `queue` 模式、idle、且上一回合以 `RATE_LIMIT/SERVER/TIMEOUT/TRANSPORT/EMPTY_RESPONSE/STREAM_CLOSED` 错误结束时允许，发一条 `source.kind:'retry'` 的空 followup（`dsh/dsh-api-session-controller/src/continuation.ts:9-49`、`commands.ts:324-338`）。

## 3. 输入入口

### 3.1 dsh 收件箱原语 [dsh]

| 方法 | 目标列表 | 是否唤醒 | 出处 |
|---|---|---|---|
| `followup(msg)` | next-turn | 是 | `dsh/dsh-agent-loop/src/agent.ts:180-182` |
| `steer(msg)` | next-step | 是 | `agent.ts:184-186` |
| `inject(msg)` | next-step | 否 | `agent.ts:188-190` |
| `send(msg, target, wakeup)` | 指定 | 指定 | `agent.ts:171-178` |
| `inbox.append/prepend/remove/replace/clear` | — | 否 | `dsh/dsh-agent-loop/src/inbox.ts:97-156`、`120`、`129` |

- 一条消息 ID 在两张列表里只能出现一次，重复插入抛错（`inbox.ts:42-47`、`207-213`）。
- 唤醒时若当前活动已被取消但驱动还没收尾，带唤醒的输入（包括 steer）被改投 next-turn（`agent.ts:171-178`），唤醒被锁存，驱动 idle 后重放（`agent.ts:241-244`）；取消原因为 `disposed` 时不锁存（`agent.ts:242`）。
- idle 时任何唤醒都会开一个回合，即使消息已被移除；该回合以 completed 结束且无 step（`agent.ts:227-231`、`362-365`）。
- 插入发 `agent/inbox/inserted`，公开删除（`splice/clear/replace/remove`）发 `agent/inbox/discarded` 并在 spliced 事件上标 `outcome:'canceled'`（`inbox.ts:172`、`214-229`）；认领不发 discarded（`inbox.ts:109-111`）。三类通知是即发即忘（`dsh/dsh-agent/src/dispatch.ts:120-137`），不是会话事件。

### 3.2 `sessionController.prompt` [dsh]

- 请求 `{requestId, sessionId, mode: 'queue'|'steer', content, clientTimeZone?}`，返回 `{accepted:true}`（`dsh/dsh-api-session-controller/src/types.ts:323-337`）。
  **没有 `followup` 模式**：`steer` 调 `agent.steer`，其他一律 `agent.followup`（`dsh/dsh-api-session-controller/src/commands.ts:373-374`）。
- **歧义**：客户端契约注释说 steer “interrupts the running one”（`dsh/dsh-api-session-controller/src/client/contract/session.ts:93`），实现并不中止，只在下一步边界被认领。Godbot 在私聊里自己补上了“立即切断”（§4.4）。
- 错误：空白内容 `gateway/bad-request`（`index.ts:470-472`）；准入失败 `session/agent-busy`（`commands.ts:330`、`382`）；非视觉模型带图 `session/attachment-invalid`（`commands.ts:349-359`）。
- **去重**：`hasPromptRequest` 扫描会话日志中 `agent/inbox/spliced.inserted` 与 `user/message` 的 `source.rpcId`（忽略 fork 继承的事件），重复则直接返回 `{accepted:true}`，不再入队，即使原消息已被认领或删除（`commands.ts:389-413`；在准入前与每个 await 点检查：`commands.ts:323`、`348`、`363`、`377`）。Go 版 MUST 以“会话内 requestId 已出现过”为幂等键。
- `updateQueue {sessionId, itemId, action: edit|remove|steer}`：`steer` 只允许 next-turn 项且 Agent running，否则 `session/steer-unavailable`；实现为先 remove 再 `agent.steer`（`commands.ts:447-519`，`492-513`）。
- `cancel {sessionId}` → `agent.cancel({kind:'user'}, {keepInbox:true})`，返回 `{accepted:true}`；未附着时 `session/not-found`（`commands.ts:526-540`）。

Godbot 替换 `prompt` 只为附加拒绝原因（`core/turns.js:1648-1687`）：对团队会话的失败 MUST 记诊断（`source:'prompt'`），并把清洗过的 `details.reason` 追加到错误 message 与 details 上，错误身份不变。

### 3.3 Godbot 的输入入口 [Godbot]

| 入口 | 行为 | 出处 |
|---|---|---|
| 团队通道 `send` | 文本+已暂存图片；`requestId` 仅当匹配 `^[A-Za-z0-9_-]{1,160}$` 才透传，否则生成 UUID；调用 `sendUser` | `core/channel.js:911-928` |
| `sendUser` | 解析目标（Bot ID → 当前私聊分段；群 ID → 群自身会话；旧分段 → 所属线程当前分段）；可选登记来源；`sessionController.prompt({mode:'queue'})`，30 s 超时 | `core/channel.js:1127-1149` |
| dsh 自带输入框 | 同样走 `prompt` queue | — |
| 客户端“回车引导” | 空输入框回车：对 next-turn 中每条 `source.kind==='user'` 的项依次 `updateQueue({kind:'steer'})`；`steer-unavailable` / `queue-item-not-found` 视为完成 | `client/enter-steer.js:9-38` |
| 问题卡回答 `answerQuestion` | 先删 `state.questions[sid]`（防二次回答），再 `agent.followup(source=user-question-reply, rpcId?)`，flush；失败回滚 | `core/channel.js:1153-1171` |
| `rt.deliver`（Bot 间、群轮次、系统提示性消息） | 见 §3.4 | `core/delivery.js:175-226` |
| 持久收件箱（`message_bot` 直接消息） | 见 inbox.md | `core/inbox.js` |
| 本机 CLI 自发回复 | `followup(source.role='background', 正文 BACKGROUND_NOTE)` | `core/delivery.js:238-248` |
| 换段交接包 / 输入转发 | 见 compaction.md §6 | `core/parts.js:1054-1077`、`1472` |

### 3.4 `rt.deliver` 的顺序（MUST 保持）

`deliver(args)` 先经 `resume.js` 包裹，再进 `delivery.js`：

1. **记入 inflight**：生成 exchangeId（若无），确定目标会话（`sessionId` → `replyPart` → 收件人私聊），`noteQueued` 写 `inflight.json` 的 `queued`（`core/resume.js:290-295`）。`resumeOf` 存在时等之前的写入落盘（`core/resume.js:297`）。
   `replyPart` 指定而 `sessionId` 未定时，先解析（可能要重开归档对话），把记录移到真实目标再投递（`core/resume.js:300-304`）。
2. 投递失败：收件人 Bot 已不存在则从 inflight 删除，否则保留供下次启动重发（`core/resume.js:306-311`）。
3. `delivery.deliver`：收件人不存在抛 `Unknown Bot`（`core/delivery.js:177`）。
4. **账本先写**：发送方是团队 Bot、`recordExchange`、role ∈ {request, reply, stopped}、非 deferred/resumed/retried 时，若账本里还没有该 exchangeId（或 `merged`）就追加并等落盘（`core/delivery.js:182-186`）。写不进账本 MUST 不发送。
5. 确保能力、解析 Agent（`core/delivery.js:187-188`）；`resumeOf` 对应的续跑已不在 inflight 中则静默放弃（`core/delivery.js:189`）。
6. 工作看板评论请求的准入检查（`core/delivery.js:190-193`）。
7. 生成 relay 消息；`steer` → `agent.steer`；`resumeOf` → `sendRestartContinuation`（§11.4）；否则 `agent.followup`（`core/delivery.js:196-200`）。
8. `ctx.sessions.flush(agent.session)`（`core/delivery.js:201`）。
9. 账本追加 `delivered` 标记（直接请求附 `fromPart`、`opensConversation`、`addressed`）；写失败忽略（`core/delivery.js:202-210`）。无账本的情况下按旧方式写 `state.exchanges`（`core/delivery.js:211-224`）。
10. 返回 exchangeId。

## 4. 排序、合并与取消

### 4.1 排序与合并 [dsh]

- next-turn 消息**从不合并**：每个回合首次认领只取一条（`dsh/dsh-agent-loop/src/inbox.ts:110`）。
- next-step（steer / inject）**整批合并**进下一步（`inbox.ts:109`）。
- 回合首步 = 全部 next-step + 一条 next-turn，顺序为 next-step 在前（`inbox.ts:106-110`）。因此唤醒 idle Agent 的一条 steer 会顺带取走最老的排队消息。这是代码推论，dsh 未文档化。
- 回合进行中到达的 followup 在本回合结束后作为下一回合运行（`agent.ts:433-438`）。

### 4.2 Godbot 的合并

- Godbot 不在 dsh 收件箱层面合并消息。唯一的合并是 `message_bot` 对“收件人尚未读到”的同源请求追加文本（inbox.md §3）。
- 同一回合里多条 relay 的归属由 live entry 决定（§5.3）：第一条认领回合，其后的请求成为 `joined`，其他工作的结果成为 `later`。

### 4.3 取消 [dsh]

- `agent.cancel(cause, {keepInbox?})`：未 `keepInbox` 时清空收件箱（产生 discarded）并清除锁存唤醒；非 idle 时以 cause 中止当前活动，先到的 cause 生效（`dsh/dsh-agent-loop/src/agent.ts:192-202`）。
- 中止后：`turn/end {kind:'aborted', reason:{kind,…}}`；不发 `agent/error`（`agent.ts:408-413`）。
- `keepInbox` 保留的输入**不会自动运行**，要等下一次带唤醒的 send（`agent.ts:174-177`、`413`、`433`）。
- 流被截断：有可见内容则 `assistant/message {interrupted:true}` 保存前缀并丢弃未发出的工具调用，否则 `assistant/attempt`（`agent.ts:505-531`）。
- 已开始的工具体执行完毕，结果标错误码 `ABORTED`；未开始的合成 `tool/call`+`tool/result`，码 `ABORTED_BEFORE_DISPATCH`（`dsh/dsh-tools/src/pipeline.ts:254-288`、`dsh/dsh-tools/src/batch.ts:271-280`）。
- 步骤抛错时为未答复调用补 `TOOL_OUTCOME_UNKNOWN` / `TOOL_NOT_STARTED`（`dsh/dsh-session/src/repair.ts:157-193`）。

### 4.4 Godbot 的取消与中断 [Godbot]

| 动作 | cancel 参数 | 出处 |
|---|---|---|
| dsh Stop（输入框停止按钮） | `{kind:'user'}`, keepInbox | `dsh/dsh-api-session-controller/src/commands.ts:526-540` |
| 团队通道 `stop-chat` → `stopChat` | `{kind:'user'}`（不保留收件箱） | `core/turns.js:465-482`、`core/channel.js:751-752` |
| 群聊停止成员 → `stopRoomTurn` | `{kind:'hook', reason:'godbot/stopped'}` | `core/turns.js:448-461` |
| `stop_bot` 工具 | `{kind:'hook', reason:'godbot/stopped'}`，先停持久收件箱 | `core/tools.js:444-452` |
| 已停子代理的迟到通知唤醒了父会话 | `{kind:'hook', reason:'godbot/stopped'}` | `core/turns.js:1165-1168` |
| 私聊引导切断 | `{kind:'hook', reason:'godbot/steer'}`, keepInbox | `core/steer.js:53-73` |
| 换段期间被接管的步 | pre-step 返回 enter[] 或 reject，不用 cancel | `core/parts.js:1501-1503` |

**`stopChat(botId, part?)`**（`core/turns.js:465-482`），顺序 MUST 为：

1. 目标会话 = `part ?? chatOf(botId)`，且 MUST 属于该 Bot 私聊（`chatOwners.get(sid) === botId`），否则返回 false。
2. 停持久收件箱中该对话所有未终结行（`stopBotInbox`，inbox.md §4.5）。
3. 停该会话的重启恢复工作（`stopRestartWork`，§11）。
4. 暂停 Bot 目标；取消该会话的故障切换任务（`cancelFailover`）。
5. 若既无运行中回合也无子代理：返回前几步中任一是否真的停了东西。
6. 否则 `stopSubagents(sid)`（subagents.md §3.4），若回合在运行则 `agent.cancel({kind:'user'})`，返回 true。

**私聊引导切断**（`core/steer.js`）。只适用于 Bot 私聊会话（`chatOwners` 有且 `groupOwners` 无，`core/steer.js:26`）。

- 阶段跟踪：`step/start` → `model`；`assistant/message` → `tools`；`step/end`/`turn/start`/`turn/end` → `boundary` 并清 `cutting`（`core/steer.js:232-247`）。
- 触发：next-step 被插入 `source.kind==='user'` 的消息（`isUserSteer`，`core/steer.js:47-48`、`269-273`），或 `step/start` 时 next-step 已有用户消息（`core/steer.js:233-237`）。检查放到微任务里执行，MUST NOT 在发出事件的 append 内部执行（`core/steer.js:51-74`）。
- 切断条件（`core/steer.js:53-63`）：非只读宿主；该 Bot 无私聊换段任务；阶段为 `model` 且未在切断中；live entry 有运行中回合、**无运行中工具调用**；Agent running；next-step 中存在用户消息。
- 动作（`core/steer.js:64-72`）：`markSteerCut`（记下当前已收文本数，`core/turns.js:1643-1646`）；从 next-step 移除**最后一条**用户消息；`cancel({kind:'hook',reason:'godbot/steer'},{keepInbox:true})`；`agent.send(last,'next-turn',true)`；若它不在 next-turn 队首则移到队首。
- 工具阶段的引导：前台 `bash`/`pwsh` 调用被“影子化”（`core/steer.js:131-226`）。仅私聊、非 `run_in_background`、jobs 服务可用时：原调用与“看到用户引导”竞速；看到引导后再给 1000 ms 宽限（`STEER_GRACE_MS`，`core/steer.js:13`），然后等原调用注册的作业 ID；作业仍在运行则返回 dsh 的 `promoted` 结果 `{kind:'promoted', cwd, jobId, timeoutMs, output}`，本步因此结束，命令继续在后台运行（`core/steer.js:193-206`）。之后原调用完成时投递 `tool-jobs` 来源的通知：Agent idle 则 followup，否则 inject（`core/steer.js:98-129`）；被 `job_kill` 杀掉的作业不通知（`core/steer.js:103`、`260-267`）。工具定义缺少 promoted 结果格式时不影子化，只告警一次（`core/steer.js:137-145`）。
- 回合结束时若本回合是被 steer 切断的（§6 第 2 步），路由状态**整体转交**给认领该引导的新回合（carry），被切断的回合什么都不回复、不投递。

`stopped-before-answer`：被停止的回合仍欠发送方一句话（§6.6）。

## 5. 回合跟踪（live entry）[Godbot]

`core/turns.js:1058-1614` 的 `session/event` 监听按事件更新 live entry。会话既不是 Bot Session 也不是群聊自身会话时，删除 entry 并清活动后返回；例外是**已换段旧分段的 `turn/end`**（`entry.switched` 且在 `pastOwners`），它照常处理（`core/turns.js:1061-1066`）。群聊成员会话的每个事件都刷新群轮次等待者计时（`core/turns.js:1068`）。

### 5.1 `turn/start`（`core/turns.js:1102-1154`）

1. 活动=`thinking`；记 `turn`、`since`（事件时间）；重置 `texts`、`shown`、`step`、`info`、`toolCount`、`native`、`recent`、`usage`、`suppressedSubagent`、`switched`、`answers`、`opened`、`joined`、`later`、`steeredAt`、`carried`。
2. 若有 `pending`（回合开始前到达的 relay，见 5.3）：以它认领本回合（`claimTrigger`），清空 pending。
3. 若有 `carry`（上一回合被 steer 切断时留下）：恢复 `texts`（截到切断时）、`shown`、`answers`、`joined`、`later`、`toolCount`，`opened=true`、`carried=true`，以 carry 的 info 认领；若第 2 步认领的 pending 与 carry 的 info 不是同一 exchange 且是要回复的请求或群召唤（非 audience=user），把它追加到 `joined`（`core/turns.js:1146-1152`）。

`claimTrigger(sid, entry, info)`（`core/turns.js:690-700`）：设 `entry.info`；`info.joined` 非空时带入（换段续跑带回的 joined）；群成员会话到此为止；否则对“要回复且非 audience=user 的请求”“群召唤”“非 resume 的交接包”调用 `markExchangeTurn`，即把回合号加入 `state.exchangeTurns[sid]`（最多保留 400 个，`core/turns.js:587-594`），表示该回合在私聊里隐藏。

### 5.2 工具与助手消息

- `tool/call`：记运行中调用；名字不是 `run_code` 时 `toolCount++`，群成员会话通知等待者“开始干活”（`core/turns.js:1076-1085`）。`tool/ptc-dispatch-start` / `tool/ptc-dispatch`：程序子调用同样计数与结束（`core/turns.js:1086-1095`）。
- `tool/result`：按 `message.toolCallId ?? callId` 结束调用，`isError` 或 `ok===false` 记为 failed（`core/turns.js:1096-1101`）。
- `assistant/message`（`core/turns.js:1352-1367`）：取文本；含 `tool-call` 块则 `called=true`；记 usage；文本非空且不是交接固定回执 `HANDOFF_ACK` 时，绝对化链接后压入 `texts`，并把已完成的文本发到群（`showSteps`：带工具调用的文本立即发；不带的可能是最后一句，留到下一条或回合结束，`core/turns.js:642-652`）。记 `lastText`、`lastCalled`、`step`。
- `agent/inbox/spliced`：群自身会话→ 推动运行中轮次读取用户新消息；父会话已停子代理时移除新插入的 settled 通知；next-step 插入了用户消息且回合在运行 → 记 `steeredAt`（`core/turns.js:1335-1351`）。

### 5.3 `user/message`（`core/turns.js:1155-1334`）

按顺序判定（MUST 保持顺序）：

1. **子代理通知**（`subagent-settled` / `agent-message`）：settled 时移除运行中子代理记录，群成员会话触发目标结算；父会话或子代理已被停止 → `suppressedSubagent=true` 并以 `godbot/stopped` 取消该回合，结束本事件处理（`core/turns.js:1157-1169`）。settled 的摘要能识别出非 completed 原因且在群里 → 发一次失败行（`core/turns.js:1172-1177`）。用户或 relay 消息到达时清除“父会话已停子代理”标记（`core/turns.js:1178-1180`）。
2. 带 `work` 与 `replyTo` 且非收件箱尝试的 relay：标记该结果“已被读取”（`takenWork`，`core/turns.js:1182-1183`）。
3. **opened / answers**：`bare(info)` = 非 resume 的交接包。回合在运行且消息是 user / user-question-reply / schedule / relay 且非 bare → `opened=true`（`core/turns.js:1190-1194`）。user / reply / relay 且非 bare → `answers=true`；用户消息落在 carried 回合里 → 取消隐藏（`unmarkExchangeTurn`）；若触发源是 bare 交接包 → 取消隐藏并清空 info（`core/turns.js:1195-1208`）。
4. **群自身会话**的 relay：`post` 排入群收件箱（带文件、发帖人、claims、changes、work、mentions 等标志，去掉 `[Group post from …]` 头，`core/turns.js:1209-1245`）；`kickoff` 排入空召唤；`goal` 排入目标消息（`core/turns.js:1246-1256`）；`schedule` 以用户消息身份排入（`core/turns.js:1279-1281`）；`session-reference` 附到最后一条用户帖子（`core/turns.js:1282-1283`，`attachReference` `core/turns.js:113-119`）；用户消息排入并带 `workOrigin` 与图片、文件、IM 来源（`core/turns.js:1304-1316`）。
5. **其他会话的 relay**（`core/turns.js:1257-1278`）：
   - 无运行中回合 → 存为 `pending`（去掉头行的文本存 `pendingText`），留给下一 `turn/start` 认领。
   - 回合未 opened → 认领为触发源。
   - 已 opened，消息带 `work` 且不同于本回合的 work 且不要求回复 → 加入 `later`（回合结束后作为 deferred 结果单独投递）。
   - 已 opened，消息要求回复或是群召唤、非 audience=user、exchangeId 不同于触发源且未在 joined 中 → 加入 `joined`。
   - 其余（中途到达、不欠回复的 relay）只告知本回合，不认领也不排队。
6. **子代理 settled 且能找到对应子工作运行**（`core/turns.js:1284-1303`）：标记已读；构造 `{role:'reply', work: run.parent, replyTo: run.id}` 的虚拟触发源；无运行回合 → pending；回合无 info 且未 opened → 认领（同时 `opened=answers=true`）；本回合 work 不同 → 加入 `later`。
7. **用户消息或问题卡回答**：Bot 私聊所有者 `userWrote`；关闭该会话打开的问题卡与视图卡（`closeCard(…,'replied')`，`core/turns.js:1304-1332`）。

## 6. 回合结束路由（`turn/end`，`core/turns.js:1368-1612`）

这是 Go 版回合引擎最关键的部分。步骤 MUST 按此顺序执行：

1. 结果为 `stopped` 或 `interrupted` 时写一条 info 诊断（`core/turns.js:1371-1375`）。清活动。
2. **steer 切断**：entry 有 `cut` 且 reason 为 aborted / hook / `godbot/steer`（或旧名 `ds-bot/steer`）→ 生成 `carry = {info, joined, later, texts: texts[0..cut.texts), shown, answers, toolCount}`（`core/turns.js:1377-1385`）。
3. 快照（info、joined、未展示的 texts、`wroteText`、`shown`、lastText、lastCalled、usage、toolCount、suppressedSubagent、switched、`watched = entry.turn !== undefined`、turn），记 `lastWork`，然后**重置** entry（`core/turns.js:1386-1424`）。
4. steer 切断或 `suppressedSubagent` → `finishFailoverTurn(id, {reason, switched:true})`，**结束**（`core/turns.js:1425-1428`）。
5. **later 补投**：对每个 later 结果，目标 = `laterTarget(id)`（私聊→本会话；群成员→该群当前成员会话；旧分段→其后继，`core/turns.js:1045-1056`）；群/旧分段找不到目标则跳过；否则 `deliver({…, deferred:true})`（`core/turns.js:1429-1445`）。
6. `restartInterrupted(reason)` → **结束**，交给恢复流程（`core/turns.js:1446-1448`）。
7. `failure = reason.kind==='error' && !switched ? turnFailure(reason.error)`；有则记诊断（`core/turns.js:1449-1450`）。`turnFailure`：AUTH + 403 + 内容审计文案 → `CONTENT_POLICY`；AUTH 的 message 清空；从 message 解析 request id（`core/turns.js:41-54`）。`HOSTED_ENGINE_ROUTE` → 该路由全局拒绝（`core/turns.js:1453-1457`）。
8. 群成员会话取出暂存的步骤文本（`takeRoomSteps`，`core/turns.js:1458`）。`switched`（换段接管）→ `finishFailoverTurn(…switched)`，**结束**（`core/turns.js:1459-1462`）。
9. **输出上限截断**：`cutOff = watched && !failure && reason.kind==='max-tokens'`；`wroteNothing` = 截断且没写过文本且未用满预算；`premature` 见 `prematureCutOff`（输出 < maxTokens/8 且输入 ≥ maxTokens，`core/turns.js:185-191`）；报告给换段模块计数（`rt.noteCutOffTurn`），截断时记 warn 诊断（`core/turns.js:1464-1475`）。
10. `answering` = 私聊会话且（无 info，或 role=continue，或 role=resume 且无 work）（`core/turns.js:1476-1478`）。
11. `handedOff = finishFailoverTurn(id, {failure, reason, toolCount, wroteText, info, joined, switched, text})`（§8）。
12. 失败：清 `wentOn`；`watched` 时记到 `bot.failures[sid]`（每 Bot 最多 6 条，`core/turns.js:883-895`）；阻塞码（`BLOCKING_CODES`，`core/turns.js:21`）→ `bot.blocked`，若是 kickoff 则重新挂起问候（`core/turns.js:1483-1486`、`937-951`）。completed：清本会话失败记录、解除阻塞、`answering` 时 `userAnswered`（`core/turns.js:1487-1491`）。
13. **Godbot 重试判定**（`core/turns.js:1492-1513`）：
    - `wroteCall` = 无失败、completed、最后一条助手消息没有真正的工具调用、但文本里写了工具调用标签（`writesToolCall`，`core/turns.js:125-137`）。
    - `promisedOnly` = 非 wroteCall、completed、本回合 0 个工具、最后无调用、触发源 role=room、文本只是“开始干活”的承诺（`promisesWork`，≤240 字，`core/turns.js:198-199`）、且没有 @ 群成员。
    - `retry = (wroteCall || promisedOnly) && !info.retried && 未被停止的群轮次`。MUST 每个触发源最多重试一次（`retried` 标志）。
    - promisedOnly：把承诺文本先发到群（记 `promisedOpenings`），刷新等待者计时，投递 `RETRY_PROMISE_TEXT`；wroteCall：投递 `RETRY_TEXT`。投递走 `retryTurn`：保持原 role、exchangeId、roomId、audience、askedBy、发送方（群召唤或要回复的请求），否则 role=`retry`（`core/turns.js:230-250`）。
14. `replyText`：wroteCall 时剥离工具标签，剥完为空用固定句；截断时附截断标注（`cutOffText`，`core/turns.js:178-182`、`1514-1519`）。
15. **三向回复规则** `answer(source, reply)`（`core/turns.js:1524-1534`）：source 不要求回复或 audience=user → 什么都不做；失败 → 告诉发送方“模型调用失败（code status: message）”；有文本或被中止 → 发文本，或“was stopped before it could answer your message.”；否则（完成但无文本）不发。
16. **工作感知的完成** `finish(source, reply)`（`core/turns.js:1538-1557`）：
    - 收件箱管理的 exchange：行不是 accepted 或回合未 completed → 不发（收件箱自己处理）；audience=user → 只把行标为 replied。
    - 本 Bot 不拥有 `workOf(source)` → `answer(source, reply)`。
    - 拥有：失败或中止 → 回答工作的提问者；仍有未回的子工作 → `holdWork` 暂存文本；否则 `answerText`（自己的话 + 各子结果）；超过 `MESSAGE_INLINE_MAX`（20 000 字符，`core/constants.js:30-35`）则作为文件附件发送。
17. **路由分支**（互斥，`core/turns.js:1558-1579`）：
    - 非重试且 role=room：取出并删除等待者；失败 → `waiter.fail`；否则 `waiter.resolve(aborted ? null : 群回复)`。没有等待者（轮次已离开该成员）且未被停止、未中止 → `lateRoomFailure` 或 `lateRoomReply`。
    - 非重试且在群里说话（群成员会话且触发源不要求回复）：无 info 的失败先尝试 `failRoomTurn`（dsh 在首步前拒绝的回合）；失败 → `lateRoomFailure`；非中止 → `lateRoomReply`。
    - 非重试、未被故障切换接手、有 info → `finish(info, replyText)`。
18. 非重试、未被接手：对收件箱中本回合**被引导进来且已 accepted** 的请求也 `finish`（`inboxSteered`，`core/turns.js:1580-1582`、`core/inbox.js:762-766`）。
19. **joined 处理**（`core/turns.js:1583-1609`）：看板内联请求只在完成且非重试非接手时 finish；被停止的群召唤跳过；失败或中止 → 群召唤发 lateRoomFailure（仅失败时），其他 `answer(info, '')`（即失败通知或“被停止”）；否则**补投**：`deliver({role, exchangeId, deferred:true, …})`，群召唤附 `note: 'you read this call during your last task; answer it now'`。被补投的请求以 deferred 头（`[Message from X · you read it during your last task; answer it now]`）开启一个新回合，再按正常规则回复。
20. 群成员会话 → 结算群目标（`core/turns.js:1610`）。

`answerSender`（`core/turns.js:61-109`）是所有“告诉发送方”的出口：收件箱管理的 exchange 走收件箱回复（`rt.inboxReply`）；否则目标为发送方在发起群里的会话（群里还是成员时）或 `replyPart`（发送方分段）；关闭对应 work；发送方已离群则不发；工作已被用户放弃 → 加 `LATE_ANSWER` 前缀（`core/constants.js:55`）；投递失败时再发一条“could not send its reply …; what it had answered:”的通知，并标记结果失败（`answerMissed`）。

## 7. Godbot 级重试与继续

| 场景 | 行为 | 出处 |
|---|---|---|
| 工具调用写成文字 / 只承诺不动手 | §6 第 13 步，最多一次 | `core/turns.js:1492-1513` |
| 阻塞失败（钥匙、登录、额度）修复后 | `unblockBots` 按修复类型解除匹配的阻塞并唤醒收件箱；本机 CLI 登录修复且失败回合在回答用户 → `goOn` 投递 role=continue 的“上次失败，用户已修复，回答最后一条未回答的消息” | `core/turns.js:966-1010` |
| 修复卡片的 Retry（`resumeBot`） | 有备用 Bot 接手中则拒绝；挂起的问候重发；宿主已继续过则不再继续；否则 `goOn` | `core/turns.js:1014-1019` |
| `goOn` 去重 | 已在继续、问候在途、私聊回合在运行 → 不发 | `core/turns.js:997-999` |

## 8. 故障切换（failover）[Godbot]

策略在 `bot.failover = {triggers, agents, bots, timeoutSeconds}`（校验 `core/failover.js:44-70`）：触发类别 ∈ {timeout, authentication, quota, network, agent}；备用 Agent 与备用 Bot 各最多 5 个、不重复；`timeoutSeconds` 为 1–600 且必须启用 timeout；沙箱绑定会话与私有 Bot 有额外限制。

错误分类 `failoverReason`（`core/failover.js:30-42`）：`ABORTED`、内容策略类永不切换；超时文案+通用码 → timeout；登录过期文案 → authentication；再按码表（`core/failover.js:14-20`）；再按 HTTP 状态（401/403 → authentication，429 → quota，408/504 → timeout，5xx → network）。

### 8.1 同一 Bot 内换备用 Agent（`core/failover.js:182-300`）

- 回合开始时，若 Bot 允许（私聊/群成员 Bot Session、非沙箱、主模型不是远程 Agent）且有策略或有指向本会话的进行中跨 Bot 任务，建回合记录（`core/failover.js:151-157`）。`user/message` 收集任务输入，最多 2 条（`core/failover.js:158-175`）。
- `llm/stream`（prepend）跳过：收件箱拥有的回合、内部路由、辅助用途调用、Godbot 自己的请求、Bot 目标运行、团队斜杠消息（`core/failover.js:184-185`）。
- 每次尝试：有 `timeoutSeconds` 时加截止时间；**输出发布前缓冲**：非“工作内容”的分片（usage、block-start）最多缓冲 24 个，见到工作内容即全部放出（`core/failover.js:236-240`、`72-74`）。
- 尝试失败且**可切换**的条件（全部满足，`core/failover.js:270-272`）：未关闭、未中止、上一个迭代器在 1.5 s 内正常收尾、**尚未发布任何输出**、**本次尝试期间没有新工具调用**、类别在策略触发里、策略未被修改。满足则取第一个未试过的备用 Agent（排除远程与本机沙箱路由）继续循环；本机 CLI 主路由先关闭其会话。
- 切换成功完成后在 `bot.failoverHistory` 记 `{kind:'agent', status:'switched', from, target, trigger}`（`core/failover.js:292-295`）；历史保留进行中任务与最近 12 条（`core/failover.js:143-147`）。
- 用户中止：放出缓冲后发 `finish {kind:'aborted', failure: ABORTED}`（`core/failover.js:257-261`）。

### 8.2 换备用 Bot（`rt.finishFailoverTurn`，`core/failover.js:399-440`）

在回合结束路由第 4/8/11 步调用。规则：

1. 无记录 → false。删除记录、释放备用 CLI。已关闭、`switched`、或因 `disposed` 中止 → false。
2. 尚未决定切换但有失败且类别在触发里 → 记 `handoff`。
3. `canReplay` = 有 handoff、**恰好 1 条任务输入**、0 工具、未写文本、无 joined（`core/failover.js:411`）。
4. 若本回合本身就是某个跨 Bot 任务的执行回合（`turn.job`）：任务已停止 → false；失败且可重放且类别匹配 → 任务回到 queued，去掉“Automatic failover from …”前缀后投给下一个备用 Bot；否则以 completed / stopped / failed 结束任务（并回复等候者）。返回 false。
5. 否则需要：失败、可重放、策略有备用 Bot、Bot 非私有、策略未变；任务来源根类型 ∈ {person, schedule}（`core/failover.js:22`、`426-427`）；有合格目标（`eligibleTarget`：非私有、未阻塞、非问候中、不在本群轮次中、非沙箱、非远程模型、同群成员、**权限预设一致**、源会话**没有待审批**，`core/failover.js:302-311`）。满足则新建 `{kind:'bot', status:'queued'}` 任务，原请求若是要回复的 Bot 请求则记 `reply`，开始投递，返回 **true**（= `handedOff`，回合路由不再回复）。
6. 投递（`core/failover.js:315-368`）：逐个备用 Bot，群里用其群成员会话、私聊新开对话 `Failover · <Bot>`；权限预设 MUST 与源会话当前预设一致；先持久化 `targetSessionId/exchangeId/status=queued` 再投递；正文前缀 `Automatic failover from <Bot>. Continue the task below and report the outcome.`；群里 role=room，私聊 role=request 且 audience=user。全部不可用 → exhausted。
7. 停止：`stopChat` 与群停止调用 `cancelFailover` / `cancelRoomFailover`，结束为 stopped 并停目标回合（`core/failover.js:450-461`）。启动时没有记录目标的任务直接 exhausted（`core/failover.js:462-466`）。

### 8.3 五类触发的判定（`failoverReason`，`core/failover.js:14-42`）

策略的 `triggers` 只能取下面五类（`validateFailover` 以码表的键为准，`core/failover.js:47-48`）。一次失败先经 `turnFailure`
归一化（AUTH + 403 + 内容审计正文 → `CONTENT_POLICY`；AUTH 的 message 清空；`code` 缺省为 `UNKNOWN`，`core/turns.js:41-54`），
再按下列顺序判定，命中即停（MUST 保持顺序）：

1. **排除**：归一化后的码是 `ABORTED`、`CONTENT_POLICY`、`CONTENT_REFUSED`，或**原始** message 匹配
   `/content[\s_-]?(?:polic|violation|filter)|内容审计|内容安全/iu` → 不切换。
2. **超时文案**：码 ∈ {`UNKNOWN`, `LOCAL_AGENT_ERROR`, `TRANSPORT`} 且归一化 message 匹配 `/(?:timeout|timed out|deadline exceeded)/i` → timeout。
3. **登录文案**：码同上，且 message 匹配 `SIGN_IN_TEXT`（`src/drivers/external/agent-errors.js:6`）或
   `/\b(?:expired (?:token|credentials?|session)|(?:token|credentials?|session) (?:has )?expired)\b/i` → authentication。
4. **码表**（五个集合互不相交，按下表）。
5. **HTTP 状态**：401/403 → authentication；429 → quota；408/504 → timeout；500–599，或码匹配 `^HTTP_5\d\d$` → network。
6. 其余 → 不切换（例如 `INVALID_REQUEST`、`CONTEXT_WINDOW_EXCEEDED`、无文案的 `UNKNOWN`、`HTTP_404`）。

| 触发 | 码 | 另由哪一步命中 | 码的来源 |
|---|---|---|---|
| `timeout` | `TIMEOUT`、`ETIMEDOUT`、`HTTP_408`、`HTTP_504` | 第 2 步文案；第 5 步 408/504 | 供应商与传输层；故障切换自己的截止时间 `{TIMEOUT, 'The configured Agent response deadline expired.'}`（`core/failover.js:26`） |
| `authentication` | `AUTH`、`MISSING_CREDENTIAL`、`INVALID_CREDENTIAL`、`ACCOUNT_SIGN_IN_REQUIRED`、`ACCOUNT_SIGNED_OUT`、`ACCOUNT_TOKEN_INVALID`、`LOCAL_AGENT_SIGNIN`、`HTTP_401`、`HTTP_403` | 第 3 步文案；第 5 步 401/403 | 供应商 401/403 映射为 `AUTH`（dsh-llm-deepseek `transport.ts:30`）；密钥库；本机 CLI 登录检测 |
| `quota` | `QUOTA`、`RATE_LIMIT`、`ACCOUNT_QUOTA`、`LOCAL_AGENT_QUOTA`、`HTTP_429` | 第 5 步 429 | 供应商 402 与余额文案映射为 `QUOTA`，429 映射为 `RATE_LIMIT`（`transport.ts:31-32`）；本机 CLI 额度 |
| `network` | `TRANSPORT`、`SERVER`、`STREAM_CLOSED`、`MALFORMED_RESPONSE`、`EMPTY_RESPONSE`、`INVALID_RESPONSE`、`PI_AI_ERROR`、`ECONNRESET`、`ECONNREFUSED`、`EAI_AGAIN`、`ENETUNREACH` | 第 5 步 5xx 与 `HTTP_5xx` | 供应商 5xx 与 `api_error`/`overloaded_error` 映射为 `SERVER`；流解析；故障切换自己的“流没有结果就结束” `{STREAM_CLOSED}`（`core/failover.js:27`） |
| `agent` | `LOCAL_AGENT_MISSING`、`LOCAL_AGENT_EXIT`、`LOCAL_AGENT_ERROR`、`NO_ADAPTER`、`REGISTRATION_DISPOSED`、`UNKNOWN_MODEL`、`HOSTED_ENGINE_ROUTE` | — | 本机 CLI 驱动；模型路由解析 |

注意：

- 文案判断先于码表，所以 `LOCAL_AGENT_ERROR` 带超时或登录文案时分别是 timeout / authentication，不是 agent；`TRANSPORT` 带超时文案是 timeout。
- AUTH 的 message 被清空，AUTH 永远落在码表的 authentication，文案判断对它不生效。
- `status:504` 的码若是 `HTTP_504` 在第 4 步就是 timeout；未知码带 504 在第 5 步也是 timeout（408/504 的判断在 5xx 之前）。
- 分类只决定“这次失败属于哪类”；是否真的切换还要满足 §8.1、§8.2 的条件（未输出、无工具调用、类别在策略里等）。
- Go 版的分类函数在 `internal/turns`（`FailoverTrigger`），用例 SEM-FAIL-001、008 至 013 逐条覆盖。

## 9. 工作树（handoffs）[Godbot]

`state.works[id] = {from, to, room?, parent?, fromRoom?, fromPart?, name?, child?, open:[], results:[], held?, late?, at}`（`core/handoffs.js:113-118`）。

- `workOf(info)`：role=request 且非 audience=user → `info.exchangeId`；否则 `info.work`（`core/handoffs.js:105-106`）。
- 开：`message_bot` 入收件箱时开 work，父为发送方当前 work（`core/tools.js:413-417`）；子代理运行开子工作（subagents.md §3.3）。父的 `open` 加入子 ID。
- 关 `closeWork(id, name, text)`：删除 work，子 work 断开父链，结果（前 2000 字 + 超长时写 `handoff-results/<id>.txt` 文件）推入父的 `results`；返回父 ID（`core/handoffs.js:122-142`）。
- `taken(workId, id)`：结果被一个回合读到后才从父的 `open` 移除（`core/handoffs.js:209-214`）。所以“等待”的结束点是**读到**结果，而不是结果到达。
- `waits(work)` = `open` 非空；`hold` 暂存 Bot 在等待期间说的话；`answerText` = 自己的话（或暂存话、或“finished without a reply”）+ `[Handed back to X for this work]` + 各结果；`late` 时加“只在重启后才收到”前缀（`core/handoffs.js:240-266`）。
- `message_bot` 拒绝发给正在等本工作的上游 Bot（`upstreamOf`，`core/tools.js:348-349`、`core/handoffs.js:269-279`）。
- 放弃等待 `abandonWork`：以“没有回复，用户放弃等待”作为结果关闭子工作并立即从 `open` 移除，向等待的 Bot 投递 `abandoned` 回复（`core/handoffs.js:338-365`）。之后到达的真正回复成为“迟到回复”（`LATE_ANSWER`）。启动时对目标 Bot/群已删除的等待自动放弃（`core/handoffs.js:372-391`）。
- 删 Bot：其发出的工作丢弃，等它的工作返回提问者列表，由 `releaseBot` 告知“was deleted before it could answer”（`core/handoffs.js:394-398`、`core/turns.js:664-686`）。

## 10. 请求去重

| 层 | 键 | 语义 | 出处 |
|---|---|---|---|
| dsh prompt | 会话内 `requestId`（`source.rpcId`） | 重复返回 accepted，不入队 | `dsh/dsh-api-session-controller/src/commands.ts:389-413` |
| 团队通道 send | 客户端 `requestId`（格式不符则忽略并生成新 ID） | 透传到上一行 | `core/channel.js:919` |
| `message_bot.request_id` | `caller \0 context(chat 或 room:<id>) \0 name`，内容指纹 = sha256(JSON{to, message 规范化换行并 trim, reply_to, when, work_intent?, work_item_id?, acceptance?, new_conversation?, conversation?}) | 见下 | `core/requests.js:31-36`、`core/tools.js:293-308` |
| 持久收件箱 | exchangeId | 行 ID | inbox.md |
| 账本 | exchangeId | 已有记录不重复追加（merged 除外） | `core/delivery.js:183` |

`message_bot.request_id`（`core/requests.js`）MUST：
- 名字 trim 后 ≤ 200 字符（`NAME_MAX`，`core/requests.js:18`；`core/tools.js:283-284`）。
- 首次：只读宿主返回 readonly；先写 `{fingerprint, outcome:'pending'}` 并**必须落盘**再执行发送（`core/requests.js:73-86`）；同名并发只执行一次（`inflight`）。
- 发送决定“什么都没发”（`request.unsent`，如超长存文件失败）→ 删除记录（删除也必须落盘，否则置 uncertain）（`core/requests.js:88-101`）。
- 成功 → `delivered` + receipt；抛错 → `uncertain`（`core/requests.js:102-115`）。
- 再次调用（`known`，`core/requests.js:59-68`）：指纹不同 → conflict（拒绝）；绑定了收件箱行 → replay（返回当前收件箱状态回执）；delivered → replay 原回执（无回执则 expired）；uncertain 或仍 pending → uncertain（拒绝重发）。拒绝文案见 `core/tools.js:310-317`。
- 记录永不过期（`core/requests.js:13-14`）。

## 11. 重启恢复（`core/resume.js`）[Godbot]

### 11.1 持久化内容：`<home>/inflight.json`

`{turns, queued, inputs}`（`core/resume.js:139-153`、`207`），`home` 默认 `$DSH_HOME/bot`（`rt/runtime.js:85-86`）。写入：临时文件 `inflight.json.<pid>.tmp`（mode 0600）再原子替换；同一时刻只排一次写，取最新快照；只读宿主不写（`core/resume.js:204-229`）。

| 键 | 内容 | 何时写 | 何时删 |
|---|---|---|---|
| `turns[sid]` | `{botId, roomId?, turn, since, trigger?, joined?, initiator?, approval?, questionReplies?, goalId?}` | Bot Session 的 `turn/start`；同回合 user/message 补充 trigger、joined、来源、问题卡回答 ID；`noteApproval` 记/清待审批（`core/resume.js:380-415`、`428-429`） | 非重启切断的 `turn/end`（`core/resume.js:416-423`）；`stopRestartWork` |
| `queued[sid][]` | `{at, args(完整 deliver 参数), claimed?:{sessionId, turn}}` | 每次 `rt.deliver` 之前（`core/resume.js:290-295`） | 对应 relay 的 `user/message` 出现（`core/resume.js:373-375`）；认领它的回合以非重启原因结束（`core/resume.js:258-277`）；被 discarded（关机中除外，`core/resume.js:348-352`）；收件人 Bot 不存在 |
| `inputs[sid][]` | `{message, turn?}` | Bot Session 收件箱插入 user / schedule / user-question-reply（`core/resume.js:332-339`） | 该消息的 `user/message` 出现；其回合非重启结束；discarded |

`turn` 字段 = 认领回合号（`core/resume.js:340-347`）。`hostClosing` = cordis 根 fiber 状态为 4 或 5（`core/resume.js:160`），关机期间的 discarded 不清记录——dsh 正常关机会取消收件箱，这些输入必须在下次启动重放。

### 11.2 启动流程

1. 读取上次的 `inflight.json` 作为 `interrupted`；`pending` = 三类记录涉及的所有会话（`core/resume.js:166-174`）。`recoveringSession(id)` 期间收件箱不对该会话投递非恢复行（`core/inbox.js:233-237`）。
2. 延迟 `RESUME_DELAY_MS = 3000` 后执行 `resumeAll`（无待恢复则 0），失败 5 s 后重试（`core/resume.js:25`、`696-708`、`730-738`）。
3. `resumeAll`：加载团队；只读则不做；先启动收件箱（`bootBotInbox`）；并行 `recoverSession`；成功的会话移出 pending 并唤醒其 Bot 的收件箱；全部完成后结算群批次并清理无目标的故障切换任务（`core/resume.js:710-728`）。

### 11.3 `recoverSession(sid)`（`core/resume.js:644-694`）

- 非 Bot Session：丢弃 inputs，重发 queued，结束。
- 读完整会话历史（`readDeliveryEvents`：倒序读取全部事件，20 s 超时；读失败返回 undefined，`core/resume.js:29-39`）；读不到 MUST 抛错并稍后重试，不得猜测。
- 有 `turns` 记录：在历史中找该回合（按回合号，或无回合号时按开始时间，或按触发 exchangeId 用 `turnOf`）。若该回合由收件箱或 Bot 目标管理 → 交给它们，不在此处理（`core/resume.js:664-666`）。否则：
  - 回合未结束、是最后一个、Agent 仍 running（插件热重载，dsh 未重启）→ 继续跟踪。
  - 未结束或被重启切断（或旧版原生关闭且有重启检查点）：是最后一个回合时——Agent running 则稍后再试；回合**有输入**（`hasInput`：relay / 问题回答 / 用户 / 定时）→ `resumeTurn`；否则标记执行历史“需要重试”。不是最后一个 → 标记需要重试。
  - 已以其他原因结束（Godbot 当时没看到）→ `reconcileEnded`。
- 若收件箱仍在恢复该会话 → 返回 false（稍后再来）。否则 `resendQueued`，然后 `restoreInputs`。

### 11.4 续跑 `resumeTurn`（`core/resume.js:431-480`）

- Bot 已删除 → 标记需要重试。触发源由收件箱管理 → 不处理。
- `resumeOf = sid + ':' + (turn ?? since)`；历史中已有带该 resumeOf 的回合，或 queued 中已有 → 不重复发送（幂等，MUST）。
- 正文 `resumeText`：重启说明；有待审批则说明“审批请求已失效，需要时重新申请”；有已回答的问题卡则提示读取保存的回答；“先检查已完成的部分再继续”（`core/resume.js:41-46`）。
- 群成员会话：群、成员资格、会话映射仍有效 → `deliver(role:'room', note:'picking up after a restart', exchangeId=原触发)` 并在群里发一条安静的“已恢复”帖；否则标记需要重试。
- 触发源是要回复的 request/stopped 且发送方 Bot 仍在 → 保持原 exchange、发送方、audience 投递；否则 role=`resume`（看板评论保留其 exchangeId）。
- 投递时 `sendRestartContinuation`（`core/resume.js:359-368`）：Agent idle 时先把 next-turn 中属于 `inputs` 的已停放用户输入移走，followup 续跑消息，再把它们 append 回 next-turn——**续跑先于停放的后续输入运行**。

### 11.5 重发 `resendQueued`（`core/resume.js:496-533`）

- 续跑类优先（带 resumeOf 的排前）。
- 收件箱管理的或收件人已删 → 删除记录。目标会话不可解析 → 删除。
- 读目标历史，读不到 → 抛错重试。历史中已有该投递（按 resumeOf，或 exchangeId+replyTo）→ 删除。
- **陈旧提醒**：role ∈ {resume, continue} 且之后有一个开始更晚、非重启切断的已结束回合 → 删除并记 info 诊断（`staleNudge`，`core/resume.js:85-90`）。
- 收件箱里已停放该消息：Agent running 则跳过；否则移出再重新 followup（或 restart continuation）并 flush。未停放 → `deliver({…, steer:false, resent:true})`，头为“DeepSeek Harness restarted before it could reach you”（`core/delivery.js:31-32`）。request/stopped 标记工作 `late`。

### 11.6 未被看到的结束 `reconcileEnded`（`core/resume.js:538-626`）

请求本身 MUST NOT 再发送。处理：看板内联 joined 结算；触发源由收件箱管理则跳过；属于故障切换任务则按结果结束任务；本 Bot 不拥有该 work 则跳过；无发送方的 work 按完成/丢弃处理；否则读回复目标的历史，**已回复过**（存在 `replyTo === workId` 的 user/message）→ 只关闭 work；`blocked` → 不结算（已换段，在新分段继续）；error → 告知失败；aborted → 告知被停止；max-tokens → 记诊断并附截断标注；最后按 §6 第 16 步的方式回答（暂存或 answerText，超长存文件）。

### 11.7 `restoreInputs`（`core/resume.js:628-642`）

历史中已出现的输入删除；其余逐条：已停放且 Agent running 则跳过，已停放则移出，然后 `followup`；最后 flush。

### 11.8 插件热重载 `adoptLiveWork`（`core/turns.js:420-443`）

dsh 未重启而插件重新加载时，live map 为空。对每个 running 的 Agent：子代理子会话 → 记到父会话的运行中子代理；团队会话且无记录 → `turn = RECOVERED_TURN (-1)`、`opened=true`、活动 thinking。`-1` 回合在视图里不暴露回合号（`core/turns.js:821`、`844`）。

## 12. 歧义与风险

1. **steer 模式语义**：dsh 契约注释称 steer 会中断当前回合，实现只在步边界注入（§3.2）。Godbot 只在 Bot 私聊里补了切断；群成员会话与群自身会话没有切断。Go 版 MUST 照此区分。
2. **steer 唤醒顺带认领排队消息**（§4.1）：dsh 代码推论，未文档化；Go 版需要显式测试（SEM-TURN-004）。
3. **错误后驱动停止**：错误回合结束后，已排队的 followup 不自动运行，直到下一次唤醒（§2.4）。Godbot 的收件箱靠 `agent/status` idle 与定时器补偿，私聊里用户排队的消息会“卡住”到下一次输入。按现状实现。
4. **`keepInbox` 取消后不自动续跑**：dsh Stop 保留收件箱但不重放（§4.3）。
5. **`finishFailoverTurn` 的 `inputs.length === 1` 条件**：同一回合有引导进来的第二条输入即不再跨 Bot 重放（§8.2）。是否有意未注明（注释只说“leave cross-Bot replay to the owner”，`core/failover.js:166-168`）。
6. **`restartInterrupted` 与 `aborted/disposed`**：任何以 `disposed` 中止的回合都被当作重启切断、交给恢复流程（包括 Agent 因其他原因被释放）。
7. **`RECOVERED_TURN`**：热重载接管的回合没有 info，回合结束时按“无触发源”路由（私聊视为回答用户）。

## 13. P2 补充：Go 回合引擎要自己承担的部分

本节在 P2 准备时补写（`go-p2-prep`）。§1–§12 描述的是 Godbot 在 dsh 之上的行为；Go 版没有 dsh，下面这些原来由 dsh
默默保证的点要由回合引擎显式实现。用例见 test-cases.md 的 SEM-TURN-017、018，SEM-FAIL-008 至 013，SEM-RES-015，
SEM-SUB-009 至 011，SEM-LOG-*。Go 包的分工见 `docs/go-rewrite/turns.md`。

### 13.1 三种输入：排队、引导、追加

实施方案说的“排队、引导、追加”对应 dsh 收件箱的三个原语（§3.1），Go 版 MUST 保留三者的区别：

| 名称 | dsh 原语 | 列表 | 唤醒 | 典型来源 |
|---|---|---|---|---|
| 排队（queue） | `followup` | next-turn | 是 | 用户 `send`、Bot 间投递、定时、问题卡回答、子代理结算（父 idle）、作业完成（owner idle） |
| 引导（steer） | `steer` | next-step | 是 | 用户“回车引导”、`updateQueue{steer}`、子代理结算（父 running）、`deliver({steer:true})` |
| 追加（append） | `inject` | next-step | 否 | 作业完成（owner running）、引导转后台后的完成通知（Agent running）、子代理结算（父所在树正在拆除） |

- 追加不开回合；它要么在运行中回合的下一步被认领，要么等下一次带唤醒的输入把它带进新回合的首步（SEM-TURN-017）。
- 认领规则不变：首步取走 next-step 全部，再取 next-turn 一条（§4.1）。
- `prompt` 只有 queue 与 steer 两种模式（§3.2）。追加只供宿主内部使用，团队通道不暴露。

### 13.2 后台作业与子代理是回合的输入，不是回合的一部分

回合从不等待子代理或作业结束（subagents.md §2）。它们的结果以 `subagent-settled` / `agent-message` / `tool-jobs` 来源的消息
按 §13.1 的表回到父会话或 owner，再按 §5.3 与 §6 的规则认领、路由。Go 版的作业表与子代理运行表都在进程内，重启不恢复
（SEM-SUB-011；subagents.md §5 第 3、4 条）；重启后能恢复的只有日志里的结算消息和 `inflight` 记录。

### 13.3 事件处理顺序

JS 版靠模块安装顺序与 `prepend` 决定同一事件的处理先后（README“模块安装顺序”，`rt/runtime.js:79`）。Go 版改成显式管线，
同一会话的事件按追加顺序串行处理，每个事件 MUST 按 `MODULES` 的顺序依次经过：

1. 来源记录（governance，prepend：回合来源，供执行策略与审批读取）；
2. 回合跟踪与结束路由（turns，§5、§6）；
3. 故障切换记录（failover，§8；其模型流拦截在模型调用路径上，先于其他流处理）；
4. 私聊引导的阶段跟踪（steer，§4.4）；
5. 收件箱行状态推进（inbox，inbox.md §4.5）；
6. 重启恢复的 `inflight` 维护（resume，§11，读取第 2 步写下的触发源）；
7. 推送、手机通知、执行历史、用量计量等观察者（不影响路由，可以异步）。

投递路径同样固定为“先记 `inflight` 并落盘，再写账本，再送入收件箱”（§3.4）。

### 13.4 `inflight` 的存放与导入

- Go 版把 §11.1 的三类记录存在主库 `settings` 表名为 `inflight` 的文档里（导入器已按文件名把 `inflight.json` 放在那里，
  `docs/go-rewrite/import.md`），结构不变：`{turns, queued, inputs}`。
- 写入语义与 JS 一致：每次投递之前写入并**提交事务**后才送达；同一时刻只排一次写、取最新快照；只读宿主不写。
- 首次启动时导入来的记录与 JS 宿主重启后的处理完全一样（SEM-RES-015）：冻结 JS 宿主停机时正在进行的回合、排队的投递和
  停放的用户输入都会接续，且只接续一次。导入的会话最后一个回合若没有 `turn/end`，打开会话时先按 SEM-LOG-007 补齐，
  补出的 `interrupted` 结束让 §6 第 6 步把它交给恢复流程。
- e2e 用例 BOT-RESTART-RESUME 直接读写 JS 的 `inflight.json` 文件；Go 宿主的驱动要提供同等的读写入口
  （`docs/go-rewrite/g2-e2e-map.md`）。

### 13.5 回合号

回合号来自日志：开回合时取日志中最后一个回合号加 1（SEM-TURN-018），不在内存里单独计数。`exchangeTurns`、`inflight.turns`、
执行历史、`turn-process` 都以它为键，重启前后 MUST 一致。
