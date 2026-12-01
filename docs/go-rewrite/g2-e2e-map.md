# G2 冻结 e2e 用例到 Go 测试入口的映射

门槛 G2（实施方案 P2）：假模型下，私聊回合、工具调用、审批、引导、重启续跑的 e2e 用例在 Go 宿主通过；模型请求与 JS 宿主录下的
在语义上一致；DeepSeek、Anthropic 兼容、OpenAI 兼容三类真实供应商各冒烟一次。

本文把这些要求落到两类入口上：

- **Go 宿主入口**：`internal/app` 的 `TestG2*`（入口表在 `g2_test.go`）。每个入口在一次性 `GODBOT_HOME` 上起可写 Go 宿主
  （`godbot serve --writable`），官方 DeepSeek 路由指向 `internal/testutil/fakemessages`（`test/e2e/model.mjs` 的 Go 移植：同样的
  Messages 流、`/models`、会话请求头和默认回复，另能让回复挂起、返回工具调用、在 max-tokens 处截断），经 HTTP 驱动团队通道
  （`POST /api/godbot/team`、RPC、SSE），动作与冻结用例相同（`g2_harness_test.go`）。需要注入工具的入口在测试进程内起宿主；
  `TestG2RestartResume` 由测试二进制以子进程运行宿主（`TestMain` 的 helper），能真正 SIGKILL。六个入口都已实现（P2.6）；入口表的
  `rest` 列写明各入口留给后续步骤的部分。`TestG2GateMatchesTheMap` 核对入口表、本文、release 套件（`test/e2e/suites.mjs`）和语义用例登记表
  （`internal/semspec`）一致。
- **冻结 e2e 用例**：`node scripts/e2e.mjs --host go` 用 Go 宿主驱动 `test/e2e/go-host.mjs`（`HostDriver`）跑 G2 套件
  `test/e2e/go-g2.mjs`，并用 `--replay-golden contracts/golden/release-v0.2.71` 比对模型请求（§5）。改 `test/` 与 `scripts/`
  在 `docs/go-rewrite/parity.json` 登记（`scripts/go-rewrite/check-parity.mjs`）。

步骤编号 P2.1–P2.7 对应实施方案 P2 的七步：会话事件库写路径、回合引擎、内置 Agent 循环、模型网关、工具与审批、写端点、前端。

## 1. 假模型与请求头

| 项 | 冻结 JS 宿主 | Go 宿主 |
|---|---|---|
| 假模型 | `test/e2e/model.mjs`：`POST …/messages`（流式与非流式）、`GET …/models` | 同一个文件。Go 测试经 `internal/testutil/fakemodel` 起它（需要 Node 24；CI 的 go-checks 已装） |
| 路由 | Bot 模型 `deepseek-official/deepseek-flash`，供应商 baseURL 指向假模型的 `http://127.0.0.1:<端口>/v1` | 同样的引用。DeepSeek 供应商走 Messages 线协议（dsh 的 `dsh-llm-deepseek` 就是 Messages 线协议） |
| 会话归属请求头 | dsh 的 DeepSeek 适配器发 `x-deepseek-harness-session-id`（`dsh-llm-deepseek/src/adapter.ts:151`） | 发 `x-godbot-session-id`（`internal/llm.SessionHeader`），**不再**发旧头 |
| 假模型怎么读 | `call.sessionId = headers['x-godbot-session-id'] ?? headers['x-deepseek-harness-session-id']`（`test/e2e/model.mjs:21`） | 同左，两种宿主都能跑 |
| 其他请求头 | `anthropic-version: 2023-06-01`、`accept: text/event-stream`、`x-deepseek-harness-user-id`；压缩请求另带 `x-deepseek-harness-compact: 1` | `anthropic-version`、`accept`、`content-type`、`user-agent`；DeepSeek 路由的压缩请求（`Purpose: compaction`）照发 `x-deepseek-harness-compact: 1`；用户 ID 头只在路由配置了 `UserID` 时发（Godbot 没有 dsh 的匿名用户 ID，默认不发）。两者对官方接口是否有作用仍待真实冒烟确认 |

