# 收件箱与投递语义（inbox）

引用约定见 [README.md](README.md)。dsh 自身的收件箱（next-turn / next-step）见 [turns.md](turns.md) §3.1、§4.1。
本文件讲 Godbot 在 dsh 收件箱之上加的三层：

1. **Bot 持久收件箱**（`state.botInbox`，`core/inbox.js`）：`message_bot` 发出的一对一 Bot 请求与回复。
2. **直接投递**（`rt.deliver`，`core/delivery.js`）：群轮次、补投、续跑、系统通知等，直接写入 dsh 收件箱。
3. **群聊轮次投递**（`core/groups.js`）：成员会话的召唤、忙碌时引导、等待者与超时。

设计原则（`core/inbox.js:1-4`）：Bot 间直接交换在唤醒任何 Agent 之前先写入团队存储；dsh 收件箱只是暂存区，认领或出现在日志里都**不算**引擎确认。

## 1. 持久收件箱的数据模型

`state.botInbox[exchangeId] = row`（`core/inbox.js:52-54`），随 `state.json` 一起保存（`rt.save({required:true})`，`core/inbox.js:64`）。

| 字段 | 含义 |
|---|---|
| `id` | = `args.exchangeId` |
| `conversation` | 收件人对话的键 = 该对话**第一个分段**的 session ID（`keyOf`：`ownConversations(bot).find(c => c.parts.includes(part)).parts[0] ?? part`，`core/inbox.js:67-68`） |
| `sequence` | 同一对话内单调递增：`1 + max(同对话已有行的 sequence)`（`core/inbox.js:152-157`） |
| `at` | 创建时间 |
| `args` | 完整投递参数（`fromId`、`toId`、`sessionId`、`fromPart`、`text`、`files`、`length`、`role`、`steer`、`exchangeId`、`title`、`workIntent`、`opensConversation`、`audience`、`addressed`、`initiator`、`replyTo`、`work`） |
| `state` | `queued` → `staged`/`sending` → `accepted` → `replied`；或 `blocked`、`stopped` |
| `reason` | blocked 原因码 |
| `retryAt` / `failures` | 退避重试 |
| `check` | 计划复核时间 |
| `attempt` | `{token, sessionId, messageId?, turn?, native?, steered?, provider?, legacy?}` |
| `acceptedAt` / `repliedAt` | |
| `resume` | 重启续跑：`{id:'resume/<rowId>/<token|turn>', acceptedAt, sessionId, turn, tokens[], approval?, joined?, questionReplies?, goalId?}`（`core/inbox.js:368-375`） |
| `done` | 回复行已完成 |
| `fullText` | 合并后的全文（超长时） |
| `progress` | `{at, text≤500, blocked}`，执行方汇报的进度（`core/inbox.js:732-752`） |

对外状态（`publicStatus`，`core/inbox.js:35-41`）：`staged`/`sending` 显示为 `queued`；终态集合 `terminal = {replied, stopped}`（`core/inbox.js:21`）。
状态行：Queued / Engine accepted / Blocked (code) / Replied / Stopped（`core/inbox.js:42-48`）。

谓词（`core/inbox.js:69-76`，MUST 等价）：

- `available(row)` = 不在准入中，且 state=`queued`，或 state=`blocked` 且有 `retryAt`。
- `awaiting(row)` = 无 `acceptedAt` 且非终态。
- `active(row, sid, turn)` = `row.attempt.sessionId === sid && row.attempt.turn === turn`。
- `forSession(row, sid)` = 尝试会话是 sid，或 sid 所在对话键等于行的对话键。

## 2. 入队（`enqueue`，`core/inbox.js:159-188`）

1. 不可写（停止中或只读宿主）MUST 抛错。
2. 替换已有行（合并，§3）时，旧行必须仍是当前行、可用、且未 accepted，否则返回 undefined（调用方改发新行）。
3. 建行（或以旧行为底、args 替换、state=queued），清 reason/retryAt/failures；绑定 `request_id` 记录（turns.md §10）；可选开 work（`openWork`，不单独保存）。
4. 标记准入中，写入并**必须落盘**；落盘失败则回滚（恢复旧行或删除，丢弃 work，解除 request_id 绑定）并抛错。
5. 调度泵（§4.1）。

