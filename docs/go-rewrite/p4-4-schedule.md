# P4.4：调度与自动化

实施方案 P4 第 4 项：把 JS 版的两套调度（dsh 定时服务投递的会话定时任务、Godbot 自己的例程）合成一个调度器，保留「宕机后只补一次」；
Webhook（HMAC 签名）、GitHub 事件轮询、自动化 API 与令牌、会话定时任务的界面和接口。代码在 `internal/schedule`，宿主接线在
`internal/host/automation.go`。

## 1. 一个调度器

`schedule.Scheduler` 只有一个定时器和一个先进先出队列（管理写入与投递共用）。每次驱动依次处理三类到期工作，再按最早的下一次时间
重设定时器（最长一分钟，主机睡眠或改时钟后一分钟内能发现）：

| 工作 | 数据位置（与 JS 相同） | 行为来源 |
|---|---|---|
| 会话定时任务 | `dsh_storages` 的 `schedule` 单元（导入时 schedule.json 原样复制到这里），按 dsh v2 格式整单元写回；v1 行（顶层 `sessionId`、`inactive`、无历史）照旧读 | dsh-schedule 0.2.2-rc.5 |
| 例程（派工或运行固定版本的工作流） | `records` 的 `nativeRoutines` | native-routines.js、routine-timing.js |
| GitHub 事件源 | `records` 的 `githubSources`、`githubRateLimits` | github-events.js |

**宕机后只补一次**：会话任务到期时只投递最近一次错过的时刻，然后提交第一个未来时刻（every 按原锚点对齐，daily/weekly 按时区墙钟，
cron 用 Vixie 规则，rrule 用 rrule-go）；例程到期只派一次，`dueAt` 记第一次错过的时刻，`nextAt` 跳到下一个原定时刻。
同一会话里同时到期的循环任务合成一条 `[SCHEDULE REMINDER BATCH]`，一次性任务和立即运行用 `[SCHEDULE REMINDER]`，文案与 dsh 逐字相同。

其余语义照搬 dsh：每个任务 60 秒的投递下限（`deliveryFloorEndsAt`）；投递后占住执行槽（`executionActive`），直到目标会话空闲；
重启时若上次投递的消息仍在收件箱里，空闲会话会把它重新排到队尾运行一次，不重复投递；投递失败不自动重试，下一次管理变更或重启再试；
编辑带 `expectedUpdatedAt` 时版本不符返回冲突；等价的时间设置不移动已提交的时刻；变更后给已加载的相关会话注入
`[SCHEDULE CHANGE]` 提示（不开回合）。会话换段（`parts.Archive`）前先把任务移到接续的部分，再删掉仍指向旧部分的任务。

## 2. 宿主接线

- **投递**：到期提醒以 `source.kind = "schedule"` 的用户消息进入 Bot 会话的下一回合（`engine.Followup`），回合引擎据提醒正文
  得出来源 `{kind: schedule, triggerId, readOnly}`（governance.js scheduleOrigin）；只检查的任务（`[GODBOT CHECK-ONLY]` 前缀或
  `state.scheduleCheckIns`）在这些回合里的写工具被拒绝。群的自己的会话由 P4.1 的群轮次接收，在合入前 `groupRoundsRun()` 为假，投递到群
  会话会失败并记日志。
- **团队通道**：`schedules`、`schedule-create`、`schedule-delete`。
- **godbot/dispatch**：`automation.setup.view|create|change|history`、`team-workspace.schedule*`、`automation.routine.*`、
  `automation.list|grant|revoke|hook|pauseHook|githubCreate|githubPoll|githubPause`，以及任务板的只读视图 `team-workspace.management`
  （CI 凭据在这一页）。`automation.people.*` 与 `automation.fullReview`（共享与整队 CI）属其他步骤，答复不可用。
- **Bot 工具** `automation`：create、list、update、pause、resume、run、delete，只看自己私聊的任务，经与自动化页面相同的路径。
- **Web 外壳**：输入框左侧加上团队的「+」菜单（含「定时任务」）和本会话定时任务的标签，面板复用 `src/client/automation-setup.js`。
- **快照**：可写宿主的 `snapshot.workspace` 是唯一的 Bot 团队 `godbot-workspace`（bot-task-workspace.js team）。
- **会话列表**：保存团队或提交用户消息后，`newSessions`、`emptyParts` 等会话列表字段重新读取（`team.ConversationClock`）。

## 3. 自动化 API

监听 `127.0.0.1`：`--automation-listen` 给定时启动即监听；否则在第一次签发凭据或建 Webhook 时启动，端口记在
`automationSettings/listener`，以后启动沿用。线协议见 `contracts/automation-http.json`：

