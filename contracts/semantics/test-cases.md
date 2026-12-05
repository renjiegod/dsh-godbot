# 语义用例清单（test-cases）

每条用例：**前置** / **动作** / **预期**（可观察的事件、状态或 API 结果）/ **出处** / **覆盖**。
覆盖一栏：`覆盖：<测试>` 表示现有测试已断言该规则；`部分：<测试>` 表示现有测试走到了这条路径但没有断言全部预期；`缺口` 表示没有测试。
测试路径相对 `test/`；e2e 用例写作 `e2e:<ID>`（`test/e2e/cases/<ID>.mjs`），括号里是该用例的 `note()` 标识或等待文案。

Go 版落地建议：`SEM-TURN-*`、`SEM-CANCEL-*` 的 [dsh] 行为在内置 Agent 循环的单元测试中实现；其余在回合引擎的集成测试（假模型 + 假时钟 + `GODBOT_TEST=1` 故障点）或 e2e 中实现。

## 1. 回合循环 [dsh]（SEM-TURN）

**SEM-TURN-001 一个回合的事件顺序**
- 前置：Agent idle，假模型回一段纯文本。
- 动作：`prompt({mode:'queue'})`。
- 预期：日志依次为 `turn/start{turn:n}`、`agent/inbox/spliced{target:'next-turn',removedCount:1}`（无 outcome）、`step/start{turn,step:1}`、`user/message`、`request/header`、`assistant/message`、`step/end`、`turn/end{reason:{kind:'completed'}}`；`agent/status` 依次 running → idle，各一次。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:333-439`；`dsh/dsh-agent-loop/src/inbox.ts:106-112`。
- 覆盖：部分：`e2e:TURN-OUTCOMES`（persisted-turn-outcomes，只断言结果）。无顺序断言，缺口。

**SEM-TURN-002 排队消息不合并**
- 前置：回合 A 运行中（假模型阻塞）。
- 动作：再 `prompt` 两条 queue 消息 Q1、Q2，然后放行 A。
- 预期：A 结束后依次出现回合 B（只含 Q1 的 `user/message`）与回合 C（只含 Q2）；B、C 之间 `agent/status` 不回到 idle。
- 出处：`dsh/dsh-agent-loop/src/inbox.ts:110`；`agent.ts:433-438`。
- 覆盖：部分：`e2e:BOT-RESTART-RESUME`（QUEUED-FIXTURE 在续跑之后单独回答）。

**SEM-TURN-003 引导消息并入下一步**
- 前置：回合运行中，第 1 步调用一个慢工具。
- 动作：工具运行时 `steer` 两条 S1、S2。
- 预期：同一回合第 2 步的 `user/message` 依次为 S1、S2；没有新回合。
- 出处：`dsh/dsh-agent-loop/src/inbox.ts:109`；`agent.ts:401-406`。
- 覆盖：缺口。

**SEM-TURN-004 idle 时引导会顺带认领最老的排队消息**
- 前置：Agent idle，next-turn 中有 Q1（以不唤醒方式放入）。
- 动作：`steer(S1)`。
- 预期：新回合第 1 步的 user 消息为 S1 后接 Q1。
- 出处：`dsh/dsh-agent-loop/src/inbox.ts:106-110`；`agent.ts:184-186`。
- 覆盖：缺口（行为为代码推论，见 turns.md §12 第 2 条）。

**SEM-TURN-005 取消后到达的唤醒输入改投 next-turn**
- 前置：回合运行中。
- 动作：`cancel({kind:'user'},{keepInbox:true})` 后、驱动收尾前 `steer(S)`。
- 预期：S 出现在 next-turn；当前回合 `turn/end{aborted,{kind:'user'}}`；随后由锁存的唤醒开新回合处理 S。取消原因为 `disposed` 时不锁存。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:171-178`、`236-245`。
- 覆盖：缺口。

**SEM-TURN-006 没有步数上限；并行工具上限 10**
- 前置：假模型连续 N（> 50）步都返回一个工具调用；某一步返回 12 个工具调用。
- 动作：一次 prompt。
- 预期：回合持续到模型不再调用工具；同时执行的工具调用不超过 10。
- 出处：`dsh/dsh-agent-loop/src/constants.ts:6`；`agent.ts:350-407`。
- 覆盖：缺口。

**SEM-TURN-007 max-tokens 粘滞且不执行该步的工具调用**
- 前置：假模型第 1 步以 max-tokens 结束并带工具调用。
- 动作：prompt。
- 预期：该步的 `assistant/message` 已提交，无对应 `tool/call`；`turn/end{kind:'max-tokens'}`。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:374-379`、`590-593`。
- 覆盖：缺口。

**SEM-TURN-008 pre-step 拒绝**
- 前置：注册一个返回 `{kind:'reject'}` 的 pre-step。
- 动作：prompt Q1，并在 next-turn 再放 Q2。
- 预期：`turn/end{kind:'blocked'}`，无 `step/start`，Q1 没有 `user/message`、也没有 discarded；Q2 不自动运行。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:354-356`；`dsh/dsh-agent/src/runtime-types.ts:257-258`、`320-322`。
- 覆盖：缺口。

**SEM-TURN-009 错误结束后驱动停止**
- 前置：假模型第一次返回不可重试错误；next-turn 有 Q2。
- 动作：prompt Q1。
- 预期：`turn/end{kind:'error', error:{code,…}}`；Q2 直到下一次唤醒才运行。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:274-286`、`415-424`。
- 覆盖：缺口。

**SEM-TURN-010 request-error 重试不重复追加用户消息**
- 前置：注册 `agent/request-error` 第一次返回 `{kind:'retry'}`；假模型第一次失败第二次成功。
- 动作：prompt。
- 预期：同一步出现 `assistant/attempt` 后再出现 `assistant/message`；`user/message` 只有一条。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:548-569`。
- 覆盖：缺口。

**SEM-TURN-011 空内容续跑的准入**
- 前置：上一回合以 `RATE_LIMIT` 结束、Agent idle。
- 动作：`prompt({mode:'queue', content:[]})`；另测 steer 模式、上一回合 completed 时的同样请求。
- 预期：第一种被接受，生成 `source.kind:'retry'` 的空 `user/message`；其余被拒（`gateway/bad-request` 或续跑不可用错误）。
- 出处：`dsh/dsh-api-session-controller/src/continuation.ts:9-49`；`commands.ts:324-338`。
- 覆盖：缺口。

**SEM-TURN-012 prompt 模式**
- 前置：Agent running。
- 动作：`prompt({mode:'steer'})`；`prompt({mode:'queue'})`。
- 预期：前者进入 next-step（`spliced.target='next-step'`），后者进入 next-turn；没有 `followup` 模式。
- 出处：`dsh/dsh-api-session-controller/src/commands.ts:373-374`；`types.ts:323-337`。
- 覆盖：缺口。

**SEM-TURN-013 prompt requestId 去重**
- 前置：以 requestId R 发过一条 prompt，且它已被认领（甚至已被删除）。
- 动作：同一会话再发 requestId R。
- 预期：返回 `{accepted:true}`，日志不新增 `spliced` 或 `user/message`。
- 出处：`dsh/dsh-api-session-controller/src/commands.ts:389-413`。
- 覆盖：缺口。

**SEM-TURN-014 updateQueue steer 的前提**
- 前置：A：Agent running，next-turn 有用户项 X；B：Agent idle。
- 动作：`updateQueue(X,{kind:'steer'})`。
- 预期：A 中 X 从 next-turn 移到 next-step；B 返回 `session/steer-unavailable`。客户端“回车引导”对 `steer-unavailable`、`queue-item-not-found` 视为完成。
- 出处：`dsh/dsh-api-session-controller/src/commands.ts:492-513`；`client/enter-steer.js:24-38`。
- 覆盖：缺口（无 `enter-steer` 单元测试）。

**SEM-TURN-015 `turnOutcome` 映射**
- 前置：无。
- 动作：对 turns.md §2.3 表中每种 reason 调用归一化。
- 预期：status / cause / code 与表一致。
- 出处：`shared/turn-outcome.js:15-35`。
- 覆盖：部分：`e2e:TURN-OUTCOMES`（只覆盖 stopped、LOCAL_AGENT_INTERRUPTED、completed）。

**SEM-TURN-016 `restartInterrupted` 判定**
- 前置：无。
- 动作：判定 `interrupted`、`aborted/disposed`、`error/INTERRUPTED`、`aborted/user`、`error/LOCAL_AGENT_INTERRUPTED`。
- 预期：前三者为真，后两者为假；`legacyNativeClose` 只对固定文案的 `LOCAL_AGENT_INTERRUPTED` 为真。
- 出处：`shared/turn-outcome.js:5-11`。
- 覆盖：缺口。

