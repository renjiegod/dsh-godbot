# 压缩与换段语义（compaction）

引用约定见 [README.md](README.md)。

要点：dsh 自带压缩引擎（pressure / context-overflow / 手动 `/compact`）。**Godbot 对 Bot 会话关闭了这些自动入口**，
改为自己的“上下文管家（steward）”：回合结束时上下文超过检查线，就由一次小模型调用决定
**原地检查点（compact）**还是**换段（switch，换到新 Session 并带交接包）**。非 Bot 会话（含子代理）保持 dsh 原样。

## 1. dsh 压缩引擎 [dsh]

### 1.1 接口

- 服务 `ctx.compaction`（抽象类 `CompactionEngine`），同一上下文只有一个实现（`dsh/dsh-compaction/src/index.ts:88-122`）。方法：
  `compactIfNeeded(agent, trigger:'pressure'|'context-overflow', signal)`、`compactNow(agent, signal, sourceCommandId?)`、`compactRegion(startSeq, endSeq, agent, signal?)`（`index.ts:32`、`136-192`）。
- 基础实现 `BasicCompactionEngine` 唯一的定制点是 `protected summarize(input, agent, signal)`（`dsh/dsh-compaction-basic/src/index.ts:107-111`、`270-280`）。Godbot 正是包裹这个方法（§3.1）。
- 摘要失败恢复钩子 `compaction/summary-error`（`dsh/dsh-compaction/src/index.ts:92-107`）。

### 1.2 阈值（`dsh/dsh-compaction-basic/src/config.ts`）

默认：`thresholdRatio=0.8`、`headroomTokens=65536`、`maxTokens=headroomTokens`、`retainRatio=0.16`、`compactionRetries=1`、`maxOverflowRetries=1`、`auto=true`（`config.ts:20-23`、`75-79`、`102-108`）。

- `reserved = header.config.maxTokens ?? info.defaultMaxTokens ?? 0`；`messageBudget = contextWindow − reserved`；`pressureBudget = messageBudget − headroomTokens`（`config.ts:172-190`；`index.ts:65-67`）。
- **`thresholdTokens = floor(min(contextWindow × thresholdRatio, pressureBudget))`**（`config.ts:191-194`）。
- **`retainTokens = retainTokens ?? floor(messageBudget × retainRatio)`**，必须小于阈值（`config.ts:195-204`）。
- 用量 = `tokenMeter.measure(session, header).totalTokens`（基线：上次调用的服务端 usage 或启发式估计 + 增量，`dsh/dsh-token-meter/src/index.ts:151-195`）；`totalTokens >= thresholdTokens` 时触发（`dsh/dsh-compaction-basic/src/index.ts:340-342`）。

### 1.3 触发时机（`auto=true`）

1. 每一步之前（`agent/pre-step`）：`compactIfNeeded(agent,'pressure')`，出错只告警并继续；会话还没有请求头（首个请求）时不压缩（`dsh/dsh-compaction-basic/src/index.ts:157-175`、`297-298`）。
2. 换模型（`agent/request`）：新路由压到阈值以下，失败抛 `MODEL_SWITCH_COMPACTION_FAILED` 并保留旧模型（`index.ts:183-203`）。
3. 上下文溢出（`agent/request-error`，码 `CONTEXT_WINDOW_EXCEEDED`）：每 Agent 最多 `maxOverflowRetries` 次；`compactIfNeeded('context-overflow')` 使 `replaceGeneration` 增加则返回 `{kind:'retry'}`；计数在 idle 或任何 `assistant/message` 时清零（`index.ts:177-179`、`207-257`）。
4. 手动 `/compact`：忽略阈值，`retainTokens=0`（`dsh/dsh-command-compact/src/index.ts:59-79`；`dsh/dsh-compaction-basic/src/index.ts:418-423`）。

### 1.4 算法与事件