`message_bot` 的入队前路由（`core/tools.js:350-424`）：
- `steer` 请求位 = `when !== 'queue' && !toUser`（`core/tools.js:366`）；对话路由器再决定是否真的允许引导（只有同一 work 或活跃度匹配的已有对话，`core/conversation-routing.js:145-223`）。
- 回执文案包括 “For X in …”、回复会回到本对话、合并提示、“Its other work continues in …”（`core/tools.js:384-389`），最后由 `inboxReceipt` 加上 `<状态> · message <id> · queue #<seq>. Recipient conversation <sid>.`（`core/inbox.js:198-203`）。

## 3. 未读合并（`unread`，`core/inbox.js:190-196`）

同一发送方给同一收件人对话再发请求时，若存在一行同时满足以下全部条件，则**把新文本追加到旧行**（`旧全文 + "\n\n" + 新文本`），沿用旧 exchangeId，回执说明 “Your update was added to the earlier unread message.”（`core/tools.js:370-405`）：

- 对话键相同、role=request、`available`、未 accepted、无 `resume`；
- `fromId`、`fromPart` 相同；audience=user 与否相同；旧行若是引导请求则新请求也必须是引导；
- 来源（initiator）的 `kind/rootKind/actor/unattended/readOnly` 全部相同（`sameOrigin`，`core/inbox.js:29`）；
- 属于同一 work（`sameWork`，`core/handoffs.js:282`）；
- 文本相关（`relatedBotMessages`，`core/conversation-routing.js`）。

仅当发送方没有指定原始对话、`work_intent !== 'delegate'`、没有 `work_item_id` 时才尝试合并（`core/tools.js:370`）。合并文本超长时以文件附件发送（`attachLong`）。

## 4. 投递泵

### 4.1 调度（`schedule` / `pump`，`core/inbox.js:78-87`、`557-577`）

- 单一定时器，取最早到期时间；`unref`。
- `pump`：对每行，若 `check` 到期则启动复核（`reconcile`），否则按 `check` 调度。对每个对话，取**sequence 最小的 awaiting 行**；该行可用、且该对话没有启动复核中的行时，若 `retryAt` 未到则按时调度，否则启动 `offer`。
- 同一对话同时只有一个 offer worker（`launch` 以对话键去重，`core/inbox.js:540-555`）；同一行同时只有一个复核。worker 结束后若行的 state/retryAt/check 变化则再调度。

**排序保证（MUST）**：同一收件人对话内，后入队的请求在前一个请求被引擎接受（accepted）之前不会被投递。不同对话之间并行。

### 4.2 投递 `offer(row)`（`core/inbox.js:205-282`）

1. 行不可用或宿主关闭 → 返回。收件人或发送方 Bot 已删除 → `stop`。
2. 解析目标会话：对话当前分段（跟随换段），已归档对话自动重开（`botConversationForPart`）；失败 → `blocked(code, retry)`，码不合法时用 `DELIVERY_UNAVAILABLE`（`codeOf`，`core/inbox.js:31-34`）。
3. 目标正在换段、Bot 正在开新对话、存在原生终端租约、或（非续跑行且）会话在重启恢复中 → 1 s 后再试（`core/inbox.js:233-237`）。
4. **Agent running**：行带 steer → 尝试引导（§4.3）；否则什么也不做，等 idle 时再投（`core/inbox.js:239-242`）。Agent 状态既非 running 也非 idle → 返回。
5. 本机 CLI 收件箱忙 → 1 s 后再试。
6. Bot 处于“输入前就会被拒”的阻塞（`refusedBeforeInput`，`core/inbox.js:22-27`）且阻塞晚于行创建、且该行尚未失败过 → `blocked(code, retry)`，不发请求（`core/inbox.js:249-256`）。
7. 确保能力；读取当前路由，缺失 → `MODEL_UNAVAILABLE`；推理强度不支持时刷新强度目录；`llm.prepareCall(route, 20 s)` 预热（`readinessTimeout`，`core/inbox.js:20`、`257-261`）。
8. 再次确认可用且 Agent idle。生成 token；续跑行的正文改为 `resumeText(row.resume) + ' Continue the work associated with message <id> in this conversation.'`，带 `resumed/resumeOf/restartOfTurn/joined`，不带附件（`core/inbox.js:265-267`）。
9. `relayMessage({...args, inboxAttempt: token})`；state=`staged`，attempt=`{token, sessionId, messageId}`，**先落盘**再 `agent.followup`（续跑行用 `sendRestartContinuation`）（`core/inbox.js:268-277`）。
10. 任何异常且行仍可用（或 staged 但尚未被认领）→ `blocked(code, retry)`。