会话头的值 MUST 是团队通道报告的会话（分段）ID：用例按它筛模型请求（BOT-RESTART-RESUME 的 `call.sessionId === part`，E4 的
`reworkCalls.every(call => call.sessionId === actual.sessionId)`），golden 也以 `host:sessionId` 为键归组（`test/e2e/compare-golden.mjs:290-299`）。

已验证：`internal/llm` 的 `TestProtocolConformanceWithFixtureModel` 对四种协议跑同一组用例：Anthropic Messages 与 DeepSeek 对真实的
`model.mjs`，OpenAI Chat 与 Responses 对 Go 假模型 `internal/testutil/fakeopenai`（冻结的 `test/` 只会 Messages，未改）。用例覆盖文本回复、
工具调用与工具结果、429 带 Retry-After、5xx，且假模型读到的 `sessionId` 就是请求的会话 ID；不带会话时读到 `null`。

## 2. 模型请求的语义对照

G2 要求 Go 宿主发给假模型的请求与 golden 在语义上一致。比对规则在 `test/e2e/compare-golden.mjs:240-300`：

- 比 `model`、去掉 system 消息后的消息序列、工具列表。golden 里的工具只录了**名字**（`test/e2e/golden.mjs:144`），所以 Go 提供给模型的工具名集合
  MUST 与 JS 一致（内置工具沿用 dsh 的名字，决策 5）。
- 用户消息里这些块不参与比较：`[Bot team setup]` 问候、空交接包、定时变更提示，以及 dsh 的驱动提示——
  `<system-reminder>` 开头的“The following information describes your current session”与技能目录、“Time sampled while preparing turn”、
  “You are an AI agent powered by DeepSeek Harness.”。
- **运行时提示（P2.3 已定）**：Go 把 dsh 原先放在用户消息里的运行时提示（工作目录、平台、日期）放进 system 提示的 `<runtime>` 段，
  比对时随 system 消息整体忽略；Go 不发 “The following information describes your current session” 与 “Time sampled while preparing turn”
  这两种用户消息。为了不让 system 提示每步都变（会打断供应商的前缀缓存），运行时事实只精确到日。dsh 的 harness 身份句
  “You are an AI agent powered by DeepSeek Harness.” 也在 system 提示里（`internal/agent/prompt.go`）。
- **文案必须照搬**：BOT-RESTART-RESUME 用续跑正文里的 “DeepSeek Harness restarted while you were working on this” 识别续跑请求
  （`core/resume.js:41-46`），补投头 “DeepSeek Harness restarted before it could reach you”（`core/delivery.js:31-32`）也进 golden。
  Go 版 MUST 逐字保留这些发给模型的固定文案，不随品牌改名。

入口：`TestG2ModelRequestParity`，以及对 G2 用例跑 `--replay-golden`。

`TestG2ModelRequestParity`（P2.6 已实现）在 Go 宿主上重放 E0、CONVERSATION-TOOLS 与 BOT-RESTART-RESUME，按上面的规则（移植自
`compare-golden.mjs` 的 `modelRequests`）与 golden 比对：模型、去掉 system 消息与被忽略块后的消息序列、工具调用的名字与参数。
两处归一：生成的 ID（UUID 与 golden 的 `<id:N>`）记为 `<id>`；相邻同角色消息合并为一条（dsh 的 DeepSeek 适配器在线上就把它们合并，
Go 的编码器分开发送，Messages 线协议把两者读作同一轮）。工具名：golden 只录名字，宿主接入 `internal/tools.Set` 后 Go 每个请求提供的
工具名集合与 JS 逐个请求**相等**（模型路由的 Bot 71 个）。三个用例的消息序列与工具名都与 golden 一致。

## 3. 逐项映射

“G2 范围”指 G2 必须在 Go 宿主上通过的部分；“其余依赖”是同一用例里要等其他阶段的部分。一个冻结用例只有在其余依赖都就绪后才能整条转绿；
在那之前，G2 以 Go 入口测试加该用例的 G2 范围为准。

