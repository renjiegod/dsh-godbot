# 审批语义（approvals）

引用约定见 [README.md](README.md)。覆盖：dsh 审批服务与权限预设、Godbot 的审批卡片与竞答、工作区执行策略（ask/deny）、
取消与重启、本机 CLI（Claude Code `can_use_tool`、Codex approval、ACP `session/request_permission`）的原生审批桥接。

## 1. dsh 审批服务 [dsh]

### 1.1 请求与结果

- waterfall 事件 `'approval/request'(req, next) → Promise<ApprovalOutcome>`，只分发给该 Agent 作用域的监听（`dsh/dsh-user-approval/src/types.ts:78-92`；`index.ts:306-310`）。
- 载荷：`{agent, toolName, callId?, reason?, displayReason?:{en,…}, signal?}`（`types.ts:63-76`）。**没有参数、风险等级、选项列表**；参数通过 `callId` 指向已记录的 `tool/call` 查找（`index.ts:124-127`）。
- 结果是封闭集合：`'allowed-once' | 'rejected' | 'cancelled' | 'unavailable'`（`types.ts:32`）。唯一的授权是 `allowed-once`，**没有 “always / 本会话一直允许” 的作用域**（`index.ts:2-3`、`238`）。
- 审计事件（只写日志）：`approval/asked {id, toolName, callId?, reason?}` 与 `approval/decided {id, outcome}`，每个请求恰好一对（`types.ts:44-58`；`index.ts:251-260`）。

### 1.2 `ApprovalService.request` 流程（`dsh/dsh-user-approval/src/index.ts:242-333`）

1. 必须有打开的回合（`turn/start` 未配对 `turn/end`），否则在追加任何事件前抛错（`index.ts:244-250`）。
2. signal 已中止 → `cancelled`（`index.ts:295`）。
3. 生效策略为 `never` → `rejected`，不调用监听（`index.ts:301`）。策略来自最后一条 `approval/policy {policy, source?}` 事件，默认 `ask`（`index.ts:31-47`、`170-172`、`270-272`）。
4. 运行 waterfall；链尾默认 `unavailable`。返回值不在集合内或监听抛错 → `unavailable`（`index.ts:306-318`）。
5. 有 signal 时，中止立即解析为 `cancelled`，之后的回答被忽略（`index.ts:319-332`）。
6. **服务内没有超时**。

### 1.3 谁会发起审批

- 工具管线：`tools/pre-execute` 决定 `{kind:'ask'}` 时调用（`dsh/dsh-tools/src/contracts.ts:366-379`；`pipeline.ts:200-206`、`440-481`）。结果映射：allow、`APPROVAL_REJECTED`、`APPROVAL_CANCELLED`、`APPROVAL_UNAVAILABLE`；调用方已取消且审批返回 cancelled → “aborted before dispatch”（`pipeline.ts:208-210`）。
- 沙箱升级：工具参数 `sandbox_permissions` + `justification`；只允许 `read-only → {workspace-write, danger-full-access}`、`workspace-write → danger-full-access`；原因文本 `escalate sandbox to <mode>: <justification>`；**授权只对这一次调用有效**（`dsh/dsh-sandbox/src/escalation.ts:64-67`、`200-263`）。
- Godbot 自己的调用点见 §5、§6。

### 1.4 权限预设（`dsh/dsh-permission-presets/src/index.ts`）