**SEM-TURN-017 追加（inject）不唤醒**
- 前置：A：Agent idle；B：回合运行中，第 1 步调用一个慢工具。
- 动作：A、B 各 `inject` 一条 N；A 随后再 `followup` 一条 Q。
- 预期：A：inject 后不开回合、无 `agent/status`；Q 唤醒的回合首步依次认领 N 与 Q（next-step 在前），两条 `user/message` 同在第 1 步。B：N 并入同一回合第 2 步，不开新回合。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:188-190`、`227-231`；`dsh/dsh-agent-loop/src/inbox.ts:106-110`。turns.md §3.1、§13.1。
- 覆盖：缺口。

**SEM-TURN-018 回合号从日志延续**
- 前置：会话日志最后一个回合为 n（含以 `interrupted` 修复结束的回合），宿主重启。
- 动作：再开一个回合。
- 预期：`turn/start{turn:n+1}`；回合号不因重启归零或跳号，`exchangeTurns`、`inflight` 等按回合号引用的记录仍指向正确回合。
- 出处：`dsh/dsh-agent-loop/src/index.ts:568-577`（`turnBoundaryOf(session).lastTurn`）；`agent.ts:340-342`。
- 覆盖：部分：`e2e:BOT-USER-FOLLOWUP`（`followupTurn === delegatedTurn + 1`，未跨重启）。

## 2. 取消与中断（SEM-CANCEL）

**SEM-CANCEL-001 dsh Stop 保留收件箱但不续跑**
- 前置：回合运行中，next-turn 有 Q。
- 动作：`sessionController.cancel`。
- 预期：`turn/end{aborted,{kind:'user'}}`；Q 仍在 next-turn 且不运行，直到下一次带唤醒的输入。
- 出处：`dsh/dsh-api-session-controller/src/commands.ts:526-540`；`dsh/dsh-agent-loop/src/agent.ts:192-202`、`413`。
- 覆盖：缺口。

**SEM-CANCEL-002 `stop-chat` 丢弃排队输入并停止**
- 前置：Bot 私聊回合运行中，又排队一条用户消息 D。
- 动作：团队通道 `stop-chat {botId}`。
- 预期：返回 true；`turn/end` 的结果为 stopped（cause `user`）；D 被 discarded，不会运行，也不在 `inflight.json` 中；该对话的收件箱行变为 stopped。
- 出处：`core/turns.js:465-482`；`core/resume.js:348-352`；`core/inbox.js:771-777`。
- 覆盖：覆盖：`e2e:BOT-RESTART-RESUME`（STOPPED / DISCARDED-FIXTURE）；`e2e:BOT-USER-FOLLOWUP`（`delivery.state === 'stopped'`）。

**SEM-CANCEL-003 `stop-chat` 的返回值**
- 前置：A：会话不属于该 Bot；B：无运行回合、无子代理、但有未终结收件箱行。
- 动作：`stop-chat`。
- 预期：A 返回 false 且不做任何事；B 返回 true，收件箱行 stopped，不调用 cancel。
- 出处：`core/turns.js:467-475`。
- 覆盖：缺口。

**SEM-CANCEL-004 取消时的工具结果**
- 前置：一步中两个工具，第一个已开始，第二个尚未开始。
- 动作：取消。
- 预期：第一个的 `tool/result` 错误码 `ABORTED`（工具体运行完毕）；第二个合成 `tool/call`+`tool/result`，码 `ABORTED_BEFORE_DISPATCH`。
- 出处：`dsh/dsh-tools/src/pipeline.ts:254-288`；`dsh/dsh-tools/src/batch.ts:271-280`。
- 覆盖：缺口。

**SEM-CANCEL-005 流被截断时保存前缀**
- 前置：模型已流出部分文本。
- 动作：取消。
- 预期：`assistant/message{interrupted:true}` 含已流出的前缀，不含工具调用；无可见内容时为 `assistant/attempt`。
- 出处：`dsh/dsh-agent-loop/src/agent.ts:505-531`。
- 覆盖：缺口。

**SEM-CANCEL-006 `stop_bot` 工具**
- 前置：Main Bot M、成员 W 运行中，W 收件箱有待处理行。
- 动作：M 调用 `stop_bot{bot:W, reason}`；另测非 Main 调用、停自己、W 未运行。
- 预期：W 回合以 hook `godbot/stopped` 取消（结果 stopped）；W 的收件箱行 stopped；W 新回合收到 role=stopped 的消息（头 `[Stopped by M]`），其回复回到 M。其余三种被拒并给出对应文案。
- 出处：`core/tools.js:429-455`；`core/delivery.js:34`；`core/turns.js:636`。
- 覆盖：缺口。

**SEM-CANCEL-007 停止群成员回合**
- 前置：成员会话正在回答 exchange E；另一情形：E 的召唤还在成员收件箱里。
- 动作：`stopRoomTurn(sid, E)`。
- 预期：前者以 `godbot/stopped` 取消，回合结束后不向群发回复；后者从收件箱移除该消息。两者都停止该会话的子代理。
- 出处：`core/turns.js:448-461`、`1559-1570`。
- 覆盖：缺口。

**SEM-CANCEL-008 私聊引导立即切断模型调用**
- 前置：Bot 私聊回合在模型阶段（`step/start` 后、`assistant/message` 前），无运行中工具。
- 动作：用户把排队消息引导进来（next-step 插入 user 消息）。
- 预期：回合以 hook `godbot/steer` 取消（`turnOutcome` = interrupted/steered）；该消息位于 next-turn 队首并立即开启新回合；新回合沿用旧回合的触发源与 joined（carry），旧回合不回复任何人。
- 出处：`core/steer.js:53-73`、`228-276`；`core/turns.js:1377-1385`、`1133-1153`、`1425-1428`。
- 覆盖：部分：`e2e:BOT-USER-FOLLOWUP`（steered-private-bot-chat）。

**SEM-CANCEL-009 不切断的情形**
- 前置：A：私聊回合有运行中工具；B：群成员会话在模型阶段；C：Bot 正在私聊换段。
- 动作：同 008。
- 预期：都不取消；引导在下一步边界被读到。
- 出处：`core/steer.js:26`、`56-60`。
- 覆盖：缺口。

**SEM-CANCEL-010 引导时前台 shell 转后台**
- 前置：私聊回合中前台 `bash` 命令运行中（非 `run_in_background`）。
- 动作：用户引导。
- 预期：约 1 s 宽限后该工具调用返回 `{kind:'promoted', jobId, cwd, timeoutMs, output}`，本步结束；命令结束后会话收到 `source.kind:'tool-jobs'` 通知（idle 则开新回合，否则 inject）；若期间 `job_kill` 了该作业则不通知。
- 出处：`core/steer.js:98-129`、`150-207`、`260-267`。
- 覆盖：缺口。

## 3. 回合跟踪与结束路由（SEM-ROUTE）

**SEM-ROUTE-001 请求的回复回到发送方**
- 前置：Bot A 用 `message_bot` 请求 B（reply_to me）。
- 动作：B 的回合完成并写出文本 T。
- 预期：A 收到 role=reply、`replyTo` = 请求 exchangeId 的消息，正文为 T；B 私聊中该回合被隐藏（回合号在 `state.exchangeTurns[sid]`）。
- 出处：`core/turns.js:690-700`、`1538-1557`、`61-109`。
- 覆盖：部分：`e2e:BOT-MESSAGE-ROUTING`（conversation-routing）、`e2e:BOT-HANDOFF-ROUTING`。

**SEM-ROUTE-002 失败通知**
- 前置：同 001，B 的回合以 error（code X）结束。
- 动作：回合结束。
- 预期：A 收到 “B could not answer your message: its model call failed (X …). Tell the user if it matters; do not retry right away.”；B 的 `bot.failures[sid]` 记录该失败。
- 出处：`core/turns.js:1524-1529`、`883-895`。
- 覆盖：缺口。

**SEM-ROUTE-003 被停止且无文本**
- 前置：同 001，B 的回合被停止且未写文本。
- 预期：A 收到 “B was stopped before it could answer your message.”。
- 出处：`core/turns.js:1529-1533`。
- 覆盖：缺口。

**SEM-ROUTE-004 完成但无文本**
- 前置：B 的回合 completed、无文本、B 不拥有任何等待中的 work。
- 预期：A 什么也收不到。
- 出处：`core/turns.js:1524-1534`。
- 覆盖：缺口。

**SEM-ROUTE-005 audience=user 不回发送方**
- 前置：A 以 `reply_to:'user'` 请求 B。
- 预期：B 在自己私聊中回答（回合不隐藏）；A 收不到回复；收件箱行置 replied。
- 出处：`core/turns.js:631-633`、`1541-1544`。
- 覆盖：缺口。

**SEM-ROUTE-006 中途到达的请求被补投**
- 前置：B 回合运行中（已 opened），C 的请求 R 到达 B 同一会话。
- 动作：B 回合 completed。
- 预期：R 加入 joined；回合结束后以 `deferred:true` 重新投递给 B（头 `[Message from C · you read it during your last task; answer it now]`），新回合回答 C；C 不会收到 B 原回合的文本。
- 出处：`core/turns.js:1267-1276`、`1583-1609`；`core/delivery.js:27`。
- 覆盖：缺口。

**SEM-ROUTE-007 失败或中止时的 joined**
- 前置：同 006，但 B 回合以 error 结束；另测群召唤类 joined。
- 预期：C 收到失败通知（不补投）；群召唤 joined 改为发迟到失败到群；被停止的群召唤跳过。
- 出处：`core/turns.js:1588-1596`。
- 覆盖：缺口。

**SEM-ROUTE-008 其他工作的结果作为 later**
- 前置：B 回合在做 work W1，W2 的结果（不要求回复）中途到达。
- 预期：回合结束后结果以 `deferred:true` 投回 B 的同一会话（换段后投到后继分段），单独开回合继续 W2。
- 出处：`core/turns.js:1263-1266`、`1429-1445`、`1045-1056`。
- 覆盖：缺口。

**SEM-ROUTE-009 回合开始前到达的 relay 认领下一回合**
- 前置：B idle。
- 动作：投递 relay R；观察 `user/message` 先于 `turn/start` 处理的情形。
- 预期：R 存为 pending，并在下一 `turn/start` 成为触发源。
- 出处：`core/turns.js:1258-1261`、`1126-1132`。
- 覆盖：缺口。

**SEM-ROUTE-010 工具调用写成文字时重试一次**
- 前置：模型回复含 `<tool_call><function=…>` 文本、无真实调用、回合 completed。
- 预期：同一触发源以 `retried:true` 重投，正文为 `RETRY_TEXT`，头 `[Your last reply wrote a tool call as text, so nothing ran]`；原回合不回复。第二次仍如此 → 不再重试，回复为剥离标签后的文本（为空则固定句）。
- 出处：`core/turns.js:125-137`、`170`、`1492-1519`；`core/delivery.js:28`。
- 覆盖：缺口（`writesToolCall` 无单元测试）。

**SEM-ROUTE-011 群召唤里只承诺不动手**
- 前置：群召唤回合 completed、0 工具、文本匹配“收到，我先排查…”、未 @ 成员。
- 预期：承诺文本先发到群；以 `RETRY_PROMISE_TEXT` 重投一次；重试回合回复 `[PASS]` 时仍把结果交回。非群召唤触发源不触发。
- 出处：`core/turns.js:171`、`198-199`、`1497-1509`、`1392`。
- 覆盖：缺口。

**SEM-ROUTE-012 输出上限截断的标注**
- 前置：回合以 max-tokens 结束；A：写了文本 T；B：什么都没写。
- 预期：A 的回复为 `T` + 空行 + `[cut off at the model's output limit; the answer is not complete]`；B 为 `[cut off at the model's output limit before it wrote anything]`；诊断记 `MAX_TOKENS`。
- 出处：`core/turns.js:178-182`、`1464-1475`、`1514-1519`。
- 覆盖：缺口。

**SEM-ROUTE-013 失败归一化**
- 前置：错误 `{code:'AUTH', status:403, message:'… content policy …'}`；另一 `{code:'AUTH', status:401, message:'sk-…'}`。
- 预期：前者 code=`CONTENT_POLICY`、保留清洗后的 message；后者 message 为空；request id 从 message 中解析。
- 出处：`core/turns.js:33-54`。
- 覆盖：缺口。

**SEM-ROUTE-014 阻塞失败与解除**
- 前置：Bot 回合以 `MISSING_CREDENTIAL` 失败。
- 动作：之后设置对应供应商密钥；另测一次 completed 回合。
- 预期：失败后 `bot.blocked={code, provider?, at}`；设置密钥后解除并唤醒收件箱；completed 回合也解除。
- 出处：`core/turns.js:21`、`937-992`、`1483-1491`。
- 覆盖：部分：`e2e:LOCAL-SIGNIN`。

**SEM-ROUTE-015 修复后继续（goOn / Retry）**
- 前置：本机 CLI Bot 回答用户时以 `LOCAL_AGENT_SIGNIN` 失败。
- 动作：在页面登录 CLI；随后再点修复卡 Retry。
- 预期：登录后投递一次 role=continue（头 `[Retry after a failed turn]`）；之后的 Retry 不再投递（`wentOn`）；私聊已有运行回合时不投递。
- 出处：`core/turns.js:966-1019`；`core/delivery.js:38`。
- 覆盖：部分：`e2e:LOCAL-SIGNIN`。

**SEM-ROUTE-016 群轮次等待者**
- 前置：群轮次召唤成员 M（等待者存在）；另一情形等待者已因超时离开。
- 预期：前者等待者收到 M 的回复文本（失败 → fail，中止 → null）；后者回复作为迟到回复发到群（失败 → 迟到失败）。
- 出处：`core/turns.js:1559-1570`；`core/groups.js:751-823`。
- 覆盖：部分：`e2e:BOT-FAILOVER-SECTIONS`（room-reply-diagnostics）、`e2e:E9`（owner-inbox-and-room-routing）。

**SEM-ROUTE-017 重启切断的回合不路由**
- 前置：回合以 `interrupted` 或 `aborted/disposed` 结束。
- 预期：不回复、不发群、不触发故障切换；later 仍会补投。
- 出处：`core/turns.js:1429-1448`。
- 覆盖：部分：`e2e:BOT-RESTART-RESUME`。

**SEM-ROUTE-018 非续跑交接包回合**
- 前置：新分段以非续跑交接包开启。
- 预期：模型不被调用，回复固定为 `HANDOFF_ACK`；该回合在私聊中隐藏、不作为回复文本；同一步若有真实用户输入则回合正常回答且不隐藏。
- 出处：`core/parts.js:1818-1834`；`core/turns.js:697`、`1184-1207`、`1358`。
- 覆盖：部分：`e2e:NEW-SESSION`（each request opens with the one opening）。

**SEM-ROUTE-019 带子工作的回答**
- 前置：A 请求 B；B 在回合中又请求 C（子工作）后结束回合。
- 动作：C 回复，B 读到回复后的回合结束。
- 预期：B 第一回合结束时不回 A（`holdWork` 暂存）；读到 C 的回复后，A 收到 `<B 的话>` + `[Handed back to B for this work]` + `C:\n<C 的结果>`；超过 20 000 字符时作为文件附件。
- 出处：`core/turns.js:1546-1556`；`core/handoffs.js:209-266`。
- 覆盖：部分：`e2e:BOT-HANDOFF-ROUTING`。

**SEM-ROUTE-020 回复投递失败**
- 前置：注入 `rt.deliver` 失败（回复目标会话不可用）。
- 预期：再投一条 “B could not send its reply to you (…); what it had answered:\n…”；该结果在父工作中标 `failed`。
- 出处：`core/turns.js:89-108`；`core/handoffs.js:229-237`。
- 覆盖：缺口。

**SEM-ROUTE-021 放弃等待后的迟到回复**
- 前置：A 等 B，用户放弃等待（`abandonWork`）。
- 动作：B 之后回复。
- 预期：A 先收到 abandoned 回复（头 `[Waiting given up · …]`）；B 的回复带 `[Late answer: …]` 前缀，不再结算工作。
- 出处：`core/handoffs.js:338-365`；`core/turns.js:72-77`；`core/delivery.js:24`。
- 覆盖：缺口。

**SEM-ROUTE-022 删除 Bot 时告知等候者**
- 前置：A 请求 B 尚未回答（运行中、排队中、或在工作树中）。
- 动作：删除 B。
- 预期：A 收到 “B was deleted before it could answer your message.” 恰好一次；B 的子代理被停止。
- 出处：`core/turns.js:664-686`；`core/handoffs.js:394-398`。
- 覆盖：缺口。

**SEM-ROUTE-023 prompt 被拒原因**
- 前置：团队会话的 prompt 准入失败且 `details.reason` 含本地路径或密钥。
- 预期：抛出的错误 message 追加清洗后的原因，`details.reason` 同步；诊断记 `source:'prompt'`。非团队会话原样抛出。
- 出处：`core/turns.js:1648-1687`。
- 覆盖：缺口。

## 4. 故障切换（SEM-FAIL）

**SEM-FAIL-001 错误分类**
- 动作：对 `TIMEOUT`、`HTTP_429`、`status:503`、`ABORTED`、`CONTENT_POLICY`、`UNKNOWN`+“timed out”、`LOCAL_AGENT_ERROR`+“token expired” 分类。
- 预期：timeout、quota、network、无、无、timeout、authentication。
- 出处：`core/failover.js:14-20`、`30-42`。
- 覆盖：缺口。

**SEM-FAIL-002 换备用 Agent 的条件**
- 前置：Bot 策略 `{triggers:['network'], agents:[X]}`；主路由第一次以 `SERVER` 失败。
- 预期：A：未输出任何内容、未调用工具 → 同一步改用 X，结果正常提交，`failoverHistory` 记 `{kind:'agent', status:'switched', from, target:X, trigger:'network'}`。B：已流出文本或本次尝试有工具调用 → 不切换，回合以错误结束。
- 出处：`core/failover.js:190-300`。
- 覆盖：部分：`e2e:BOT-FAILOVER-SECTIONS`（failover-policies、native-primary-result）。

**SEM-FAIL-003 响应截止时间**
- 前置：`timeoutSeconds:1` 且启用 timeout，主路由不响应。
- 预期：1 s 后视为 `TIMEOUT` 并切换（条件同 002）；用户中止则产出 `finish{aborted}`，不切换。
- 出处：`core/failover.js:201-263`。
- 覆盖：缺口。

**SEM-FAIL-004 换备用 Bot**
- 前置：策略 bots:[B2]；用户（person）消息触发的私聊回合失败，单输入、0 工具、无文本。
- 预期：`finishFailoverTurn` 返回 true，原回合不回复；为 B2 新开对话 `Failover · <Bot>`，投递 role=request、audience=user、前缀 `Automatic failover from …`；完成后行状态 completed；原请求若来自 Bot 则其回复送回该 Bot。权限预设不一致、源会话有待审批、或第二条输入被引导进来时不切换。
- 出处：`core/failover.js:302-440`。
- 覆盖：部分：`e2e:BOT-FAILOVER-SECTIONS`（room-handoff、a completed automatic handoff）。

**SEM-FAIL-005 停止取消切换任务**
- 前置：备用 Bot 任务 queued/running。
- 动作：`stop-chat`。
- 预期：任务 stopped，目标回合被停止。
- 出处：`core/failover.js:450-461`；`core/turns.js:472`。
- 覆盖：缺口。

**SEM-FAIL-006 启动时无目标的任务**
- 前置：`failoverHistory` 中有 queued 且无 exchangeId 的任务，重启。
- 预期：恢复完成后该任务 exhausted。
- 出处：`core/failover.js:462-466`；`core/resume.js:726`。
- 覆盖：缺口。

**SEM-FAIL-007 策略校验**
- 动作：保存超过 5 个备用、重复项、`timeoutSeconds` 越界或未启用 timeout、私有 Bot 配备用 Bot。
- 预期：分别报对应错误。
- 出处：`core/failover.js:44-70`。
- 覆盖：部分：`e2e:BOT-FAILOVER-SECTIONS`。

SEM-FAIL-008 至 013 把 `failoverReason` 逐类展开（turns.md §8.3）。每条的输入是一个失败 `{code, status?, message}`，
预期是触发类别或“不切换”。Go 版在 `internal/turns` 以同一张表实现并测试。

**SEM-FAIL-008 timeout 触发**
- 动作：分类 `TIMEOUT`、`ETIMEDOUT`、`HTTP_408`、`HTTP_504`；`status:408`、`status:504`（码为 `HTTP_408`/`HTTP_504` 以外的未知码）；`UNKNOWN`/`LOCAL_AGENT_ERROR`/`TRANSPORT` 带 “timed out”“timeout”“deadline exceeded” 文案；故障切换自己的截止时间失败 `{code:'TIMEOUT', message:'The configured Agent response deadline expired.'}`。
- 预期：全部为 timeout。`SERVER` 带 “timed out” 文案仍为 network（文案只在三种通用码上生效）。
- 出处：`core/failover.js:16`、`26`、`33`、`39`。
- 覆盖：缺口。

**SEM-FAIL-009 authentication 触发**
- 动作：分类 `AUTH`、`MISSING_CREDENTIAL`、`INVALID_CREDENTIAL`、`ACCOUNT_SIGN_IN_REQUIRED`、`ACCOUNT_SIGNED_OUT`、`ACCOUNT_TOKEN_INVALID`、`LOCAL_AGENT_SIGNIN`、`HTTP_401`、`HTTP_403`；未知码带 `status:401`/`403`；`LOCAL_AGENT_ERROR` 带 “Failed to authenticate”“Please run claude login”“token expired”“session has expired” 文案。
- 预期：全部为 authentication。`AUTH` 带 `status:403` 且正文是内容审计（“content policy”“内容审计”）→ 归一化为 `CONTENT_POLICY`，不切换。
- 出处：`core/failover.js:17`、`34-35`、`38`；`src/drivers/external/agent-errors.js:6`（`SIGN_IN_TEXT`）；`core/turns.js:41-54`（`turnFailure`）。
- 覆盖：缺口。

**SEM-FAIL-010 quota 触发**
- 动作：分类 `QUOTA`、`RATE_LIMIT`、`ACCOUNT_QUOTA`、`LOCAL_AGENT_QUOTA`、`HTTP_429`；未知码带 `status:429`。
- 预期：全部为 quota。
- 出处：`core/failover.js:18`、`39`。
- 覆盖：缺口。

**SEM-FAIL-011 network 触发**
- 动作：分类 `TRANSPORT`、`SERVER`、`STREAM_CLOSED`、`MALFORMED_RESPONSE`、`EMPTY_RESPONSE`、`INVALID_RESPONSE`、`PI_AI_ERROR`、`ECONNRESET`、`ECONNREFUSED`、`EAI_AGAIN`、`ENETUNREACH`；`HTTP_500`、`HTTP_502`、`HTTP_599`；未知码带 `status:500`/`503`；故障切换自己的“流没有结果就结束”失败 `{code:'STREAM_CLOSED'}`。
- 预期：全部为 network。`status:504` 为 timeout（状态判断里 408/504 先于 5xx）。
- 出处：`core/failover.js:19`、`27`、`40-41`。
- 覆盖：缺口。

**SEM-FAIL-012 agent 触发**
- 动作：分类 `LOCAL_AGENT_MISSING`、`LOCAL_AGENT_EXIT`、`LOCAL_AGENT_ERROR`、`NO_ADAPTER`、`REGISTRATION_DISPOSED`、`UNKNOWN_MODEL`、`HOSTED_ENGINE_ROUTE`。
- 预期：全部为 agent；但 `LOCAL_AGENT_ERROR` 带超时文案为 timeout、带登录文案为 authentication（文案判断先于码表）。
- 出处：`core/failover.js:20`、`33-36`。
- 覆盖：缺口。

**SEM-FAIL-013 不切换与判定顺序**
- 动作：分类 `ABORTED`、`CONTENT_POLICY`、`CONTENT_REFUSED`；任意码但原始 message 含 “content policy/violation/filter”“内容审计”“内容安全”；`INVALID_REQUEST`、`CONTEXT_WINDOW_EXCEEDED`、`UNKNOWN`（无文案）、`HTTP_404`、无码无状态；`AUTH` 的 message 带 “timed out”。
- 预期：前两组不切换（即使 status 是 429/5xx）；第三组不切换；最后一项为 authentication（`turnFailure` 清空 AUTH 的 message，文案判断不生效）。判定顺序 MUST 为：排除 → 超时文案 → 登录文案 → 码表（五类互不相交）→ 401/403 → 429 → 408/504 → 5xx 与 `HTTP_5xx`。
- 出处：`core/failover.js:30-42`；`core/turns.js:41-54`。
- 覆盖：缺口。

## 5. 工作树（SEM-WORK）

**SEM-WORK-001 读到才算结束等待**
- 前置：A 的工作 W 有子工作 C 已回复。
- 预期：C 的回复到达时 W 仍 `open` 含 C；A 的回合读到该回复（`user/message`）后才从 `open` 移除。
- 出处：`core/handoffs.js:209-214`；`core/turns.js:1182-1183`。
- 覆盖：部分：`e2e:BOT-HANDOFF-ROUTING`。

**SEM-WORK-002 拒绝给上游发消息**
- 前置：B 在做 A 的请求。
- 动作：B 调 `message_bot{to:A}`。
- 预期：不发送，工具结果说明答案会在结束回合后自动送达。
- 出处：`core/tools.js:348-349`；`core/handoffs.js:269-279`。
- 覆盖：缺口。

**SEM-WORK-003 启动时清理目标已删除的等待**
- 前置：W 等待已删除的 Bot 或群。
- 动作：重启。
- 预期：以 `gone` 原因放弃该等待，等候 Bot 收到说明。
- 出处：`core/handoffs.js:372-391`。
- 覆盖：缺口。

**SEM-WORK-004 长结果保存为文件**
- 前置：子工作结果超过 2000 字符。
- 预期：`results[]` 只存前 2000 字与 `length`，全文在 `handoff-results/<id>.txt`；重启后回答使用全文；文件丢失时标注 `[cut; N characters in all, the rest was not kept]`。
- 出处：`core/handoffs.js:51-101`、`256-260`。
- 覆盖：缺口。

## 6. 请求去重（SEM-REQ）

**SEM-REQ-001 同名同内容重放**
- 前置：`message_bot{request_id:'r1'}` 已投递。
- 动作：同一调用方、同一上下文再次以相同内容调用。
- 预期：不再投递，返回当前收件箱状态回执。
- 出处：`core/requests.js:39-68`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（the repeated request reads the persisted reply status）。

**SEM-REQ-002 同名不同内容**
- 预期：拒绝 “request_id … was already used for a different request”。
- 出处：`core/requests.js:40`；`core/tools.js:312`。
- 覆盖：缺口。

**SEM-REQ-003 结果未知不重发**
- 前置：第一次调用在投递中抛错，或在落盘 pending 后进程被杀。
- 动作：重试同名请求。
- 预期：拒绝 “the outcome … is not known … so it was not sent again”。
- 出处：`core/requests.js:52-68`、`109-115`；`core/tools.js:313`。
- 覆盖：缺口。

**SEM-REQ-004 什么都没发出时释放名字**
- 前置：长消息存文件失败（`request.unsent`）。
- 预期：记录被删除并落盘，同名请求可再次发送。
- 出处：`core/requests.js:88-101`；`core/tools.js:364`。
- 覆盖：缺口。

**SEM-REQ-005 receipt 先落盘**
- 前置：注入 `state.json` 写失败。
- 预期：不投递，抛错，记录被移除。
- 出处：`core/requests.js:76-86`。
- 覆盖：缺口。

**SEM-REQ-006 团队通道 requestId 格式**
- 动作：`send` 带 `requestId:'ok_1'` 与 `requestId:'bad id!'`。
- 预期：前者作为 `rpcId` 透传；后者被忽略、改用新 UUID。
- 出处：`core/channel.js:919`。
- 覆盖：缺口。

## 7. 重启恢复（SEM-RES）

**SEM-RES-001 投递先记账、被读到即清除**
- 前置：无。
- 动作：`rt.deliver` 一条 relay，然后会话写出它的 `user/message`。
- 预期：投递前 `inflight.json.queued[sid]` 已含该条；`user/message` 后清除。
- 出处：`core/resume.js:290-295`、`373-375`。
- 覆盖：覆盖：`team-runtime/restart-nudges.test.js`（a delivery a failed turn took up is settled when that turn ends）。

**SEM-RES-002 认领回合结束才结算**
- 前置：投递被回合 T 认领，但 T 在第一步前失败（无 `user/message`）。
- 预期：T 以非重启原因结束时清除该条；T 被重启切断则保留，下次启动重发；只有认领它的那个回合能结算。
- 出处：`core/resume.js:253-277`。
- 覆盖：覆盖：`team-runtime/restart-nudges.test.js`（三个用例）。

**SEM-RES-003 干净重启与 SIGKILL 后续跑**
- 前置：Bot 回合运行中，另有排队用户消息 Q。
- 动作：A：正常重启；B：SIGKILL 后重启。
- 预期：无需用户再发消息，会话收到含 “DeepSeek Harness restarted while you were working on this” 的续跑消息并回答；Q 在续跑之后单独回答；`inflight.json.inputs` 记有 Q。
- 出处：`core/resume.js:41-46`、`359-368`、`431-480`、`628-642`。
- 覆盖：覆盖：`e2e:BOT-RESTART-RESUME`（conversation-recovery）、`e2e:E5`（resumed-after-crash）。

**SEM-RES-004 续跑幂等**
- 前置：续跑已投递（日志中有 `resumeOf` 源）后再次重启。
- 预期：不再投递第二条续跑。
- 出处：`core/resume.js:438-444`。
- 覆盖：部分：`team-runtime/restart-nudges.test.js`（a start drops nudges a later turn left behind and sends a fresh one）。

**SEM-RES-005 陈旧提醒丢弃**
- 前置：queued 中的 resume/continue 提醒之后，会话有一个开始更晚、非重启切断的已结束回合。
- 预期：不重发，记 info 诊断。
- 出处：`core/resume.js:85-90`、`513-518`。
- 覆盖：覆盖：`team-runtime/restart-nudges.test.js`（a nudge is stale once its conversation finished a later turn）。

**SEM-RES-006 重发停放与未停放的投递**
- 前置：queued 中有未被读到的投递；A：仍停放在 dsh 收件箱；B：已不在。
- 预期：A 被移出后重新 followup（原消息）；B 以 `resent:true` 重投（头 “… restarted before it could reach you”）；request/stopped 的工作标 `late`，其回答带 “only after DeepSeek Harness restarted” 前缀。
- 出处：`core/resume.js:496-533`；`core/delivery.js:31-32`；`core/handoffs.js:218-223`、`265`。
- 覆盖：缺口。

**SEM-RES-007 未看到的结束**
- 前置：插件未运行期间，回答 A 的请求的 B 回合已完成并写出文本 T，A 尚未收到。
- 动作：启动恢复。
- 预期：A 收到 T 恰好一次；若 A 的会话中已有 `replyTo` 为该请求的消息，则只关闭工作、不再发送；请求本身不重发。
- 出处：`core/resume.js:538-626`。
- 覆盖：缺口。

**SEM-RES-008 续跑说明待审批**
- 前置：回合在等待审批时进程重启。
- 预期：续跑消息含 “You were waiting for the user's approval to run <tool> …; that request is gone, so ask again if you still need it.”。
- 出处：`core/resume.js:43`、`428-429`；`core/approvals.js:44`。
- 覆盖：缺口。

**SEM-RES-009 续跑说明已回答的问题卡**
- 前置：回合中用户回答了问题卡，随后重启。
- 预期：续跑消息含 “The user already answered the question card …”。
- 出处：`core/resume.js:44`、`408-412`。
- 覆盖：缺口。

**SEM-RES-010 群成员会话续跑**
- 前置：群成员回合被重启切断，群与成员关系不变。
- 预期：以 role=room、原 exchangeId、note “picking up after a restart” 投递，并在群里发一条安静的已恢复帖；成员已离群则只标记需要重试。
- 出处：`core/resume.js:454-467`。
- 覆盖：缺口。

**SEM-RES-011 停止会清掉恢复工作**
- 前置：会话处于待恢复状态。
- 动作：`stop-chat`。
- 预期：该会话的 turns/queued/inputs 记录删除，不再续跑；执行历史标记需要重试。
- 出处：`core/resume.js:195-203`；`core/turns.js:470`。
- 覆盖：缺口。

**SEM-RES-012 原生后台回合保留记录**
- 前置：本机 CLI 后台通知开启的回合在运行。
- 预期：回合结束或被停止前记录一直保留。
- 出处：`core/resume.js:397-399`。
- 覆盖：覆盖：`team-runtime/restart-nudges.test.js`（a native background turn keeps its recovery note…）。

**SEM-RES-013 插件热重载接管运行中回合**
- 前置：dsh 未重启，插件重新加载时有 Bot 回合与子代理在运行。
- 预期：回合以 `RECOVERED_TURN` 记录（视图中不暴露回合号），子代理记到父会话；之后的请求加入该回合而不是认领它。
- 出处：`core/turns.js:420-443`。
- 覆盖：缺口。

**SEM-RES-014 读不到历史时不猜**
- 前置：会话历史读取超时或不完整。
- 预期：恢复抛错并 5 s 后重试；收件箱行保持 `ENGINE_RECEIPT_UNKNOWN`。
- 出处：`core/resume.js:29-39`、`654-655`；`core/inbox.js:413-416`。
- 覆盖：覆盖：`team-runtime/delivery-history.test.js`（两个用例）。

**SEM-RES-015 导入的 inflight 在 Go 首次启动时接续**
- 前置：冻结 JS 宿主停在一个运行中回合（`inflight.json` 有 `turns[sid]`、一条 `queued` 投递和一条 `inputs` 用户输入），`godbot migrate` 把它导入 `settings` 的 `inflight` 文档。
- 动作：Go 宿主首次启动。
- 预期：按 §11 的规则处理导入的记录，与 JS 宿主重启后一致：中断回合以 role=resume 续跑一次，停放的用户输入在续跑之后各运行一次，已在日志中出现的投递不重发；处理完成后 `inflight` 文档清空对应会话；重复启动不再续跑（续跑的 `resumeOf` 幂等）。
- 出处：turns.md §11、§13.4；`internal/store/schema/0001_core.sql`（`settings` 表）。
- 覆盖：缺口。

## 8. Bot 收件箱（SEM-INBOX）

**SEM-INBOX-001 入队必须落盘**
- 前置：注入 `state.json` 写失败。
- 动作：`message_bot`。
- 预期：工具报错；收件箱无新行；已开的 work 回滚；request_id 绑定解除。
- 出处：`core/inbox.js:159-188`。
- 覆盖：缺口。

**SEM-INBOX-002 同一对话按序投递**
- 前置：同一收件人对话依次入队 R1、R2，R1 被阻塞。
- 预期：R1 未 accepted 之前 R2 不投递；`sequence` 递增；不同对话互不阻塞。
- 出处：`core/inbox.js:152-157`、`557-577`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（cold-model-recovered-in-order：recovering rows and later arrivals follow the original sequence）。

**SEM-INBOX-003 未读合并**
- 前置：A 给 B 的 R1 仍为 queued。
- 动作：A 以同来源、同工作、相关文本再发。
- 预期：R1 的文本变为 `R1 + "\n\n" + 新文本`，exchangeId 与 sequence 不变；回执含 “Your update was added to the earlier unread message.”。
- 出处：`core/inbox.js:190-196`；`core/tools.js:370-405`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（`merged.sequence === first.sequence`）。

**SEM-INBOX-004 模型路由收件人忙时等待**
- 前置：B（模型路由）回合运行中，A 的请求 `when:'now'`。
- 预期：不引导；B 空闲后以新回合 followup 投递。
- 出处：`core/inbox.js:239-243`、`284-289`。
- 覆盖：缺口。

**SEM-INBOX-005 Codex 原生回合引导**
- 前置：B 是 Codex Bot，原生回合运行中。
- 预期：请求以引导送进同一原生回合并 accepted；明确拒绝时重置为排队（`steer:false`），在之后的回合投递。
- 出处：`core/inbox.js:284-324`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（native-same-turn：steer used the live native turn；native-steer-refused）。

**SEM-INBOX-006 输入前即被拒与退避**
- 前置：收件人模型不支持所选推理强度。
- 预期：行 `blocked(UNSUPPORTED_REASONING_EFFORT)`，`retryAt = now + min(30 s, 1 s × 2^(failures-1))`；`list_bots` 显示 “Blocked (UNSUPPORTED_REASONING_EFFORT)”；修复后按原顺序投递。
- 出处：`core/inbox.js:17-27`、`98-115`、`249-261`。
- 覆盖：部分：`e2e:BOT-DELIVERY-INBOX`（list_bots reads the blocked delivery）；退避公式缺口。

**SEM-INBOX-007 过期尝试从模型输入中剔除**
- 前置：某次尝试已写进日志但随后被 blocked，重新投递使用了新 token。
- 预期：之后的模型请求中旧 token 的消息被过滤，只保留当前尝试（或已 accepted 的、或续跑 tokens 中的）。
- 出处：`core/inbox.js:579-609`。
- 覆盖：部分：`team-runtime/bot-inbox.test.js`（an unaccepted delivery keeps its position on retry…）。

**SEM-INBOX-008 首个内容分片即 accepted**
- 前置：staged 行的回合开始流式输出。
- 预期：第一个 text/reasoning/tool-call delta 或 usage 时行变为 accepted（Codex 路由除外，由适配器确认）。
- 出处：`core/inbox.js:632-645`。
- 覆盖：缺口。

**SEM-INBOX-009 回合结束时的行状态迁移**
- 前置：分别构造 stopped、重启切断、accepted 回复行、staged+error、sending+非引导、accepted 请求+error、accepted 请求+steer 切断。
- 预期：stop；启动复核；done；退避重试；`ENGINE_RECEIPT_UNKNOWN` 复核；`blocked(code)` 不重试；不变。
- 出处：`core/inbox.js:662-692`。
- 覆盖：部分：`team-runtime/bot-inbox.test.js`。

**SEM-INBOX-010 停止只影响该对话**
- 前置：B 有两个对话各有排队行。
- 动作：`stopBotInbox(B, 对话1)`。
- 预期：只有对话 1 的未终结行变为 stopped。
- 出处：`core/inbox.js:771-777`。
- 覆盖：覆盖：`team-runtime/bot-inbox.test.js`（…a scoped stop preserves later work）。

**SEM-INBOX-011 回复幂等**
- 动作：对同一已 accepted 请求两次 `queueReply`。
- 预期：只有一行 `reply/<id>`；请求行 replied。
- 出处：`core/inbox.js:694-717`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（the host settled each reply once）。

**SEM-INBOX-012 回复准备失败不重投原输入**
- 前置：已 accepted 请求恢复时 `finishRecoveredInbox` 抛错。
- 预期：5 s 后重试准备回复；原请求不回到队列。
- 出处：`core/inbox.js:526-537`。
- 覆盖：覆盖：`team-runtime/bot-inbox.test.js`（an accepted delivery retries recovery when preparing its reply fails）。

**SEM-INBOX-013 旧版投递迁移**
- 前置：旧 `inflight.json.queued` 中有符合条件的 Bot 请求。
- 预期：迁移为 `CHECKING_LEGACY_DELIVERY` 行并复核；两边历史都支持时才视为已接受。
- 出处：`core/inbox.js:326-347`、`407-441`。
- 覆盖：覆盖：`team-runtime/bot-inbox.test.js`（a legacy accepted Codex request recovers only when both histories support it）。

**SEM-INBOX-014 日志中有消息不等于接受**
- 前置：staged 行的 `user/message` 在日志中，但回合以 `refusedBeforeInput` 类错误结束且无文本。
- 预期：复核时移除残留副本，重置为 queued 重投。
- 出处：`core/inbox.js:407-441`。
- 覆盖：部分：`team-runtime/delivery-history.test.js`。

**SEM-INBOX-015 进度只能由执行方记录**
- 动作：执行方与非执行方分别调用进度记录。
- 预期：只有本回合正在执行该 accepted 请求的收件人成功；文本清洗并截 500。
- 出处：`core/inbox.js:732-752`。
- 覆盖：覆盖：`team-runtime/bot-inbox.test.js`（only the executing recipient records milestones on an accepted request）。

**SEM-INBOX-016 已接受请求的重启续跑**
- 前置：Codex 原生回合在 accepted 后被重启切断。
- 预期：行记 `resume` 并重新排队，续跑消息带原 exchange；完成后按原请求回复。
- 出处：`core/inbox.js:362-389`、`265-277`。
- 覆盖：覆盖：`e2e:BOT-DELIVERY-INBOX`（accepted-native-turn-continued）。

## 9. 群聊投递（SEM-ROOM）

**SEM-ROOM-001 忙碌成员被引导**
- 前置：成员会话有运行回合或子代理。
- 动作：轮次召唤该成员。
- 预期：以 `steer` 投递；等待者立即以 `{working:true}` 结束，轮次继续。
- 出处：`core/groups.js:764`、`800-806`。
- 覆盖：缺口。

**SEM-ROOM-002 无响应与工作宽限**
- 前置：假时钟。
- 预期：240 s 无任何会话事件 → `{missed:true}`；调用非团队工具后 15 s → `{working:true}`；任何事件重置 240 s 计时。
- 出处：`core/groups.js:774-781`；`core/constants.js:39`、`98`；`core/turns.js:1068`。
- 覆盖：缺口。

**SEM-ROOM-003 审批让出轮次**
- 前置：成员在群会话中触发审批。
- 预期：等待者以 `{approval:true}` 结束；之后对该成员的召唤投递后立即让出。
- 出处：`core/approvals.js:92`；`core/groups.js:792`、`804`、`838`。
- 覆盖：缺口。

**SEM-ROOM-004 有序召唤的顺序**
- 前置：轮次中已有有序等待 M1、M2。
- 动作：新的有序召唤 [M3, M1]；一个无序召唤 M4。
- 预期：M3、M1 插在原有序队列之前并保持顺序，M1 不重复；M4 追加到末尾且空闲即可开始。
- 出处：`core/groups.js:867-902`。
- 覆盖：缺口。

**SEM-ROOM-005 轮次中用户消息并入当前轮次**
- 前置：轮次运行中，用户给群发纯文本 T，随后发一张图片。
- 预期：T 立即写入群记录并召唤相应成员；图片消息及其后的消息留在群会话收件箱，开下一轮。
- 出处：`core/groups.js:930-965`；`core/turns.js:1337`。
- 覆盖：缺口。

**SEM-ROOM-006 群自身会话不调用模型**
- 前置：群会话收到用户消息。
- 预期：`llm/stream` 不访问模型，合成一个 `group_relay` 调用；无可开启的消息时直接 `finish{stop}`。
- 出处：`core/groups.js:2030-2060`。
- 覆盖：部分：`e2e:E9`（room routing）。

## 10. 子代理与后台工作（SEM-SUB）

**SEM-SUB-001 后台工作列表**
- 前置：Bot 私聊无运行回合，但有运行中的子代理与本机 CLI 后台任务。
- 预期：`backgroundWork` 为真；团队状态 `work.background[sid]` 按 `since` 列出任务，子代理为 `{kind:'agent', title}`。
- 出处：`core/turns.js:346-364`；`core/channel.js:236-271`。
- 覆盖：覆盖：`team-runtime/runtime.test.js`（a part with background work and no turn reads as running…；the background work of a part is listed task by task…）。

**SEM-SUB-002 结算通知唤醒父会话**
- 前置：父会话 A：idle；B：运行中。
- 动作：子代理结束。
- 预期：A 收到 `subagent-settled` followup 并开新回合；B 收到 steer 并入当前回合；父不在线时通知被丢弃。
- 出处：`dsh/dsh-subagent/src/manager.ts:1119-1135`。
- 覆盖：缺口。

**SEM-SUB-003 停止子代理与迟到通知**
- 前置：父会话有运行中子代理。
- 动作：`stop-chat`；随后子代理的结算通知到达。
- 预期：子代理被中断与取消；父收件箱中的通知被移除；若通知仍开启了回合，该回合以 `godbot/stopped` 取消且不回复、不发群。之后用户发消息清除压制。
- 出处：`core/turns.js:383-412`、`1157-1169`、`1335-1344`、`1178-1180`。
- 覆盖：缺口。

**SEM-SUB-004 子代理运行作为子工作**
- 前置：B 在回答 A 的请求时启动子代理。
- 预期：`subagent/start` 为该 `runId` 开子工作；`subagent/end` 以结束文本结算（非 completed 时文本注明原因）；B 读到通知后才能回答 A，回答包含子代理结果。
- 出处：`core/turns.js:147-152`、`1623-1636`、`1284-1303`；`core/handoffs.js:146-186`。
- 覆盖：缺口。

**SEM-SUB-005 群里的帮手失败行**
- 前置：群成员的子代理以 error 结束；另一情形 `subagent/end` 丢失但通知摘要为 “failed …”。
- 预期：群里恰好一条失败行（含 label 与结束文本）；被用户停止的不发。
- 出处：`core/turns.js:334-342`、`1036-1041`、`1172-1177`。
- 覆盖：缺口。

**SEM-SUB-006 后台任务读取与停止**
- 前置：本机 CLI 后台任务 T 在列表中。
- 动作：`background-output`、`background-stop`；T 结束后再调用。
- 预期：前两者成功；之后返回 `bot/stale` “That background task has ended”。
- 出处：`core/turns.js:367-375`；`core/channel.js:494-504`。
- 覆盖：覆盖：`team-runtime/runtime.test.js`（…with its output and its stop）；`team-runtime/local-agent-background-work.test.js`。

**SEM-SUB-007 本机 CLI 自发回复单独成回合**
- 前置：Claude Code Bot 启动后台任务后结束回合，任务结束后 CLI 自己说话。
- 预期：以 role=background 开新回合显示该回复，不再向 CLI 发提示；会话忙时排在当前回合之后；用户停止后 CLI 的话不再显示。
- 出处：`core/delivery.js:228-248`。
- 覆盖：覆盖：`team-runtime/claude-background-replies.test.js`；`e2e:BACKGROUND-REPLY`。

**SEM-SUB-008 dsh 作业完成通知**
- 前置：bash `run_in_background` 作业；owner idle / running 两种情形。
- 预期：idle → followup 开新回合；running → inject 并入下一步；`job_kill` 杀掉的不通知。
- 出处：`dsh/dsh-tool-jobs/src/index.ts:358-410`。
- 覆盖：缺口。

**SEM-SUB-009 后台作业的编号与上限**
- 前置：同一 owner 已有 10 个运行中作业。
- 动作：再以 `run_in_background:true` 启动一个；结束其中一个后重试。
- 预期：第 11 个工具结果失败，码 `JOB_LIMIT_REACHED`，不注册作业；空出名额后成功，返回 `{kind:'background', jobId, cwd}`，`jobId` 形如 `<kind>-<16 位十六进制>`；日志依次出现 `job/registered` 与结束时的 `job/settled`。
- 出处：`dsh/dsh-jobs-local/src/index.ts:33-34`、`230-243`；`dsh/dsh-tool-jobs/src/index.ts:84-88`；`dsh/dsh-jobs/src/types.ts:53-66`。subagents.md §2。
- 覆盖：缺口。

**SEM-SUB-010 前台命令超时转后台、被中止则结束**
- 前置：前台 bash 调用。
- 动作：A：命令超过前台超时仍在运行；B：命令运行中回合被取消。
- 预期：A：工具结果为 `{kind:'promoted', cwd, jobId, timeoutMs, output}`，本步结束，命令以作业身份继续，完成时按 SEM-SUB-008 通知。B：作业被结束，工具结果标 `ABORTED`，不发完成通知。
- 出处：`dsh/dsh-tool-bash/src/index.ts:318-370`、`522-548`。subagents.md §2。
- 覆盖：部分：`e2e:BACKGROUND-REPLY`（本机 CLI 的后台任务，不是 dsh 作业）。

**SEM-SUB-011 重启不恢复作业**
- 前置：作业运行中（日志有 `job/registered`、无 `job/settled`），宿主重启。
- 预期：新进程的作业表为空；该作业不出现在 `job_list` 与团队状态的后台工作里，不补发完成通知，也不在日志里补写 `job/settled`（按现状，见 subagents.md §5 第 3 条）。Agent 被释放时其运行中作业以 teardown 结束且不通知。
- 出处：`dsh/dsh-jobs/src/index.ts:6-8`；`dsh/dsh-jobs-local/src/index.ts:651-725`。
- 覆盖：缺口。

## 11. 审批（SEM-APR）

**SEM-APR-001 卡片与回答**
- 前置：Bot 工具需要审批。
- 动作：读取 `work.approvals`，`approval-answer` 分别选 reject 与 allow。
- 预期：卡片含 `{id, sessionId, botId, tool, reason, detail, at, answerable:true}`；reject → 工具未执行；allow → 执行一次。
- 出处：`core/approvals.js:26-110`。
- 覆盖：覆盖：`e2e:E2`（approval）。

**SEM-APR-002 私聊竞答**
- 前置：私聊会话的审批，dsh 卡片与团队通道同时可答。
- 动作：A：dsh 卡片先答；B：团队通道先答。
- 预期：A 采用卡片结果，团队侧记录结算；B 采用团队结果，dsh 卡片因 linked signal 中止而撤下；后到的回答得到 `bot/stale`。
- 出处：`core/approvals.js:54-91`、`102-109`。
- 覆盖：缺口。

**SEM-APR-003 群成员会话只由 Godbot 回答**
- 前置：群成员会话的审批。
- 预期：不调用 dsh 回答方；轮次等待者让出；只有团队通道 / IM / 手机能回答。
- 出处：`core/approvals.js:92-98`。
- 覆盖：缺口。

**SEM-APR-004 回答校验**
- 动作：回答不存在的 id；choice 为 `maybe`。
- 预期：`bot/stale` “This approval is no longer open”；`bot/invalid` “Choose allow or reject”。
- 出处：`core/approvals.js:102-109`。
- 覆盖：缺口。

**SEM-APR-005 取消**
- 前置：审批待定。
- 动作：A：停止回合；B：成员离群（`cancelApprovals`）。
- 预期：都以 `cancelled` 结算；dsh 记录 `approval/decided{cancelled}`；工具结果 “aborted before dispatch”。
- 出处：`core/approvals.js:111-115`；`core/store.js:597`、`609`；`dsh/dsh-user-approval/src/index.ts:319-325`。
- 覆盖：缺口。

**SEM-APR-006 策略 never**
- 前置：会话 `approval/policy = never`。
- 预期：任何请求直接 `rejected`，不出现卡片。
- 出处：`dsh/dsh-user-approval/src/index.ts:301`。
- 覆盖：缺口。

**SEM-APR-007 执行策略 deny / ask / 复核**
- 前置：规则 `{tool:'write_file', effect:'ask'}`。
- 动作：触发后批准；另测批准期间把规则改为 deny。
- 预期：批准后执行并写审计 `decision`、`answer(approved)`；规则在等待期间改变 → 抛错 “审批等待期间执行策略已改变，请重试”；只读来源执行写操作 → deny。
- 出处：`core/governance.js:33-38`、`170-209`。
- 覆盖：部分：`team-runtime/openbot-capabilities.test.js`（the execution hook gates actual actions by persisted provenance…）。

**SEM-APR-008 本机 CLI 审批桥接**
- 前置：ACP / Claude Code Bot 的 CLI 请求权限。
- 预期：预设 danger-full-access 自动 allow，read-only 对改动自动 reject；否则产生 `approve_agent_action` 调用与卡片；只有 `{"decision":"allow"}` 才选 allow_once；用户消息不能解答它。
- 出处：`core/local-agents/adapter.js:1189-1201`、`1494-1518`、`674-676`；`rt/local-agents.js:1002-1033`。
- 覆盖：部分：`team-runtime/local-agent-activity.test.js`（ACP Bot approvals follow the effective DSH session permissions）；`e2e:E2`（Claude Code）。

**SEM-APR-009 Codex 线程审批策略**
- 前置：Codex Bot，预设 danger-full-access / workspace-write。
- 预期：线程参数 `approvalPolicy` 分别为 `never` / `on-request`；Godbot 自己 MCP 的征询自动接受。
- 出处：`core/local-agents/codex.js:168-206`。
- 覆盖：缺口。

**SEM-APR-010 权限收紧关闭原生会话**
- 前置：本机 CLI 会话以 danger-full-access 运行。
- 动作：把预设改为 workspace-write。
- 预期：原生会话被关闭，提示 “会话权限已收紧，请在新的权限下重新运行。”。
- 出处：`rt/local-agents.js:885-897`。
- 覆盖：缺口。

**SEM-APR-011 auto 预设不能用于 Bot 或群**
- 动作：把 Bot 权限设为 `auto`。
- 预期：报错 “Auto review applies to one Session only…”；目录中不含 auto。
- 出处：`core/permissions.js:6-20`、`42-50`。
- 覆盖：缺口。

## 12. 压缩与换段（SEM-CMP）

**SEM-CMP-001 线的计算**
- 动作：`linesFor({window:200000, reserve:32000})`、`({window:undefined})`、`({window:1000000, reserve:0})`。
- 预期：`usable=168000, hard=159600, check=134400`；`window=500000, usable=500000, hard=475000, check=380000`；`check=380000`（上限）。
- 出处：`core/steward.js:12-34`。
- 覆盖：缺口。

**SEM-CMP-002 Bot 会话关闭 dsh 自动压缩**
- 前置：Bot 会话超过 dsh 阈值。
- 动作：触发 pressure、overflow、`/compact`。
- 预期：前两者什么都不做（返回 null）；`/compact` 报 “A Bot conversation makes room on its own…”；子代理会话照常被 dsh 压缩。
- 出处：`core/parts.js:292-379`。
- 覆盖：缺口。

**SEM-CMP-003 换模型时的区间压缩**
- 前置：Bot 会话换到窗口更小的模型；上次路由无额度。
- 预期：先试旧路由、再试 Bot 期望模型；都失败时检查点写 `NO_SUMMARY` 并原样携带消息，换模型成功（不出现 `MODEL_SWITCH_COMPACTION_FAILED`）。
- 出处：`core/parts.js:204`、`354-360`、`670-716`。
- 覆盖：缺口。

**SEM-CMP-004 检查点格式与编号**
- 前置：会话已有 `[Checkpoint 2]`。
- 动作：再压缩一次。
- 预期：新检查点首行 `[Checkpoint 3]`，含摘要、“Your own replies up to here are condensed above…”、`## Messages to you, word for word (oldest first)`。
- 出处：`core/steward.js:105-121`、`167-178`；`core/parts.js:632-668`。
- 覆盖：缺口。