- pressure：测量 → 低于阈值返回 null → 先剪工具结果再测 → 最多 `compactionRetries+1` 次“选区间 + compactRegion + 再测”（`index.ts:316-371`）。overflow：剪枝后以 `retainTokens=0` 压一次（`index.ts:302-308`）。
- 选区间：跳过节点 0 的 system 消息；从尾部累加到 `retainTokens` 定保留起点；向前移到工具调用配对平衡处；无区间返回 null（`dsh/dsh-compaction-basic/src/region.ts:117-155`；`dsh/dsh-compaction/src/tool-pairing.ts:29-63`）。
- 事务（`region.ts:173-276`）：`compaction/start {compactionId, sourceCommandId?, turn}`（锁；自动压缩要求有打开的回合，手动要求没有）→ 摘要 → 检查点消息必须比被替换部分小 → 稳定性检查 → 相邻追加 `compaction/summary {…}`、带 `surfaceOp {op:'replace', startSeq, endSeq}` 的 `user/message`（`source {kind:'compact-checkpoint', compactionId}`）、`compaction/end`。失败追加带 `error` 的 `compaction/end`。
- 投影：替换后 `deriveMessages()` = [system 头] + [检查点 user 消息] + [保留尾部原文]；**旧事件仍在日志中，只是视图变了**（`dsh/dsh-session/src/surface.ts:80-85`、`575-578`；`dsh/dsh-session/src/index.ts:1079-1100`）。
- 摘要器：消息 = 区间消息 + 固定 COMPACTION_INSTRUCTION；`purpose:'compaction'`；截断、错误、空文本即失败；输出包在 `<compacted-summary>` 里（`dsh/dsh-compaction-basic/src/summarizer.ts:32-71`、`127-221`）。
- 工具结果剪枝：文本 > 8192 码点时保留前 4096 + 后 1024 并插入标记，每个产生 `compaction/prune` + 替换的 `tool/result`（`dsh/dsh-compaction-tool-result-pruner/src/config.ts:7-29`；`index.ts:83-182`）。
- 图片卸载：`IMAGE_OFFLOAD_REQUIRED` 时追加 `image/offload` 并重试（`dsh/dsh-compaction-image-offload/src/index.ts:25-41`）。
- 崩溃恢复：会话恢复时追加 `session/end-seed`，残留未配对的 `compaction/start` 不再持锁（`dsh/dsh-session/src/index.ts:730-731`）。

## 2. Godbot 的线（`core/steward.js:12-34`）

`linesFor({window, reserve, checkRatio, checkTokens})`（MUST 等价）：

- `window` = 模型声明的上下文窗口，无则 `DEFAULT_WINDOW = 500 000`。
- `usable = max(window − reserve, floor(window / 2))`；`reserve` = 路由 `maxTokens` ?? 模型默认输出上限（`core/parts.js:288-289`）。
- `hard = floor(usable × 0.95)`。
- `check = min(floor(usable × ratio), hard, cap)`；`ratio` 默认 0.8（`config.checkRatio` 可覆盖，须在 (0,1)），`cap` 默认 380 000（`config.checkTokens`）。
- 本机 CLI 分段用 CLI 报告的窗口，不扣 reserve（`core/parts.js:286-287`）。

大小测量：`tokenMeter.measure(session).totalTokens`，失败时按派生消息文本估算并只告警一次（`core/parts.js:214-232`）；本机 CLI 分段用 CLI 报告的 `used`，未报告时不检查（`core/parts.js:233-238`）。

**增长门槛**（`grown`，`core/parts.js:1046`）：分段只有在大小 ≥ `partBase + check/4` 时才会再次行动。`partBase` 在分段开始（交接包大小）、检查点后、换段失败后设定（`core/parts.js:997-1000`、`1527-1531`、`822`、`1207-1209`）。这防止大系统提示或坏换段导致每回合都行动。

## 3. Godbot 接管压缩入口

### 3.1 包裹引擎（`core/parts.js:292-379`）

在 `agent/created` 与每个 pre-step 时，对 Agent 的预设压缩服务与全局 `compaction` 服务各包裹一次（标记存在引擎对象上，`Symbol.for('godbot/compaction')`）。对 **Bot 目标**（会话是 Bot Session 或群自身会话）且**不在 Godbot 自己的压缩过程中**：