- 预设 = `{sandbox, approval:'ask'|'never', name?, description?}`（`index.ts:58-67`）。
- 默认表：`workspace-write` = 沙箱 workspace-write + ask；`danger-full-access` = 沙箱 danger-full-access + never（`index.ts:182-191`）。**默认表里没有 `read-only` 预设**，但 `read-only` 是合法沙箱模式（`dsh/dsh-sandbox-policy/src/session-mode.ts:42`），沙箱策略默认就是 `read-only`（`dsh/dsh-sandbox-policy/src/index.ts:138`）。
- 保留名：`custom`（无匹配时推导）、`auto`（`{danger-full-access, ask}`，仅自动审查注册时出现）（`index.ts:73-86`、`209-211`、`306-316`）。
- 预设**不自动批准**任何东西：`never` 表示一律 `rejected` 且不提示（`dsh/dsh-user-approval/src/index.ts:62-67`、`301`）；`danger-full-access + never` 能无审批运行是因为沙箱不限制、无需升级（`dsh/dsh-sandbox-policy/src/index.ts:72-73`）。
- 切换预设追加 `permission/preset {preset}`（变化时），再仅对变化的维度追加 `sandbox/mode`、`approval/policy`（`index.ts:403-418`）；新会话写入默认预设三条事件（`index.ts:429-457`）。当前预设 = 最后选中且仍匹配的 → 表中第一个匹配的 → `custom`（`index.ts:348-361`）。

### 1.5 取消与重启 [dsh]

- 回合取消：`exec.signal` 中止 → `cancelled`，仍追加 `approval/decided {cancelled}`，工具结果为 “aborted before dispatch”（`index.ts:319-325`；`dsh/dsh-tools/src/pipeline.ts:208-210`）。
- 待审批只在内存中，**重启不恢复**；崩溃修复合成 `turn/end {interrupted}` 并为已开始的调用补 `TOOL_OUTCOME_UNKNOWN`，不补 `approval/decided`（`dsh/dsh-session/src/repair.ts:18-96`）。

## 2. Godbot 的权限预设 [Godbot]

- Bot 的预设存于 `bot.permission`，群可设 `room.permission` 覆盖所有成员在该群的会话；每次新建分段或群会话都重新套用（`core/permissions.js:1-5`、`36-40`；换段时 `core/parts.js:1393-1394`）。
- 可选项 = dsh 目录去掉 `auto`（只对单个会话有效，不能作为 Bot 或群的设置）（`core/permissions.js:6-20`、`42-50`）。
- `setPermission` 先写 `bot.permission` 再逐会话应用；并发设置以最新请求为准，被取代的请求不再写会话（`core/permissions.js:52-70`）。
- 故障切换到备用 Bot 时，权限预设 MUST 一致（`core/failover.js:309`、`335-338`）。

## 3. 审批卡片与竞答（`core/approvals.js`）[Godbot]

`approval/request` 监听是 prepend，排在 dsh 自带回答方之前（`core/approvals.js:26-27`、`99`）。

### 3.1 记录

请求所属会话是团队会话（群成员会话的 `groupOwners` 或私聊 `chatOwners`）时建记录，否则直接 `next()`：

`{id: uuid, sessionId, botId, roomId?, tool: toolName, reason: reason≤500, detail: callDetail(sessionId, callId), at}`（`core/approvals.js:28-42`）。

`callDetail`（`core/turns.js:851-858`）从 live entry 中该调用的参数取 `text` = `description|justification`（≤300）与 `code` = `command|cmd|file_path|path|url|query`（≤400）。

建立后依次（MUST）：记入 `pending`；`rt.noteApproval(sessionId, {tool, reason≤200})` 写进 `inflight.json` 的回合记录（turns.md §11.1）；`approvalWaiting` 发手机通知 `{kind:'approval', sessionId, roomId?, title?, text: tool}`（`core/mobile.js:247-250`）；向监听者发 `open {…entry, answerable:true}`（IM 据此发审批卡，`core/im/index.js:1510-1520`）。

结算（`settle`）：从 pending 删除、`noteApproval(sid, undefined)` 清除（关机中保留，`core/resume.js:428-429`）、发 `settled {id, outcome}`；重复结算无效（`core/approvals.js:47-53`）。

### 3.2 私聊：与 dsh 卡片竞答（`core/approvals.js:54-91`）