**SEM-CMP-005 回合结束检查**
- 前置：回合结束后大小 ≥ 检查线且达增长门槛。
- 动作：Agent 变 idle。
- 预期：调用管家；`compact` → 原地检查点；`switch` → 换段；诊断写 “The context steward decided …”。
- 出处：`core/parts.js:1693-1728`、`1811-1816`。
- 覆盖：部分：`e2e:NEW-SESSION-HANDOFF`（The conversation moved on to a fresh part；the move and its reason are in the diagnostics log）。

**SEM-CMP-006 管家失败**
- 前置：管家请求失败；A：低于硬线；B：超过硬线。
- 预期：A 返回 wait，冷却 60 s，再失败 300 s、900 s；B 直接换段。
- 出处：`core/parts.js:763-792`。
- 覆盖：缺口。

**SEM-CMP-007 管家答复解析**
- 动作：解析含多个 JSON 对象、非法 action、超长 reason 的文本。
- 预期：取最后一个含 action 的对象；非法 action 视为无答复；reason 截 300。
- 出处：`core/steward.js:85-101`。
- 覆盖：部分：`team-runtime/steward-decision.test.js`。

**SEM-CMP-008 步前硬线**
- 前置：回合中途大小超过硬线。
- 预期：下一步之前由管家决定；compact 成功则继续本步；否则换段（本步被接管：首步 completed、其他步 blocked），回合在新分段中以续跑交接包继续，回复仍送给原提问者。
- 出处：`core/parts.js:1497-1564`。
- 覆盖：缺口。