退避（`blocked(..., {retry:true})`，`core/inbox.js:98-115`）：`failures++`，`retryAt = now + min(30 s, 1 s × 2^min(failures-1, 5))`。`check:true` 时 5 s 后复核。

### 4.3 引导 `steer(row, sid)`（`core/inbox.js:284-324`）

只有**本机 Codex 会话的活跃原生回合**能接受收件箱引导：

- 必须有 live 回合，且 `rt.codexInboxTarget(sid)` 返回目标（`rt/local-agents.js:1195`）；来源变化不能影响任何执行策略规则（`governance.allowInboxSteer`，`core/governance.js:259-268`）；行不能带文件或图片。
- 否则直接返回，行保持 queued，等回合结束（**模型路由的 Bot 不接受收件箱引导**，Bot 间请求总是新开一个回合）。
- 满足时：state=`sending`，attempt 记 `{turn, native: binding, steered:true}`，落盘；回合未变且仍允许 → `target.send(rowId, message)`，成功 → `accept`；若此时回合已变，立即复核。送达未知（`deliveryUnknown`）→ `blocked('ENGINE_RECEIPT_UNKNOWN', check)`。其余失败 → 重置为 queued 且 `steer=false`（以后只按排队投递）。

### 4.4 确认送达（`llm/stream` 监听，`core/inbox.js:579-645`）

对 Bot Session 的非辅助模型请求过滤消息（MUST）：

- 非 relay 或无 exchangeId 的消息保留。
- 无 `inboxAttempt` 的 relay：仅当对应行不是旧版输入，或旧版行已 accepted 且不是 Codex 路由时保留。
- 有 `inboxAttempt`：没有行 → 删除；token 不是当前尝试 → 只有属于 `resume.tokens` 才保留；行已 accepted → 保留；行不是 staged 或不是本会话本回合的活跃尝试 → 删除；否则这就是本次投递。

即：被拒绝或过期的投递尝试即使已经写进日志，也 MUST 从后续模型输入中剔除。

找到本次投递时：state=`sending`，记 provider，落盘；以过滤后的消息发起流（附 `INBOX_DELIVERY` 回调供本机 CLI 适配器使用：`starting`、`accepted`、`refused`）。流中：
- `finish` 且 error、码属于 `refusedBeforeInput` → `blocked(code, retry)`；
- 非 Codex 路由，出现 `text-delta` / `reasoning-delta` / `tool-call-delta` / `usage` 或非中止非错误的 `finish` → `accept`。

`accept`（`core/inbox.js:117-131`）：state=accepted，`acceptedAt`（续跑沿用原值），清 reason/retry/check/failures/fullText；回复行把对应结果标为已读（`takenWork`）。

### 4.5 回合结束与停止（`core/inbox.js:647-692`、`771-777`）

- `agent/inbox/claimed`：staged 行的 token 匹配 → 记 `attempt.sessionId/turn`（用于后续 `active` 判定）。
- `agent/status` idle：该会话所有 staged 行立即复核。
- `model/selection` 事件：唤醒该 Bot 的收件箱（把可用行的 retryAt 置为现在）。
- `turn/end`，对本会话本回合活跃且未终结、未 done 的行：
  - 结果为 stopped → `stop`（丢弃 work）。
  - 重启切断 → 加入启动复核，5 s 后复核。
  - accepted 的回复行 → `done`。
  - staged 且 error → `blocked(code, retry)`（引擎拒绝了，可重投）。
  - sending 且非引导：未绑定原生会话的 Codex 路由 error → 重试；否则 `blocked('ENGINE_RECEIPT_UNKNOWN', check)`。
  - accepted 的请求行、未 completed：steer 切断（`godbot/steer`）忽略；否则 `blocked(errorCode 或 'REPLY_UNKNOWN')`（**不重试**，因为引擎已经做过）。
- `stopBotInbox(botId, sid)`：该对话中收件人为该 Bot、未 done、未终结的行全部 `stop`。

### 4.6 回复（`queueReply`，`core/inbox.js:694-717`）

请求行必须已 accepted 且未终结。回复行 ID = `reply/<requestId>`（已存在则视为成功，**幂等**）。发送方已删除 → 请求行 stop。否则关闭 work，建回复行（`fromPart` = 执行方会话，目标 = 请求的 `senderPart` 或发送方私聊，role=reply，`replyTo`，可带文件），请求行置 `replied`，落盘并调度。回复行同样经泵投递，因此 Bot 收到的回复也遵守对话内顺序。