| 入口 | Bot 会话 | 其他会话 |
|---|---|---|
| `compactIfNeeded`（pressure / overflow） | 返回 null（什么都不做） | 原样 |
| `compactNow`（`/compact`） | 拒绝：“A Bot conversation makes room on its own, and read_own_chat searches all of it.” | 原样 |
| `compactRegion`（dsh 换模型时请求的区间） | 引擎有 `summarize` 钩子 → 标记“为换模型压缩”并调用原方法；否则拒绝 | 原样 |
| `summarize` | 写 Godbot 检查点（§3.2） | 原样 |

插件卸载时恢复原方法（`core/parts.js:369-378`）。

### 3.2 Godbot 检查点（`writeCheckpoint`，`core/parts.js:632-668`）

- 摘要请求：会话自身路由；消息 = 待替换区间 + 区间之后已有的尾部 + `CHECKPOINT_PROMPT`（尾部存在时附说明“最后 N 条消息会原样留在摘要后，不要复制”），带工具定义与工具历史，`maxTokens` = 路由的 `maxTokens`，`purpose:'compaction'`（`core/parts.js:677-716`；`core/steward.js:143-166`）。
- 为换模型压缩时：先试会话上次的路由，再试 Bot 期望的模型；都失败则**不报错**，检查点写 `NO_SUMMARY` 说明并原样携带消息（否则 dsh 会以 `MODEL_SWITCH_COMPACTION_FAILED` 让 Bot 留在用户想离开的模型上）（`core/parts.js:204`、`670-716`）。非换模型时失败直接抛出。
- 检查点正文（`core/steward.js:167-178`）：`[Checkpoint N]`（N = 已有检查点最大编号 + 1，编号从 `<compacted-summary>` 后的首行解析，`core/steward.js:105-121`）、摘要、说明自己的回复已压缩、`## Messages to you, word for word (oldest first)`：本分段发给 Bot 的消息按新→旧在预算内保留（预算 = `min(16384, floor(check/4))`），超出时提示“较早的消息未列出”。
- 返回给 dsh 的结构：`{summary:[text], rawOutput, llmStreamCall, provider, model, maxTokens?, usage?}`；dsh 照常写 `compaction/*` 事件。

## 4. 管家决策与触发

### 4.1 回合结束检查（`checkContext`，`agent/status` idle 时，`core/parts.js:1693-1728`、`1811-1816`）

不检查：分段正在换段、是尚未开始回合的新分段、正在检查、只读宿主、最后一个 `turn/end` 是 error、分段与 Bot 当前引擎不符；本机 CLI 分段走 `checkLocal`（§4.4）。

1. **连续两次被截断**（没写任何文本，或输出远低于上限的过早截断；`rt.noteCutOffTurn` 计数，非此类回合清零，`core/parts.js:1013-1020`）→ 能腾出空间则以 `cutoff` 换段（不写交接说明）。
2. 测量；低于检查线或未达增长门槛 → 不做。
3. 未过硬线且仍在说明失败或管家失败的冷却期 → 不做。
4. 管家决定（§4.3）：`wait` → 不做；`compact` → 空闲维护方式压缩（`compactNow`），结果不是 false（压到线下，或有回合抢先）→ 结束；否则继续换段。
5. 能腾出空间（`canMakeRoom`，§6.4）→ 换段，过硬线时为 hard。

### 4.2 步前硬线检查（`agent/pre-step`，prepend，`core/parts.js:1508-1547`）

依次：