**SEM-CMP-009 上下文溢出**
- 前置：模型返回 `CONTEXT_WINDOW_EXCEEDED`，能腾出空间。
- 预期：以 overflow 换段（不写说明，fallback=overflow），新分段交接包末尾为继续回合的指令；原回合不回复。
- 出处：`core/parts.js:1679-1688`、`871`、`890-891`。
- 覆盖：缺口。

**SEM-CMP-010 图片卸载失败救援**
- 前置：`IMAGE_OFFLOAD_REQUIRED` 且卸载无法解决。
- 预期：以 `failed` 换段并记为 carried 救援；救援分段再失败 → `bare` 换段（不带最近消息，提示用户重发）；之后再失败不再换段。
- 出处：`core/parts.js:1664-1677`、`924`、`991-994`。
- 覆盖：缺口。

**SEM-CMP-011 说明失败时不换段**
- 前置：低于硬线，模型两次都写不出完整 8 章节说明。
- 预期：分段保留，冷却 60 s；`partBase` 不更新；过硬线时改用上一份说明换段。
- 出处：`core/parts.js:1357-1377`、`483-492`、`555-581`。
- 覆盖：缺口。

**SEM-CMP-012 交接包内容**
- 前置：私聊换段（说明成功）。
- 预期：新分段首条消息以 `[Handoff · part N]` 开头，含说明、上一分段较早消息与最近消息（预算 `min(16384, floor(check/4))`）、结尾指令；来源 `handoff:true`。
- 出处：`core/parts.js:883-931`、`977-984`。
- 覆盖：部分：`e2e:NEW-SESSION-HANDOFF`（the handoff retained earlier messages in the same conversation）。