回合结束路由中，收件箱管理的 exchange 只有在行为 accepted 且回合 completed 时才回答；audience=user 的请求只置 replied（turns.md §6 第 16 步）。

## 5. 复核与重启（`boot`、`reconcile`、`settleRecovered`）

### 5.1 启动（`core/inbox.js:329-360`）

- 把旧版 `inflight.json` 中符合条件的 Bot 投递（`legacyEntry`：有 fromId、exchangeId，role ∈ {request, reply}，不在群里，非 deferred/resumed/retried，`core/inbox.js:326-327`）迁移为 `blocked / CHECKING_LEGACY_DELIVERY / attempt.legacy` 的行并立即复核。
- 有 attempt、未 done、处于 staged/sending/accepted（或 blocked+accepted+REPLY_UNKNOWN）的行加入启动复核。启动复核未完成时，该对话不投递新行（`core/inbox.js:563`、`573`）。

### 5.2 复核 `reconcile(row)`（`core/inbox.js:391-498`）

目标会话在换段或有原生终端 → 5 s 后再查。Agent running 且（旧版、或非原生、或已 accepted）→ 5 s 后再查。

- **旧版或 staged 行**：读完整历史（读不到且旧版 → `ENGINE_RECEIPT_UNKNOWN`）。找不到认领它的回合，或该回合以 `refusedBeforeInput` 类错误结束且没写文本 → 从 dsh 收件箱移除残留副本，重置 queued 重投。找到且（completed 或写了文本）→ accept 并 `settleRecovered`；否则 `ENGINE_RECEIPT_UNKNOWN`（回合未结束时继续复核）。
  **注意**：日志中只有一条 `user/message` 只证明 dsh 暂存了它，不算接受（`core/inbox.js:433`）。
- **其他行**：按 token（或引导回合号）找回合。结果 stopped → stop。（已 accepted 或非原生）且 completed → accept + `settleRecovered`。非原生、未 accepted、`refusedBeforeInput` 错误且无文本 → 重试。原生（Codex）行查原生线程历史（`readCodexInboxDelivery`）：看到 → accept；completed 则结算，inProgress 继续复核，其他按可恢复性续跑或 `REPLY_UNKNOWN`。可恢复（最后一个回合且被重启切断或未结束）→ `continueAccepted`。Codex 路由、非原生、未 accepted 的可恢复行 → `DELIVERY_UNAVAILABLE` 重试（适配器在调用 Codex 前已保存线程绑定，未绑定说明没送进去）。其余：已 accepted → `REPLY_UNKNOWN`；否则 `ENGINE_RECEIPT_UNKNOWN`。

### 5.3 已接受请求的续跑 `continueAccepted`（`core/inbox.js:362-389`）

对话未结束、尝试会话仍是对话当前分段时：记 `row.resume`（合并重启上下文 approval/joined/questionReplies/goalId，累积 tokens），清 acceptedAt，重置 queued 且不引导，落盘后调度。下一次 offer 会发续跑消息（§4.2 第 8 步），保持原 exchange。

### 5.4 结算 `settleRecovered`（`core/inbox.js:500-538`）

回合未 completed → `REPLY_UNKNOWN`。回复行 → done。audience=user、或已有指向它的回复行或账本回复、或旧版已回复 → replied。无文本 → `NO_REPLY`。否则 `finishRecoveredInbox`：仍有未回子工作则暂存；否则组装 `answerText`（超长存文件）并 `inboxReply`（`core/turns.js:1689-1696`）。失败时 5 s 后重试，**不得**把原输入放回队列。

## 6. 直接投递的忙碌规则（`rt.deliver`）

`rt.deliver` 不经持久收件箱，直接调用 dsh 原语（turns.md §3.4）。调用方用 `steer` 参数决定：

| 调用方 | steer | 结果 |
|---|---|---|
| 群轮次召唤成员（成员会话忙：有运行回合或子代理） | true | 进入 next-step，被运行中回合在下一步边界读到；等待者立即以 `{working:true}` 结束，轮次继续（`core/groups.js:764`、`800-806`） |
| 群轮次召唤成员（空闲） | false | followup，开新回合 |
| 补投 joined / later、续跑、重发、重试、故障切换 | false | followup |
| 被停止通知（`stop_bot` 的 stopped 消息） | false | followup（被停回合已取消收件箱） |