- `POST /runs`、`GET /runs/<id>`、`GET /runs/<id>/export`，凭据 `Authorization: Bearer <uuid>.<64 hex>`，库里只存 SHA-256；
  范围 run、inspect、export；带 `Origin` 的浏览器请求一律 403；请求体上限 256 KiB。
- `POST /hooks/<id>`：`x-godbot-signature = hex(HMAC-SHA256(key, deliveryId + "\n" + rawBody))`，常数时间比较。
- 同一（发起者，请求 ID）只建一个运行：重复请求答第一次的结果，内容不同答 409；并发的同一请求串行处理。回执
  （`automationRequests`）与运行在同一事务里提交。

**运行本身**（给 Bot 派工、运行工作流、查看运行状态）通过 `schedule.Runs` 接口交给工作看板：可写宿主的实现在
`internal/host/board_automation.go`（automation-runs.js `assignRun`、`inspectRun`，workflows.js `startWorkflowSnapshot`）。派工、运行
（`automationRuns`，`initiator` 为触发来源）与触发者的回执在同一个看板事务里提交；派工投递时用运行记下的来源（例程的 `schedule`、
CI 的 `ci`、Webhook 的 `webhook`，只检查的例程带 `readOnly`）。没有看板的宿主（测试里不给 `Runs`）仍用 `noRuns`：`/runs` 与
Webhook 答 503。

测试接缝（仅 `GODBOT_TEST=1`）：`GODBOT_TEST_GITHUB_API` 把 GitHub 指向本机假服务；`GODBOT_E2E_COMMIT_GATE` 是 e2e 崩溃探针的闸门文件，
命中时在回执提交前或提交后、答复前自杀（与 receipt-crash.mjs 对 Node 宿主的做法相同）。Go 宿主 e2e 驱动把本仓的 `bin/godbot.mjs`
放到 JS 包的安装位置，自动化用例就用它调用 Go 宿主的 API，直到 `godbot run`（P4.5）取代它。

## 4. 冻结用例（`node scripts/e2e.mjs --host go --suite p4-4`）

登记在 `test/e2e/go-p4-4.mjs`，全部原样运行冻结文件。

| 用例 | 本分支结果 | 停在哪里 |
|---|---|---|
| CONVERSATION-SCHEDULES | 未通过（P4.1） | `CONVERSATION-SCHEDULES.mjs:25` create-room。在本分支临时合入 `go-p4-1-groups`（未提交）后整个文件通过 |
| E14 | 未通过（P4.1、P4.3） | `full-team-routines.mjs` 全部通过（建 cron 任务、暂停、编辑、重启、立即运行、打开会话、恢复、删除）；`E14.mjs:16` create-room。合入 P4.1 后到 `E14.mjs:64`「立即运行」：例程派工需要 P4.3 |
| E6 | 未通过（P4.3） | CI 凭据界面、建 Webhook、错误签名 401 通过；`E6.mjs:32` 正确签名的投递答 503（需要派工运行） |
| E5 | 未通过（P4.3） | `E5.mjs:13` → `receipt-probe.mjs:20`：`godbot run` 在提交前答 503，闸门不触发 |
| E4 | 未通过（P4） | `E4.mjs:11` → `tickets.mjs:84` connector-add（MCP 连接器），其后要派工运行（P4.3） |

E17（定时运行工作流）、WORKSPACE-CAPABILITIES 的自动化部分、PHONE-AUTOMATION 依次需要工作流（P4.3）、执行策略审计与真实中继，未在本步跑。
L-TEAM-ROUTINES、L-BOT-WORKFLOW 是真实环境用例，未跑。

## 5. Go 入口

```sh
go test -race ./internal/schedule                                  # 时间规则、补一次、批量、下限、执行槽、冲突、重启恢复、例程、API、Webhook、GitHub
go test -race -run TestP44 -v ./internal/app                       # 可写宿主上的会话定时任务与 automation 工具
node scripts/e2e.mjs --host go --suite p4-4
```

## 6. 还没做

- 派工运行（`schedule.Runs` 的实现）、工作流运行与整队 CI 运行属 P4.3；合入后 E5、E6、E14 的派工部分才能跑通。
- 群的定时任务投递要等 P4.1：合入时把 `groupRoundsRun()` 改为真，并在 P4.1 的 `dispatch` 里调用 `automationDispatch`。
- dsh 的 `new_once`、`new` 目标（为新会话投递）只保留不投递；Godbot 只建 `session` 目标。
- 时区名不做 Intl 的规范化（`Asia/Calcutta` 不会改成 `Asia/Kolkata`）；rrule 在夏令时缺口处沿用 rrule-go 的处理，与 dsh 跳过缺口略有不同。