**SEM-CMP-013 交接包回执不调用模型**
- 见 SEM-ROUTE-018。
- 出处：`core/parts.js:1818-1834`。
- 覆盖：部分：`e2e:NEW-SESSION`（no New session asked the model for a handoff note）。

**SEM-CMP-014 输入转发与失败回滚**
- 前置：换段时旧分段收件箱有输入；注入转发失败。
- 预期：成功时输入按序（被打断回合的输入在前）转到新分段且旧收件箱清空；失败时输入放回旧分段并唤醒，`state.switching` 保留。
- 出处：`core/parts.js:1052-1077`、`1452-1491`、`1104-1125`。
- 覆盖：缺口。

**SEM-CMP-015 重启后滞留输入**
- 前置：换段中途进程退出，`state.switching` 有标记。
- 预期：启动 3 s 后：移动已完成 → 输入转发到当前分段，旧分段归档；未完成 → 唤醒旧分段。
- 出处：`core/parts.js:1127-1169`、`1790-1794`。
- 覆盖：缺口。

**SEM-CMP-016 对话 ID 为首分段 ID**
- 前置：对话经过两次换段。
- 预期：对话 `id` 仍为第一个分段的 session ID；`sessionId` 为当前分段；新会话（manual）边界之后是新 ID。
- 出处：`core/threads.js:10`、`24-61`。
- 覆盖：覆盖：`team-runtime/threads.test.js`（a conversation keeps the ID of its first part when Godbot moves it on）；`team/session-floor.test.js`。