### 3.1 私聊回合 → `TestG2PrivateChatTurn`

| 冻结用例 | G2 范围 | 其余依赖 |
|---|---|---|
| E0 | 新建 `deepseek-official/deepseek-flash` Bot，等问候；输入框发消息，回复出现在 `[data-chat-flow]`；`chat` 读回同一回合；重启后 `sessionId` 与历史不变；模型头与推理强度显示 | 安装与插件管理器、侧栏首绘（P7 桥接与安装）；`a.model.models` 读 `/models`（P2.4 模型目录） |
| CONVERSATION-TOOLS | 输入框发送，长回复渲染，最后一条回复的工具栏可点 | 可写会话视图（P2.7） |
| DRAFT-ATTACHMENTS | 草稿图片随消息发出，模型收到图片输入 | 附件存储（P2.1）、图片输入（P2.4） |
| NEW-SESSION | Bot 私聊新开分段，未说过话的分段被复用 | 换段（P2.3） |

语义用例：SEM-TURN-001、002、012、013、018，SEM-ROUTE-004，SEM-LOG-001、004、005、008。

### 3.2 工具调用 → `TestG2ToolCalls`

| 冻结用例 | G2 范围 | 其余依赖 |
|---|---|---|
| WORKSPACE-CAPABILITIES | 模型路由 Bot 调团队工具（`remember`、`show_component`），工具时间线与结果读回 | 记忆、组件、远程回答与看板评审（P4） |
| DELEGATED-TOOL-DETAILS | `turn-process`、`chat-tool` 读出工具输入、输出与工作目录 | 看板发起的委派（P4） |
| BOT-DELIVERY-INBOX | 模型 Bot 调 `list_bots`；工具结果按模型顺序提交 | 持久收件箱、原生 CLI 引导（P3、P4） |

没有冻结的 release 用例让模型 Bot 调 dsh 内置工具（shell、文件读写、glob/grep）。`TestG2ToolCalls` 必须自己覆盖：并行工具上限 10、
max-tokens 时不执行该步工具、取消时的 `ABORTED` / `ABORTED_BEFORE_DISPATCH`、工具调用写成文字时重试一次。

语义用例：SEM-TURN-006、007、010，SEM-CANCEL-004，SEM-ROUTE-010，SEM-LOG-002。

### 3.3 审批 → `TestG2Approval`

| 冻结用例 | G2 范围 | 其余依赖 |
|---|---|---|
| E4 | 模型路由的评审 Bot 调 `mcp__tickets__write` → 审批卡片 → `approval-answer allow` → 恰好一次上游写入；拒绝时零次 | 自动化 CLI `run/wait/export`、任务评审（P4）。MCP 连接器已在 P6 接上，冻结文件停在 `E4.mjs:16` 打开任务看板 |

- JS 用例用 dsh 插件 `test/e2e/fixtures/ticket-policy.mjs`（`tools/pre-execute` 对该工具返回 `ask`）注入审批。Go 宿主没有插件，
  用测试接缝“审批策略文件”（仅 `GODBOT_TEST=1`）表达同样的规则；Go 驱动把 `installTicketPolicy` 翻译成写这个文件。P2.5 已实现
  （`internal/tools` 的 `TestPolicyPath`）：文件在 `GODBOT_TEST_APPROVAL_POLICY`，否则 `$GODBOT_HOME/test-approval-policy.json`，每次调用重读，
  规则为 `{"tool", "argPrefix"?, "decision"?: "ask"|"deny", "reason"?}`，格式见 [tools.md](tools.md) §6。
- E2 是本机 CLI 的原生审批（Claude Code `can_use_tool`），属于 P3/G3，不在 G2。
- `TestG2Approval` 不等 P4：直接对一个私聊里的模型 Bot 发需要审批的工具调用，覆盖竞答、拒绝、取消、`never` 策略和重启后审批失效的续跑说明。