1. 把请求的 signal 换成自己的 `linked` AbortController 的 signal（dsh 卡片看到的是它）。
2. 原 signal 已中止 → `cancelled`；否则原 signal 中止时 → `cancelled`。
3. 调 `next()`（dsh 的卡片 / SDK / ACP 回答方）：
   - 它先返回 → 采用它的结果。
   - Godbot 侧先回答（团队通道、IM、手机）→ resolve 该结果，然后中止 `linked` 让 dsh 卡片撤下。
   - `next()` 抛错 → 记录以 cancelled 结算并把错误抛给调用方（不挂起）。

### 3.3 群成员会话：只由 Godbot 回答（`core/approvals.js:92-98`）

群成员会话在 dsh 界面中隐藏，dsh 卡片永远不会被看到，所以 MUST NOT 调 `next()`：
- 先 `yieldRoomTurn(sessionId)`：该成员的群轮次等待者以 `{approval:true}` 结束，轮次不等它（`core/groups.js:838`、`792`）；之后投递给该成员的召唤也立即让出（`core/groups.js:804`）。
- 等 Godbot 侧回答；signal 中止 → `cancelled`。

### 3.4 回答

- 团队通道 `approval-answer {id, choice}`（`core/channel.js:689-691`）；共享工作区与团队工作区接口（`host/shared-workspace.js:357`、`host/team-workspace.js:38`）；IM 卡片按钮（`core/im/index.js:724-728`）。
- `answerApproval(id, choice)`：记录不存在或不可回答 → 错误码 `bot/stale` “This approval is no longer open”；`choice` 只能是 `allow` → `allowed-once`、`reject` → `rejected`，其他 → `bot/invalid`（`core/approvals.js:9`、`102-109`）。
- **竞答**：先到者生效，后到者得到 `bot/stale`。

### 3.5 视图与影响

- `approvalsView()` → `[{id, sessionId, botId, roomId?, tool, reason, detail, at, answerable}]`，放在团队状态 `work.approvals`（`core/approvals.js:100`；`core/channel.js:239`）。
- 有待审批的 Bot 活动显示为 `alert`，优先于其他活动（`core/turns.js:724`）；状态行显示 “waiting for the user's approval to run <tool> …”（`core/handoffs.js:426-429`）。
- `waitsForApproval(sessionId)` 阻止该会话作为故障切换源（`core/failover.js:310`）。

### 3.6 取消

- 回合取消 → dsh signal 中止 → 两种模式都解析为 `cancelled`。
- 群成员会话离开群或被弃用（`retireGroupSession`）→ `cancelApprovals(sessionId)`，该会话所有待审批以 `cancelled` 结算（`core/approvals.js:111-115`；`core/store.js:597`、`609`）。

### 3.7 重启

- 待审批不恢复（dsh 与 Godbot 都只在内存）。
- `inflight.json` 回合记录中的 `approval` 让续跑消息说明 “You were waiting for the user's approval to run <tool> (<reason>); that request is gone, so ask again if you still need it.”（`core/resume.js:41-46`）。收件箱续跑行同样带上（`core/inbox.js:368-375`）。

## 4. 问题卡（ask_user）与审批的关系

- Bot 的问题卡与视图卡存于 `state.questions[sid]`、`state.views[sid]`。任何用户消息或问题回答到达该会话即以 `replied` 关闭两种卡片（`core/turns.js:1319-1331`）。
- 回答问题卡用 `answerQuestion`（turns.md §3.3），回答作为 `user-question-reply` followup 开新回合。重启后 `questionReplies` 让续跑提示读取已保存的回答（`core/resume.js:44`、`408-412`）。
- dsh 的 timed ask：超时返回 pending，晚到的回答以 steer 注入 `source {kind:'user-question-reply', callId, outcome:'answered'}`（`dsh/dsh-user-questions/src/index.ts:169-274`）。

## 5. 工作区执行策略（governance）[Godbot]