1. 已换段的旧分段（`pastOwners`）收到输入：转发到当前分段（本机 CLI 自发回复除外），接管本步（`core/parts.js:1511-1518`）。
2. 非团队会话 → `next()`。接管压缩引擎。
3. 正在换段：本步认领的消息并入换段的 `carry`，接管本步（`core/parts.js:1522-1526`）。
4. 新分段首步：设 `partBase = 当前大小 + 交接包大小`。
5. 工作目录变更（§6.6）→ 以 `folder` 换段。群自身会话到此 `next()`（只因目录换段）。
6. 引擎（运行方式）变更且不在重试冷却期 → 以 `engine` 换段；仍不符（冷却期内）→ 输入放回收件箱、定时唤醒，接管本步（`holdStep`，`core/parts.js:1304-1319`）。
7. 本机 CLI 分段 → `next()`（CLI 在回合内自己压缩，回合结束再查）。
8. 大小 ≥ 硬线且达增长门槛：管家决定（midTurn = step > 1，hard）为 compact 且回合内压缩成功（`compactIfNeeded(agent,'context-overflow')`，结果低于检查线）→ `next()`；否则能腾出空间 → 以 `hard` 换段（`switchBeforeStep`）。

**接管本步**（`takeOverStep`，`core/parts.js:1497-1503`）：首步且非 steer 切断续来的回合 → 返回 `{kind:'enter', messages:[]}`（dsh 以 completed 结束该回合，不算失败）；否则 `{kind:'reject'}`（blocked）。`switchBeforeStep` 把 live entry 标为 `switched`，回合结束路由因此不回复（turns.md §6 第 8 步），midTurn 时把触发源与 joined 交给换段带到新分段（`core/parts.js:1550-1564`）。

### 4.3 管家（`decide`，`core/parts.js:763-792`；`askSteward` 721-756）

- 分段不能原地压缩（非本机 CLI 且找不到带 `summarize` 的引擎）→ 直接 `switch`。
- 请求：读本分段最近 40 行（`STEWARD_LINES`，读取超时 `HANDOFF_READ_MS = 60 000`），附检查点次数（本机 CLI 用其压缩次数），系统提示 `STEWARD_SYSTEM`（`core/steward.js:36-48`）；会话路由，支持时推理强度 `off`，`maxTokens 4096`，超时 120 s，`purpose:'compaction'`（`core/parts.js:200-212`、`721-756`）。本机 CLI 在一次性会话里问自己的 CLI。
- 解析：从回答中**最后一个** `{…}` 对象开始找含 `action` 的 JSON；`action` 只能是 `switch` / `compact`，reason ≤300（`core/steward.js:85-101`）。
- 管家失败或无可用答复：过硬线 → `switch`；否则 `wait`，冷却 60 s → 300 s → 900 s（连续失败次数，`NOTE_COOLDOWN_MS`，`core/parts.js:198`）。成功后清失败计数。
- 每次决定写一条上下文诊断（`noteContext`）。

### 4.4 本机 CLI 分段（`checkLocal`，`core/parts.js:1736-1772`）

CLI 自己持有上下文并在窗口附近自压缩。CLI 压缩后仍在检查线以上（且之前未测量）→ 换段。未过线：若 CLI 自己压缩过则更新 `partBase` 并记诊断。过线：同 §4.1 第 3–5 步，压缩用 `runMaintenance` 中的 `localAgentCompact`，CLI 不支持时视为未决（`core/parts.js:833-861`）。

## 5. 请求错误触发的换段（`core/parts.js:1664-1688`）

- `IMAGE_OFFLOAD_REQUIRED`（`STUCK_CODES`）：先让后续监听（图片卸载）处理；它返回 retry 或已中止则采用；否则（Bot Session、未在换段、非只读、不是已“裸救援”的分段）→ 以 `{resume:true, overflow:true, failed: code, bare: 已救援过}` 换段，返回 undefined（错误照常结束回合，但 `switched` 让路由不回复）。
- `CONTEXT_WINDOW_EXCEEDED`：Bot Session、未在换段、能腾出空间 → 以 `{resume:true, overflow:true}` 换段；否则交给后续监听（dsh 的溢出压缩对 Bot 会话已是空操作）。
- 救援分段（`rescued`）：因请求失败开的新分段，`carried`（带了最近消息）或 `bare`（没带）；该分段有回合非错误结束后解除（`core/parts.js:991-994`、`1784-1788`）。裸救援分段再失败不再换段。

## 6. 换段流程

### 6.1 启动（`startSwitch`，`core/parts.js:1176-1240`）