relay 在运行中回合里被读到后如何归属见 turns.md §5.3。

## 7. 群聊轮次与成员会话

群聊轮次本身（`runRound`、发言顺序、批次、空闲限流）属于团队业务（P4），这里只规定与回合引擎的接口。

### 7.1 发言顺序（`callIn` / `startable`，`core/groups.js:867-902`）

- 轮次有 `slots`：`{id, name, status: waiting|speaking|…, ordered?, by?, batch, note, workOrigin}`。
- 有序召唤（用户普通消息，人人轮流回答）插在**仍在等待的有序召唤之前**，彼此保持顺序；无序召唤（@ 点名、Bot 召唤）追加到末尾、成员空闲即可开始。
- 已在等待的成员只召唤一次，用最新的 note；有序召唤会把它移到有序队列中，其他召唤让它立即可开始（`ordered=false`）。
- `startable`：成员本轮没有在发言的 slot；有序 slot 还要求排在它前面的有序 slot 都不在等待或发言。

### 7.2 单个成员回合 `roomTurn`（`core/groups.js:751-823`）

1. 新 exchangeId；记入 `round.started`；记录投递前的读位置 `room.seq`。
2. 投递前判定忙碌：成员会话有 live 回合或子代理。
3. 注册等待者 `rt.roomWaiters[exchangeId] = {sessionId, botId, roomId, resolve, fail, touch, work, say, approval, failoverInput, workOrigin}`。
   - `touch` 重置无响应计时 `ROOM_REPLY_TIMEOUT_MS = 240 000`（`core/constants.js:39`），到时 `{missed:true}`；
   - `work`（成员调用非团队工具）启动 `ROOM_WORK_GRACE_MS = 15 000` 宽限（`core/constants.js:98`），到时 `{working:true}`（轮次不再等它）；
   - `approval` 立即 `{approval:true}`（成员等审批时让出位置，approvals.md §3.3）。
4. `deliver({role:'room', roomId, exchangeId, note, text, images, files, steer: busy, initiator, askedBy?})`。成功后成员读位置前移；成员已在等审批 → `approval`；忙 → `resolve({working:true})`。
5. 投递失败：会话丢失则换新群会话（`retireGroupSession`），等待者 `fail({code: 'SESSION_RESET'|'SESSION'})`。
6. 结果：字符串（回复文本，去掉自己名字前缀）、`null`（被中止或轮次停止）、或对象（missed / working / approval / failure）。

回合结束路由对 role=room 的处理见 turns.md §6 第 17 步：等待者存在 → resolve/fail；不存在（轮次已离开）→ 迟到回复或迟到失败发到群里。

### 7.3 等待者辅助

- 任何成员会话事件 → `touchRoomTurn`（`core/turns.js:1068`、`core/groups.js:832`）。
- 换段后，等待者也按（成员, 群）匹配新会话（`waitersOf`，`core/groups.js:827-831`）。
- 团队工具（`TEAM_TOOLS`）不算“开始干活”（`core/groups.js:839-851`）。
- 用户在轮次进行中给群发的纯文本消息被移出群自身会话收件箱、立即写入群记录，并召唤该消息本应召唤的成员（`drainRoomInbox`，`core/groups.js:930-965`）；含图片、文件或会话引用的消息及其后的消息留给下一轮。

## 8. 歧义与风险

1. **收件箱引导只对 Codex 原生回合生效**：`message_bot` 的 `when:'now'` 文档说“can steer a related live Codex turn”（`core/tools.js:259-263`），模型路由 Bot 永远排队。Go 版若让自带循环支持引导，会改变行为，需登记。
2. **accepted 请求失败后 blocked 不重试**：`REPLY_UNKNOWN` / 错误码的 accepted 请求没有自动出路，只能由用户停止或后续人工处理（`core/inbox.js:686-689`）。
3. **`ENGINE_RECEIPT_UNKNOWN` 的复核依赖读完整历史**：长会话可能超过 20 s 超时，行会一直复核。
4. **对话键是第一个分段 ID**，但会话列表中“对话 ID”由 `ownConversations` 按 `endsConversation` 切分（`core/threads.js:10`、`31-45`）；新会话（manual）边界之后是新的对话键。Go 版存储 MUST 保留这一切分规则。