`state.executionPolicies`（最多 100 条）：`{id, name, tool, botId?, target?, origin, effect: 'deny'|'ask', enabled}`（`core/governance.js:44-56`、`240`）。

- **来源（origin）**：每个回合记录合并后的来源 `{kind, rootKind?, actor?, unattended?, readOnly?}`。`user/message` 的来源：用户 → 已登记的 `rpcId` 来源或 `person`；问题回答 → `person`；定时 → `schedule`（检查型定时为只读）；relay → `godbotInitiator`，或以发送方 Bot 委派，kickoff 为 `service`（`core/governance.js:98-111`）。回合开始前到达的来源先暂存，开始时生效；回合中到达的合并进当前来源；回合结束清除（`core/governance.js:131-147`）。来源同时写入账本 `origin-<sid>`。
- **判定** `decideExecution`（`core/governance.js:33-38`）：来源只读且动作非只读 → deny（“此自动化只检查并反馈”）；匹配规则（Bot、来源、目标前缀、工具名/`*`/`changes`/前缀通配）中 deny 优先于 ask；无匹配 → allow。只读工具清单见 `core/governance.js:7-18`。
- **执行**（`tools/execute`，prepend，`core/governance.js:200-209`）：工具调用归属的团队会话（子代理沿 `parentSession` 向上找，最多 12 层，`core/governance.js:149-160`）。每次判定写审计账本 `tool-governance-audit`。deny → 抛错 “工作区执行策略已拒绝 · <规则名>”。ask → 通过 dsh `approval.request`（原因 `<规则名> · <来源> · <工具>`）；非 `allowed-once` → 抛错；批准后**重新判定**，期间规则变为 deny 或换成另一条 ask 规则 → 抛错“审批等待期间执行策略已改变，请重试”（`core/governance.js:170-198`）。
- 收件箱引导要求新旧来源对所有规则的适用性完全相同（`allowInboxSteer`，`core/governance.js:259-268`）。

## 6. 本机 CLI 的原生审批桥接 [Godbot]

本机 CLI Bot 的模型请求由适配器执行；CLI 自己的权限提示被桥接成一个 dsh 工具调用 `approve_agent_action`，从而走普通的审批卡片。

### 6.1 各 CLI 的来源事件

| CLI | 原生请求 | 选项 | 出处 |
|---|---|---|---|
| Claude Code | stream-json `control_request`，`subtype:'can_use_tool'`（启动参数 `--permission-prompt-tool stdio`、`--permission-mode <mode>`；Godbot MCP 工具 `--allowedTools mcp__godbot` 免审批） | `allow`（allow_once）/ `deny`（reject_once）；回复 `control_response`：allow 回 `{behavior:'allow', updatedInput}`，否则 `{behavior:'deny', message:'The user denied this action.'}`；`changes` = 工具不在只读集合 `Read/Glob/Grep/LS/WebFetch/WebSearch/TodoWrite/NotebookRead` | `core/local-agents/claude.js:57`、`179-193`、`306-322` |
| Codex（app-server） | `item/commandExecution/requestApproval`、`item/fileChange/requestApproval`、`execCommandApproval`、`patchApproval` | 来自 `availableDecisions`（缺省 accept/decline）；`accept`/`acceptForSession` 视为 allow_once；未回答回 `decline`。线程参数 `sandbox: mode`，`approvalPolicy: danger-full-access ? 'never' : 'on-request'`；Godbot 自己 MCP 服务器的 `mcp_tool_call` 征询自动接受 | `core/local-agents/codex.js:168-206` |
| ACP（Cursor、Devin、Antigravity…） | `session/request_permission` | 原样转发 agent 的选项；Godbot 自己 MCP 工具且有 allow_once → 自动选择；`null` 回复 → `{outcome:'cancelled'}` | `core/local-agents/acp.js:230-261` |