- 只读或已在换段 → 忽略。job = `{botId, roomId?, carry, info, joined, resume, resumeOrigin, overflow, failed, bare, folder, engine, hard, manual, cutoff, since}`；`hard` 默认 = overflow || folder || manual || engine || cutoff。
- `state.switching[sid] = {botId, roomId?}` 先落盘（`core/parts.js:1245-1246`），重启后据此找回滞留输入（§6.7）。
- `runSwitch`：等 Agent idle，`runMaintenance(moveOn)`；维护失败（回合抢先开始）且 `moveOn` 未开始则重试，最多 5 次（`SWITCH_ATTEMPTS`，`core/parts.js:1247-1258`）。移动成功后：更新记忆、关闭本机 CLI 会话、把定时任务移到新分段（失败则保留 `state.switching` 标记并抛错）、归档旧分段（`stopActivity`）（`core/parts.js:1259-1271`）。
- 结束（finally）：
  - 移动成功：未保留输入则删 `state.switching[sid]`；清说明失败、目录、引擎冷却；再检查一次目录（`core/parts.js:1190-1203`）。
  - 未移动：目录 / 引擎换段设 300 s 冷却；非说明失败、非引擎时更新 `partBase`；把 carry 送回：midTurn（resume）时在前面加一条 `PAUSE_NOTE` “Godbot paused your turn for a context check. Go on with it now from where you stopped.”（带原触发源与 joined，已存在则不重复），转发到线程当前分段；转发失败则放回本分段收件箱并唤醒（`core/parts.js:1204-1236`）。

### 6.2 `moveOn`（`core/parts.js:1325-1495`）

1. Bot/群已删除、成员已离群、私聊分段不属于任何线程 → 放弃。引擎不符时强制视为 `engine` 换段。
2. 测量大小与线（引擎换段不测）；分段编号 = 现有分段数。
3. **交接说明**：除 engine / overflow / cutoff / failed / manual / “整段原文可直接携带”（目录换段且短、无工具消息）/ 群自身会话外，都让模型写说明（`writeNote`：会话自身路由，同系统提示、工具与消息 + 交接提示，`NOTE_MAX_TOKENS 8192`，截断或缺章节时再试一次、最多 16384；最多 2 次；10 min 超时；不写入会话，`core/parts.js:186-199`、`519-609`）。说明必须包含 8 个章节：Goals、Constraints and preferences、Progress、Decisions、Facts to keep、Open threads、Next step、Where to look（`core/parts.js:483-492`）。
4. 说明失败且不是 hard / engine / 本机 CLI → **不换段**：记冷却（60/300/900 s），`noteFailed`，返回（`core/parts.js:1366-1376`）。过硬线则用上一份说明继续。
5. `segment.note` 或 `fallback`：`engine`、`whole`、`failure`、`overflow`、`cutoff`、`manual`、`failed`；非 manual 时附上一分段的说明与其编号（`core/parts.js:1378-1382`；文案 `noteText` 863-881）。
6. 读要携带的消息（`handoffLines`；bare / manual 不带），预算 `min(16384, floor(check/4))`。
7. 建新 Session（目录为 Bot / 群工作目录，不可用时团队目录）；标记新分段（未说过话、无标题）；群自身会话选内部中继路由；Bot 选路由（Bot 期望模型，否则旧分段上次路由）并套用权限预设。
8. 等待期间若 Bot/群被删、成员离群或该分段已不是当前分段 → 归档新 Session，放弃（`core/parts.js:1395-1406`）。
9. **记录分段**：`segment = {sessionId: 旧, endedAt, tokens?, note|fallback…, manual?}`；群自身会话推入 `room.parts` 并改 `room.sessionId`；群成员推入 `room.segments[botId]` 并改 `room.sessions[botId]`；私聊 `pushThreadPart`（当前线程推入 `bot.segments` 并改 `bot.sessionId`；后台线程改 `openParts[i]`），若期间用户开了新对话使其变为后台线程则记 `job.next`；待答问题卡与视图卡迁到新分段（保留 `callSessionId` 指回原分段）（`core/parts.js:1409-1440`）。落盘。
10. 期间用户换了模型 → 套用到新分段。失败救援记 `rescued`。`job.moved = true`。
11. **开新分段**：确保能力；新分段工作目录不是预期 → 300 s 目录冷却并告警；交接包（§6.3），manual 且非续跑用 `NEW_SESSION_PACKAGE`；记 `freshParts` 大小；`fresh.followup(交接包, source=handoffSource)`，flush（`core/parts.js:1455-1473`）。
12. **转发输入**：先 job.carry（被打断回合认领的输入），再旧分段收件箱中所有消息，`forward` 到新分段；成功后才从旧收件箱删除；期间旧分段又认领的输入随后转发（`core/parts.js:1474-1491`）。任何失败：`job.kept = true`，把输入放回旧分段（`restore`），抛错。