**SEM-CMP-017 新会话**
- 前置：A：Bot 空闲且对话有内容；B：Bot 忙；C：对话从未有人说话。
- 预期：A 以 manual 换段（不写说明、不带消息，`NEW_SESSION_PACKAGE`）；B 旧分段继续运行，新分段成为前台并以 `OPENING_PACKAGE` 开启；C 返回 false。
- 独立 Go 宿主在 A、B 两种情况下创建新会话时都不启动模型。首条真实输入开启会话的第一个回合，开场说明随该输入传入。
- 出处：`core/parts.js:2399-2476`、`933-959`。
- 覆盖：覆盖：`e2e:NEW-SESSION`；`e2e:NEW-SESSION-HANDOFF`。

**SEM-CMP-018 本机 CLI 自己压缩**
- 前置：CLI 在回合内自压缩，结束时低于检查线。
- 预期：不换段，更新 `partBase`，诊断 “The agent CLI condensed the conversation on its own…”。
- 出处：`core/parts.js:1736-1772`。
- 覆盖：覆盖：`e2e:NEW-SESSION-HANDOFF`（a conversation the CLI condensed below the check line stays in its part）。

**SEM-CMP-019 连续两次截断即换段**
- 前置：连续两个回合以 max-tokens 结束且没写文本（或过早截断）。
- 预期：第二次之后以 `cutoff` 换段（fallback=cutoff），不再以同样大小请求。
- 出处：`core/parts.js:1013-1020`、`1698-1708`；`core/turns.js:1474`。
- 覆盖：缺口。