语义用例：SEM-APR-001、002、004、005、006、007、011，SEM-RES-008。

### 3.4 引导 → `TestG2Steer`

| 冻结用例 | G2 范围 | 其余依赖 |
|---|---|---|
| BOT-USER-FOLLOWUP | 输入框“插话发送”按钮对排队消息执行 `updateQueue{steer}`；被引导的回合号为前一回合 + 1；`stop-chat` 后状态读回 | 目标 Bot 是 Codex（P3）；委派进度（P4） |

引导经 dsh 会话控制器的 typert 方法进入：Go 宿主提供 `session/prompt`（`mode: 'steer'`）、`session/updateQueue`（`{kind:'steer'}`）与
`session/state`（读排队项），参数与 dsh 相同（`{request:{…}}`），P2.7 的输入框用同一组方法。

**缺口**：release 套件里没有任何用例引导一个**模型路由**的私聊回合（SEM-CANCEL-008 在 P0 记为缺口）。`TestG2Steer` 必须覆盖：
步内引导并入下一步、idle 时引导顺带认领排队消息、模型调用中的“立即切断”与 carry、工具阶段不切断、前台 shell 转后台。
为此新增冻结风格的 e2e 用例 **G2-STEER**（`test/e2e/cases/G2-STEER.mjs`，1.0 决定加入 release 套件）：模型调用中引导即切断，下一回合
带上首条消息与引导（SEM-CANCEL-008）；工具运行中两次引导不切断，按序并入同一回合的下一步、排在工具结果之后（SEM-CANCEL-009、SEM-TURN-003）；
引导后的回合 `stop-chat` 读回 stopped。golden 在已发布的 0.2.71 包（sha256 `5ed57079…`）上录制，进 `contracts/golden/release-v0.2.71`
（`index.json` 第 48 条），JS 对自己的 golden 回放全量一致，Go 整条通过且模型请求全量一致。

语义用例：SEM-TURN-003、004、014、017，SEM-CANCEL-008、009、010。

### 3.5 重启续跑 → `TestG2RestartResume`

| 冻结用例 | G2 范围 | 其余依赖 |
|---|---|---|
| BOT-RESTART-RESUME | 主 Bot（模型路由）：被停止的回合不续跑；被 `stop-chat` 丢弃的排队消息不出现；运行中回合在干净重启和 SIGKILL 后各续跑恰好一次；停放的排队输入在续跑之后运行一次；陈旧的 `inflight` 记录按日志对账 | 无（全部属于 G2） |
| E0 | 重启后会话与历史不变 | 见 3.1 |
| E5 | SIGKILL 后同一请求 ID 的任务只提交一次，模型收到续跑 | 自动化 CLI 与任务（P4） |

BOT-RESTART-RESUME 的驱动改造：

- 它用 `workspaceHome(join(host.home, 'godbot', 'web'))` 直接读写 `inflight.json`。Go 宿主把记录存在主库 `settings.inflight`
  （turns.md §13.4），Go 驱动要提供同样的读写（例如 `host.journal.read()` / `write()`），用例改为经驱动访问。
  `TestG2RestartResume` 的 `journal()`/`saveJournal()` 就是这样读写主库（`turns.SettingsJournal`）。
- 它用 dsh 的 typert 方法 `session/events` 读持久化的用户消息。Go 宿主提供同语义的 `POST /api/godbot/rpc/session/events`
  （P2.6，参数 `{request:{address:{kind:'session', sessionId}}}`，回答 `{records:[{event}]}`）；`TestG2RestartResume` 就用它读。
- `host.stop('SIGKILL')`、`host.restart()` 对应测试接缝“SIGKILL 后在同一目录能重新启动”。

TURN-OUTCOMES（Claude Code 的中断与停止）属于 P3/G3。

语义用例：SEM-TURN-016、018，SEM-RES-001 至 007、011、014、015，SEM-LOG-007。

### 3.6 真实供应商冒烟 → `internal/llm` 的 `TestRealProviderSmoke`

