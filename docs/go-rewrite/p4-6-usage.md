# P4.6：用量与预算（部分）

实施方案 P4 第 6 项：用量与预算；额度探测（三个 Python 探针改成 Go）；多人共享与 OIDC；诊断。本步只完成了用量策略与预算，
其余三块未做，见第 3 节。JS 参照是 0.2.71 的 `src/host/usage-policy.js`、`bot-budget.js` 和 `core/usage.js` 的 `foldCalls`，
记录集合、`godbot/dispatch` 的请求与回答保持不变。

## 1. 代码位置

| 部分 | 位置 | 说明 |
|---|---|---|
| 用量回执 | `internal/host/budget.go` `observe`、`writeReceipt` | 每个 Bot 会话的 `request/header`、`llm/retry-started`、`assistant/message`、`assistant/attempt`、`session/end-seed` 按 `foldCalls` 折叠，有用量的写 `usageReceipts`（`会话#回合:步:尝试`），本机 Agent 没报用量的写 `localUsageGaps`。引擎在持锁时调用观察者，写入交给预算自己的顺序工作协程 |
| 用量策略 | `internal/host/budget.go` | `budget.view`、`budget.configure`（`godbot/dispatch`）；`usagePolicy` 的每日/每月 token 与估算美元上限、`stops`、备用 API 路线、按模型估价；快照合并导入的 `calls` 账本与本宿主的回执，UTC 日、月重置 |
| 暂缓的工作 | `internal/host/budget_hold.go` | 回合第一步前（排在其他 pre-step 之前）检查上限：超限的输入存入 `usageDeferred`（`held`），群轮次里的成员以 working 让出（`Rounds.WorkingRoomWaiter`），到重置时间或改设置后释放为 `godbot-budget-<id>` 的 followup（定时变更通知用 inject），重启后续查；`releasing` 中断后按会话日志核对 |
| 群自动路由 | `internal/host/workspace.go` | profile 或全部成员超限时不调用路由分类（`allowGodbotRouting`） |
| 额度耗尽切换 | `internal/host/budget_models.go` | 模型链最外层：Bot 的路线在输出前报 `QUOTA`/`ACCOUNT_QUOTA` 时写 `usageQuotaHolds` 并改走策略的备用路线，直到 `until`；正常结束时记 `recoveredAt`。轮次已有故障转移策略时不介入（`Engine.TurnFailover`） |
| 测试时钟 | `internal/app/workspace.go` `testEpochClock` | 仅 `GODBOT_TEST=1`：`GODBOT_E2E_EPOCH`（毫秒）让宿主的时钟从该时刻起走，等同 JS 的 `fixture-clock.mjs`，用于跨 UTC 账期 |

Go 入口：`go test -race -run TestP46 ./internal/app`（回执、按 Bot 的无人值守上限、暂缓跨重启保留、解除后只运行一次）。

## 2. 冻结用例（`node scripts/e2e.mjs --host go --suite p4-6`，登记在 `test/e2e/go-p46.mjs`）

| 用例 | 结果 | 停在哪里 |
|---|---|---|
| E7 | 通过（成员上限、手动消息照常、定时提醒暂缓、群路由不分类、profile 上限下群成员暂缓、两次重启、跨月后释放并投回原群、只运行一次） | — |
| BOT-MANAGEMENT | 未通过（用量页“保存用量策略”、任务看板、派工与工作流已通过） | `:73` `checkBotCapabilities`：第二个 Bot 的 MCP 能力不到 ready（P4.2 能力与 P6 连接器） |
| E15 | 未通过 | `:69` `local-provider-usage`（本机 Agent 用量与额度，本步未做）；`:74-75` 沙箱账号（P6） |
| E11 | 未通过 | `:34` 创建个人邀请：多人共享未做；`:79` 之后还要 `task.create` |
| NEW-SESSION-HANDOFF | 未通过 | `:44` 本机 CLI 的对话越过硬线不换段（`custodian.go` `checkLocal` 未移植 steward、交接笔记） |
| TURN-OUTCOMES | 未通过 | `:82` Claude Code 回合带未完成工具结束时没有 interrupted 结果（`claude-bot-timeline.js`） |

## 3. 还没做

- 本机 Agent 用量与额度：`local-provider-usage`、`local-agent-usage`、`local-agent-quota`、`provider-usage(-refresh)`、
  `local-agent-add/update/remove`，以及把 `provider-usage-probe.py`、`provider-usage-claude.py`、`provider-accounts-probe.py`
  改写为 Go。`provider-usage` 仍是 `unchecked` 占位（`internal/host/accounts.go`）。
- 多人共享与 OIDC：`automation.people.*`、`/share/` 站点、导出、事件流、组织账号登录。半成品（未编译、未测试）存在
  `~/.local/state/dsh-godbot/GB-181/p4-6/wip/`，不在仓库里。
- 诊断：NEW-SESSION-HANDOFF 与 TURN-OUTCOMES 缺的是本机 CLI 的换段与回合结果（P3/G3），不是日志本身。