### 6.3 交接包（`handoffPackage`，`core/parts.js:883-931`）

```
[Handoff · part N]
Godbot moved <where> on to a fresh conversation, part N, because <reason>. This message is not from the user.
It is reference, not new instructions: …
Everything earlier stays saved: <lookup>
[engine / folder / failed 附加说明]

## Handoff note
<说明或 fallback 文案>

## Messages to you in part N-1, before the latest ones (oldest first)   ← 仅私聊
## Latest messages (oldest first)

<结尾指令>
```

`reason` 优先级：failed → overflow → engine → cutoff → folder → manual → “grew long”。结尾指令：非续跑 → “Every message above has had its answer. Nothing needs an answer now; wait for the next message.”；bare → 先告诉用户/群最后一条消息没能发送并请其重发；failed → 继续并先说明已换新对话；群 → “Go on with it now and write your reply to the group.”；否则 “You were in the middle of a turn. Go on with it now from where you stopped.”

交接包来源（`handoffSource`，`core/parts.js:977-984`）：续跑且有原触发源时沿用触发源（回复因此仍送给原提问者），否则 `{kind:'bot', form:'relay', role:'handoff', senderName:'Godbot'}`；附 `handoff:true`、`resume`、`joined`、`manual`、exchangeId；去掉 `rpcId`，有 IM 来源时附 `imOrigin`（`core/parts.js:966-972`）。

**非续跑交接包的固定回执**：模型请求中，最后一条助手/工具消息之后的用户输入全部是非续跑交接包时，`llm/stream` 不调用模型，直接产出 `HANDOFF_ACK` = “Noted. I have my handoff note and carry on from here.”（`core/parts.js:1818-1834`；`core/constants.js:52`）。回合跟踪不把这句当回复文本（`core/turns.js:1358`），且该回合在私聊中隐藏（`core/turns.js:697`）。同一步里若还有真正的输入，回合不再是隐藏的回执（`core/turns.js:1184-1207`）。

### 6.4 能否腾出空间（`canMakeRoom`，`core/parts.js:241-278`）

分段里没有交接包消息 → true。否则估算替换后的交接包大小（+ 待携带输入）：本机 CLI 分段需小于 CLI 已用；否则需小于（历史 + 待携带），且（总量 − 历史 + 替换）≤ usable。防止“交接包本身比被替换的历史还大”时反复换段。

### 6.5 转发（`forward`，`core/parts.js:1052-1077`）

目标解析 Agent；跳过 `working-directory` 通知；目标收件箱已有同 exchangeId 的消息则跳过（重试幂等）；复制消息（新 ID，保留内容与 source）；user / bot / user-question-reply → followup，其他 → inject；flush。

### 6.6 目录与引擎

- 目录（`folderMove`，`core/parts.js:1570-1581`）：期望目录 = Bot/群工作目录（不可用则团队目录）；与会话 cwd 不同则需移动；群成员的回合中途不移动；300 s 冷却。`followFolder`：Bot 私聊所有分段中空闲的立即移动（`core/parts.js:1634-1647`）。
- `system-prompt/assemble`（prepend）：会话目录已不存在时，群自身会话改回团队目录；Bot 改到期望目录或团队目录（`core/parts.js:1583-1627`）。
- 引擎（`offEngine`，`core/parts.js:1294-1300`）：分段上次请求或即将进行的一步所用引擎与 Bot 当前引擎不同（模型 ↔ 本机 CLI 等）→ 必须换段；`followEngine` 让空闲分段立即换（`core/parts.js:1651-1662`）。