### 6.2 适配器处理（`core/local-agents/adapter.js:1189-1201`）

1. **预设先答**（`presetAnswer`，`core/local-agents/adapter.js:1513-1518`）：会话预设为 `danger-full-access` → 选 allow 选项；`read-only` 且动作会改动 → 选 reject 选项（没有则拒绝）；其余 → 问用户。
2. 问用户：结束当前流块，适配器状态置 `suspended`，发出 `approve_agent_action` 工具调用 `{action, detail?}`（dshCallId = 权限事件 id），以 `finish {kind:'tool-calls'}` 结束本次模型请求；记录 pending，等工具结果。
3. dsh 执行 `approve_agent_action`（只挂在本机 CLI Bot 的作用域，`rt/local-agents.js:1002-1033`）：调用 `approval.request({toolName, callId, reason: action+detail≤500, displayReason, signal})`，返回 `JSON {"decision": "allow"|"deny"}`。
4. 下一次模型请求把工具结果交还适配器：**只有**结构化的 `{"decision":"allow"}` 才选 allow 选项（优先 `allow_once`），错误、解析失败、拒绝都视为拒绝（`pickAllowOption`，`core/local-agents/adapter.js:1494-1505`；`optionOf` 1507-1510）。一次性允许不改动 CLI 自己保存的规则。
5. 用户消息**永远不会**解答一个待定的 `approve_agent_action`，只有该工具自己的结果可以（`core/local-agents/adapter.js:674-676`）。
6. 适配器释放或压缩期间到达的权限请求 → 回复 `null`（拒绝 / cancelled）（`core/local-agents/adapter.js:1401`）。

### 6.3 预设解析（`presetFor`，`rt/local-agents.js:795-822`）

按顺序：群/Bot 指定 `read-only` → read-only；执行策略对该来源要求只读（`nativePreset`：来源只读，或对 `approve_agent_action` 有 `*`/`changes` 的 deny 规则 → read-only；有任何适用规则 → workspace-write，`core/governance.js:269-275`）→ read-only；dsh 会话当前预设：read-only → read-only；解析为沙箱 read-only → read-only；workspace-write + ask → workspace-write；**只有**验证过的 `danger-full-access`（沙箱 danger-full-access + never，且没有策略强制、没有更窄的指定）才返回 danger-full-access；沙箱策略为 read-only → read-only；其余 → workspace-write（终端模式为 custom）。读取失败不能授权自动批准。

### 6.4 权限收紧

本机 CLI 会话以 `danger-full-access` 打开后，若会话出现 `permission/preset`、`sandbox/mode`、`approval/policy` 事件且新预设不再是 danger-full-access → 关闭原生会话，提示“会话权限已收紧，请在新的权限下重新运行。”（`rt/local-agents.js:885-897`）。终端租约同样撤销（`rt/terminal-lease.js:141-143`）。

## 7. 歧义与风险

1. **没有超时**：dsh 与 Godbot 都不对审批计时，回合可以无限期挂起；群成员会话通过让出轮次避免阻塞群，但成员会话本身一直等待。
2. **只有一次性授权**：Go 版计划中的 “read-only / workspace-write / danger-full-access 三档预设” 中 read-only 不在 dsh 默认表里（§1.4），Godbot 却在多处把 `read-only` 当作预设名（`rt/local-agents.js:799`、`core/permissions.js`）。需在 P2 明确 Go 版的预设表是否包含 read-only。
3. **私聊竞答对 signal 的替换**：Godbot 把 `request.signal` 换成自己的 linked signal 后，若 dsh 回答方在 Godbot 结算之后才读取 signal，可能看到已中止状态（`core/approvals.js:57-66`）。按现状实现。
4. **审批记录在关机时保留在 `inflight.json`**，但 `approval/asked` 无配对的 decided 留在 dsh 日志中，被视为崩溃尾部（`dsh/dsh-user-approval/src/index.ts:246-248`）。