**SEM-CMP-020 增长门槛**
- 前置：检查点后大小为 S。
- 预期：大小达到 `S + check/4` 之前不再检查或换段。
- 出处：`core/parts.js:1046`、`822`。
- 覆盖：缺口。

**SEM-CMP-021 目录或引擎变化**
- 前置：Bot 工作目录改变，或运行方式由模型改为本机 CLI。
- 预期：空闲分段立即换段（folder / engine），运行中分段在下一步换段；新分段的交接包说明新目录或新运行方式；失败后 300 s 冷却，期间输入保留。
- 出处：`core/parts.js:1295-1319`、`1570-1581`、`1634-1662`。
- 覆盖：缺口。

**SEM-CMP-022 接管本步的结束原因**
- 前置：换段进行中，新回合开始。
- 预期：首步（非 carried 回合）→ 回合 completed 无 step；后续步或 carried 回合 → blocked；消息进入换段 carry 并在新分段中转发。
- 出处：`core/parts.js:1497-1503`、`1522-1526`。
- 覆盖：缺口。

## 13. 会话日志写路径与投影（SEM-LOG）

P2 第 1 步“会话事件库写路径”的规则，见 [session-log.md](session-log.md)。dsh 是事件的唯一写入者时这些规则由 dsh-session 保证；
Go 版自己写日志，MUST 自己保证。