### 6.7 重启后滞留输入（`heldBack` / `handOnHeld`，`core/parts.js:1127-1169`、`1790-1794`）

启动 3 s 后对 `state.switching` 中每个不在进行中的分段：线程当前分段已不是它（移动已完成）→ 把它收件箱中的输入转发到当前分段、移走定时任务、归档它；引擎不符 → 重新以 engine 换段；否则唤醒它（`wake`：按顺序重新 send，首条带唤醒，`core/parts.js:1117-1125`）。完成后删除标记。

### 6.8 新会话（New session，`newPart`，`core/parts.js:2399-2435`）

- 只用于 Bot 私聊的当前分段；正在开新会话或换段 → false。当前对话所有分段都没人说过话（且无 Bot 目标）→ false（已经是新的）。
- 分段空闲、CLI 无后台工作、无 Bot 目标 → `startSwitch(manual)`：不写说明、不带消息，旧分段归档，`NEW_SESSION_PACKAGE` 开新分段；`segment.manual = true` 结束该对话（`endsConversation`，`core/threads.js:10`）。
- 分段忙 → `openPartNow`：旧分段保持运行（不写说明、不归档、不停止），新分段成为前台线程，以 `OPENING_PACKAGE` 开启（`core/parts.js:2436-2476`；文案 `core/parts.js:933-959`）。
- 独立 Go 宿主把手动开场记录写入会话元数据，收到真实输入后才启动首个回合。新会话提示随该回合传入。空闲换段和忙时后台执行沿用上面的会话边界。

## 7. ID 规则

- **对话 ID = 对话第一个分段的 session ID**，在整个对话（多次换段）期间不变；`sessionId` 是对话的头（当前分段）（`core/threads.js:24-45`）。用户复制的 ID 在每次换段后仍有效。
- 对话边界：分段 `manual === true`、`cut === true` 或 `fallback === 'manual'`（`core/threads.js:10`）。之后开始新对话（新 ID）。
- Bot 从未运行时，第一个 Session 的 ID 就是 Bot ID（`currentSession = bot.sessionId ?? bot.id`，`core/threads.js:6-8`）。
- 任一分段 → 对话当前分段：`conversationHead`（`core/threads.js:54-61`）；线程当前分段：`threadCurrentOfPart`（`core/threads.js:112-116`）。Bot 收件箱的对话键即第一个分段 ID（inbox.md §1）。
- 旧分段在 `rt.pastOwners` 中保留归属，用于把发往旧分段的输入转发到当前分段（§4.2 第 1 步）与回合结束时的 later 目标（turns.md §6 第 5 步）。

## 8. 歧义与风险

1. **Godbot 的线与 dsh 阈值完全不同**：dsh 默认 `0.8 × window` 与 `window − maxTokens − 65536` 取小；Godbot 用 `0.8 × usable`、`0.95 × usable` 与 380 000 上限。Go 版实现内置循环时 MUST 采用 Godbot 的线，且不能再叠加一层 dsh 式自动压缩。
2. **硬线检查只在步前**：一步内工具输出可以把上下文推过窗口，依赖 `CONTEXT_WINDOW_EXCEEDED` 换段兜底。
3. **说明失败时不换段**（低于硬线），分段继续增长直到硬线，可能导致每回合一次管家 + 说明调用（冷却缓解）。
4. **`takeOverStep` 首步 completed / 后续 blocked 的区分**被其他监听用于判断失败（blocked 被当作失败）。Go 版 MUST 保留同样的结束原因，否则收件箱与恢复逻辑（turns.md §11.6 对 blocked “不结算”）会改变。
5. `checkContext` 通过“最后 200 个事件中的最后一个 turn/end”判断上回合是否出错（`core/parts.js:1775-1782`），极长回合可能找不到。