| 子测试 | 协议 | 现状 | 需要 |
|---|---|---|---|
| `deepseek` | DeepSeek | 客户端已可用（P2.4） | `GODBOT_SMOKE_DEEPSEEK_KEY`（可选 `_URL`、`_MODEL`） |
| `anthropic` | Anthropic Messages | 客户端已可用 | `GODBOT_SMOKE_ANTHROPIC_KEY` |
| `openai` | OpenAI Chat Completions | 客户端已可用（P2.4） | `GODBOT_SMOKE_OPENAI_KEY` |

没有密钥时跳过并提示变量名；密钥只从环境读，不落盘、不进日志。三把密钥要由用户提供（见 P2 计划的待决问题）。

## 4. Go 宿主 e2e（G2 收口）

`scripts/e2e.mjs --host go` 在本 checkout 构建 `godbot`（`-X …/internal/app.revision` 写入 build ID），每个用例一个一次性 Host：
`GODBOT_HOME` 放在 JS 宿主存团队的位置（`<home>/godbot/web/team-workspace`），所以 Bot 的工作目录、工具结果里的路径与 golden 一致；
官方 DeepSeek 路由经 `DEEPSEEK_BASE_URL`（与 dsh-llm-deepseek 相同的读法）指向冻结假模型；浏览器经一次性登录链接进入 Go Web 外壳。
驱动保持两处 JS 宿主语义：`snapshot().workspaceRuntime.mode` 把 standalone 映射为 embedded（与 Go Web 外壳的传输层相同，保留 `rawMode`）；
`<home>/godbot/web/team-workspace/inflight.json` 是主库 `settings.inflight` 的视图，用例在宿主停止时写入的文件在下次启动前写回主库。
用例安装的 dsh 审批策略插件（`installTicketPolicy`）翻译成审批策略文件。

G2 套件（`test/e2e/go-g2.mjs`）：BOT-RESTART-RESUME 与 G2-STEER 原样运行冻结文件；其余 10 个用例运行 `test/e2e/go/<ID>.mjs`，即冻结用例的
G2 部分——同样的团队通道动作与断言，冻结用例在 Web 输入框里打字的地方改发输入框发送的请求（`send`、`session/prompt`、`session/updateQueue`）。
每条的 `rest` 写明冻结文件超出 G2 的断言（文件:行）与所属步骤，第一条是冻结文件在 Go 上停下的位置（`--go-frozen` 原样跑冻结文件可复现）。

模型请求回放（`compareModelRequests`，相邻同角色消息合并后比较）：full 用例与 golden 全量比较；G2 部分按 `model` 字段用 prefix（驱动的每个会话等于
golden 某会话的开头）、blocks（会话在 golden 里先做了后续步骤的事时，比较每个请求的模型、工具名集合与每个内容块）或 none（golden 会话属于 P3/P4，
`modelReason` 写明）。

## 5. 跑法

```sh
go test -race -count=1 ./...                                # 待实现的入口跳过并写明原因
GODBOT_SEM_PENDING=1 go test ./internal/app ./internal/turns # 让待实现的入口和用例失败，列出缺口
go test -run TestProtocolConformanceWithFixtureModel -v ./internal/llm
GODBOT_SMOKE_ANTHROPIC_KEY=… go test -run TestRealProviderSmoke/anthropic -v ./internal/llm
```

冻结用例对 Go 宿主：

```sh
node scripts/e2e.mjs --host go --suite g2 --jobs 4 --replay-golden contracts/golden/release-v0.2.71
node scripts/e2e.mjs --host go --case BOT-RESTART-RESUME --replay-golden contracts/golden/release-v0.2.71
node scripts/e2e.mjs --host go --suite g2 --go-frozen     # 原样跑冻结文件，看每条在 Go 上停在哪里
# 单独 --case 时，G3 与 P4.5 登记的用例（E4、E5、WORKSPACE-CAPABILITIES 等）跑冻结文件，见 g3-e2e-map.md、commands.md
```