**SEM-LOG-001 seq 从 0 起连续**
- 前置：新会话；另一情形为导入的会话，最后一条事件 seq 为 n。
- 动作：追加事件。
- 预期：新会话第一条事件 seq 为 0，之后每条加 1，无空洞、无重复；导入的会话从 n+1 继续。`time` 为追加时刻（毫秒）。并发追加同一会话时 seq 仍连续，失败的追加不占号。
- 出处：`dsh/dsh-session/src/index.ts:868`（`seq = log.length`）；`internal/session/v4log/v4log.go:296`（读取时拒绝倒退的 seq）。
- 覆盖：缺口。

**SEM-LOG-002 surface 标记**
- 动作：追加 `user/message` 不带 `surfaceOp`；`turn/start` 带 `surfaceOp:'append'`；`tool/call` 带 `sourceEventSeqs`；未知类型带 `ignorable:true` 及任意 `surfaceOp`。
- 预期：前三者拒绝追加；最后一条接受且原样保存。`system/message`、`developer/message`、`user/message`、`assistant/message`、`tool/result` 五类 MUST 带 `surfaceOp`，其他已知类型 MUST NOT 带 `surfaceOp` 或 `sourceEventSeqs`。
- 出处：`dsh/dsh-session/src/surface.ts:50-70`、`302-330`。
- 覆盖：缺口。

**SEM-LOG-003 替换（replace）的校验**
- 动作：追加 `surfaceOp:{op:'replace', startSeq, endSeq}`，分别让 startSeq 不在当前 surface 里、endSeq ≥ 本条 seq、多一个键、`sourceEventSeqs` 为空/重复/引用当前或之后的 seq/漏掉一个被遮蔽的节点；`assistant/message` 带 `sourceEventSeqs`。
- 预期：全部拒绝；合法的替换接受。
- 出处：`dsh/dsh-session/src/surface.ts:290-300`、`332-372`、`400-420`。compaction.md §2。
- 覆盖：缺口。

**SEM-LOG-004 模型视图投影**
- 前置：日志含两轮对话、一次带 replace 的压缩检查点、一条 `assistant/attempt`、空内容的 `assistant/message`。
- 动作：投影模型可见的消息序列。
- 预期：按 surface 节点顺序；被替换的区间只剩检查点消息，其后的原文保留；`assistant/attempt`、回合与步骤边界、空内容的 system / developer / assistant 消息不产生消息；旧事件仍在日志中。工具结果按 `tool/result.data.message` 投影，`user/message` 的 data 本身就是消息。
- 出处：`dsh/dsh-session/src/surface.ts:110-140`、`575-578`；`dsh/dsh-session/src/types.ts:290-320`；compaction.md §2。
- 覆盖：缺口。

**SEM-LOG-005 对话视图只取 append 来源**
- 前置：同上。
- 预期：给人看的对话（`chat`、`earlier`）由 `surfaceOp:'append'` 的事件构成；替换产生的副本只进模型视图，压缩不会让用户看过的对话消失。
- 出处：`dsh/dsh-session/src/surface.ts:80-93`。
- 覆盖：部分：P1 的 `internal/team` 读路径（`chatItems`）在导入日志上已与冻结 JS 对照一致，但没有单独断言替换副本被排除。

**SEM-LOG-006 未知事件类型**
- 前置：导入的日志含一条不在已知类型表里的事件。
- 预期：带 `ignorable:true` → 原样保留、投影时跳过；不带 → 该会话不可解释，投影报错而不是静默跳过。Go 版自己新增的事件类型 MUST 带 `ignorable:true` 写入，或先登记进已知类型表。
- 出处：`dsh/dsh-session/src/known-event-types.ts:1-20`；`dsh/dsh-session/src/surface.ts:304-306`。
- 覆盖：缺口。

**SEM-LOG-007 打开会话时补齐被打断的回合**
- 前置：会话最后一个回合没有 `turn/end`（宿主崩溃或被 SIGKILL；导入的 JS 会话也可能如此），其中一个工具已有 `tool/call`、另一个只出现在 `assistant/message` 的调用块里。
- 动作：打开会话。
- 预期：先追加缺的 `tool/result`（已开始的：错误码 `TOOL_OUTCOME_UNKNOWN`，`sourceEventSeqs:[callSeq]`；未开始的：`TOOL_NOT_STARTED`；均 `isError:true`），再追加 `step/end` 与 `turn/end{reason:{kind:'interrupted'}}`，同一批写入；回合结果归一化为 `interrupted/host-interrupted`，交给重启恢复（turns.md §11）。已完整结束的会话不追加任何事件。
- 出处：`dsh/dsh-agent-loop/src/index.ts:796-804`；`dsh/dsh-session/src/repair.ts:120-195`；turns.md §2.3、§4.3。
- 覆盖：缺口。

**SEM-LOG-008 Go 写入的事件与导入的事件读法相同**
- 前置：用 Go 写路径追加一段与某个导入会话逐条相同（seq、time 除外）的事件。
- 动作：经 `chat`、`earlier`、`turn-process`、`chat-tool` 读取两个会话。
- 预期：两者读数在规范化 seq 与时间后一致；`session_events.line` 保持 dsh v4 的行格式 `{"type","seq","time","data",…}`，可选键 `surfaceOp`、`sourceEventSeqs`、`ignorable` 只在有值时出现。
- 出处：`internal/store/read.go`（`Events`）；`internal/team/session.go`（`chatItems`）；`internal/store/schema/0001_core.sql`（`session_events`）。
- 覆盖：缺口。

## 统计

| 区域 | 用例数 | 覆盖 | 部分 | 缺口 |
|---|---|---|---|---|
| SEM-TURN | 18 | 0 | 4 | 14 |
| SEM-CANCEL | 10 | 1 | 1 | 8 |
| SEM-ROUTE | 23 | 0 | 7 | 16 |
| SEM-FAIL | 13 | 0 | 3 | 10 |
| SEM-WORK | 4 | 0 | 1 | 3 |
| SEM-REQ | 6 | 1 | 0 | 5 |
| SEM-RES | 15 | 6 | 1 | 8 |
| SEM-INBOX | 16 | 9 | 4 | 3 |
| SEM-ROOM | 6 | 0 | 1 | 5 |
| SEM-SUB | 11 | 3 | 1 | 7 |
| SEM-APR | 11 | 1 | 2 | 8 |
| SEM-CMP | 22 | 3 | 4 | 15 |
| SEM-LOG | 8 | 0 | 1 | 7 |
| **合计** | **163** | **24** | **30** | **109** |

缺口最集中的地方：dsh 循环本身（Go 版要自写，必须先补单元测试）、回合结束路由的分支（重试、joined/later、失败与停止通知）、换段的失败路径、审批竞答与取消。

P2 准备（`go-p2-prep`）补了 20 条：SEM-TURN-017、018，SEM-FAIL-008 至 013（五类触发逐类展开），SEM-RES-015，SEM-SUB-009 至 011，以及 SEM-LOG 全部 8 条。
每条用例由哪个 Go 包实现、在哪一步实现，登记在 `internal/semspec`；`go test ./internal/semspec` 核对本文件与登记表一致，
也核对上表的计数。见 [docs/go-rewrite/turns.md](../../docs/go-rewrite/turns.md)。
