# Godbot 对外契约清单（P0.2）

基线：Godbot **0.2.71**（`29dc3dd`，tag `v0.2.71`）。Go 宿主必须对外提供与这里一致的接口；JS 宿主在基线之后的每次
改动，如果碰到这里的任何一项，`npm run contracts:check` 会失败，需要登记到对齐台账后再更新清单。

清单是从 JS 源码**静态抽取**的（TypeScript 编译器解析 AST，不加载、不运行 `src/` 下的任何模块），所以清单和代码不会
各说各话。请求和回复的字段形状不在这里，由 P0.3 录制的 golden 覆盖；这里管「有哪些接口、谁在调、走哪条通道」。

## 文件

独立 Go 宿主新增的 [ACP Agent 路由](agent-routing.md) 通过能力协商启用，以下 JSON 继续记录冻结的 DSH 基线。

| 文件 | 内容 | 来源 |
| --- | --- | --- |
| `team-channel.json` | 团队通道 `POST /api/godbot/team` 的 212 个端点：只读宿主是否放行、可走的通道、调用方；错误码；各通道拒绝的端点 | `channel.js#handle`、`computer/index.js#computerEndpoint`、`remote.js#TeamRemote.call`、`phone.js#callBot` |
| `feed-events.json` | 推送 `GET /api/godbot/team/feed`（SSE）的 10 种事件、`hello` 字段、保活和队列上限 | `feed.js`、各处 `publishFeed(…)` |
| `rpc.json` | typert：`godbot` 命名空间实际注册的 13 个方法、`godbotTeam/call` 与 `godbotTeam/feed`（只认 `Remote` 装饰器真正注册的方法，类里定义而未注册的单列为 `unregistered`）；`dispatch` 的 20 个精确路由、10 个前缀路由、99 个动作及只读放行表；`machine` 7 个、`machineHost` 6 个动作 | `dsh-remote.js`、`remote.js`、`plugin.js#dispatch`、`service.js#dispatch` 及其下游 |
| `mobile-api.json` | 移动 API：`api` 版本 1、41 项能力（另有按条件出现的 `rpc`）、通知类型、推送类型、`hello` 字段、手机专用端点、链路 RPC 方法的线名（`bot`、`push.key`，常量从 `src/link` 解析）、`plugin.name = dsh-godbot` | `mobile.js`、`phone.js`、`src/link/push.ts` |
| `link.json` | 手机链路：`src/link` 导出的全部线名与上限（协议版本、`/v1/link`、14 种控制帧、4 种消息、`push.fcm.v1`、`push.key`、Noise 协议名、配对 scheme、各帧和分片上限）、宿主发出的控制帧、RPC 错误码，以及每个模块去注释后的代码指纹 | `src/link/*.ts` |
| `cli-mcp.json` | `godbot` 命令行的命令、**实际运行得到的**退出码（`scripts/contracts/cli-probe.mjs` 起一个假自动化 API，逐个结果跑真 CLI）、源码里的状态映射和 `process.exitCode` 字面量、环境变量；`godbot mcp` 的协议版本、方法、JSON-RPC 错误码和 5 个工具的必填与可选参数 | `bin/godbot.mjs` |
| `automation-http.json` | 自动化监听端口：`/runs`、`/runs/<id>[/export]`、`/hooks/<id>`（Webhook 签名与请求头）、授权范围；成员共享 `/share/*` 路由与 OIDC 回调 | `automation-api.js`、`shared-workspace.js`、`shared-oidc.js` |
| `update-source.json` | 自动更新源：GitHub API 地址、`GODBOT_UPDATE_API` 等环境变量、发布列表请求、资产命名 | `update-release.js`、`update.js` |
| `callers.manual.json` | 扫描看不到的两处 App 调用（端点名放在常量或元组里），逐条人工核对 | — |
| `semantics/` | 回合、收件箱、子代理、审批、压缩的语义规格和用例清单（P0.5） | dsh 0.2.2-rc.5 与 Godbot 源码 |
| `dsh-license.md` | dsh 许可核实结论：能否移植内置工具描述和系统提示词 | — |

每个 JSON 文件开头的 `$meta` 写明基线和生成方式；检查时忽略 `$meta`。

## 怎么用

```sh
npm run contracts:check                                   # 对照源码；有漂移退出 1，源码读不出来或 --root 不是 Godbot 检出退出 2
node scripts/contracts/check.mjs --app ../godbot-app      # 同时核对 App 的调用方标记
npm run contracts:write -- --app <godbot-app> --app-ref <提交>   # 有意改动后重写清单
node --test test/contracts/contracts.test.js              # 正例 + 负例
```

脚本用 `fileURLToPath`/`pathToFileURL` 处理自身位置，检出目录带空格、非 ASCII 字符或经软链调用都能正常运行。

不带 `--app` 时，App 的调用方标记按清单里记录的值保留、不做核对（输出里会提示）。当前清单的 App 标记来自
`renjiegod/godbot-app@eb0204c`（Android 0.1.53 的发布提交）的 `src/`、`App.tsx` 和同步来的 `godbot/`。

CI 接线建议（交 godbot-Codex）：在 godbot 的验证工作流里加一步 `npm run contracts:check`（只依赖 `npm ci` 装好的
`typescript`）；如果 CI 能检出 godbot-app，再加 `--app <路径>`。负例用例已在 `npm test` 的 glob 里，会随单测一起跑。

漂移输出示例（在 `channel.js` 加一个 `case 'brand-new':` 之后）：

```text
team-channel: 1 difference(s)
  + endpoints[brand-new] added: {"name":"brand-new","source":"src/host/team-runtime/core/channel.js#handle","readOnly":false,"transports":["web","phone-link","typert-remote"],"callers":[]}

The public contract drifted. If the change is intended, record it in the parity ledger and run:
  node scripts/contracts/check.mjs --write --app <godbot-app checkout>
```

## 检查什么、不检查什么

会被判为漂移：

- 新增、删除、改名团队通道端点；端点进出只读放行表；通道（Web、手机链路、typert 远程）放行范围变化；新出现的
  `bot/*` 错误码。
- 新增或去掉推送事件、`hello` 字段、保活间隔、队列上限。
- typert 实际注册的方法增减；`dispatch` 路由和动作增减（包括 `workflow.*`、`task.*` 等新动作）、只读放行表变化；`machine`、`machineHost` 动作增减。没被分支比较、或没有路由能到达的字符串（标签、发给别的分发器的负载）不算动作。
- 移动 API 版本、能力、通知类型、推送类型、`hello` 字段、手机专用端点、链路 RPC 方法线名、包名变化。
- 链路线名、帧类型、上限、错误码变化，以及 `src/link` 任一模块的代码变化（代码指纹；改注释和排版不算）。
- 命令行用法、实际退出码、环境变量、MCP 协议版本、方法、错误码、工具和参数变化。
- 自动化 HTTP 路径、请求方法、授权范围、请求头变化；`AutomationApi.handle`、`SharedWorkspace.handle`、发布列表读取
  函数和资产命名函数的代码指纹变化（去掉注释后打印再取 SHA-256，改注释和排版不算）。
- 调用方变化：Web 或 App 开始或停止调用某个端点。

不检查：请求与回复的字段形状、错误文案、推送事件的负载（这些由 golden 覆盖）；Go 宿主自己的实现（等 Go 宿主能起
之后，用同一份清单对它做黑盒契约测试）。

### 调用方是怎么判定的

- `web`：`src/client`、`src/team` 和前端打包进去的 `src/shared` 里，把端点名作为调用参数传出去
  的地方——函数的第一或第二个参数（排除 `h`、`t`、`openSettings`、`includes` 等已知不是端点的辅助函数）、
  `endpoint:` 属性、`const endpoint = … ? 'a' : 'b'`，或作为参数的三元表达式的分支。只出现在翻译表、样式类名、
  菜单 ID 里的不算。
- `app`：同样的规则扫 godbot-app 的 `src/` 和 `App.tsx`，跳过 `*.test.*` 和演示宿主 `demo.ts`。
  `app-shared`：只在 App 同步来的 `godbot/` 共享模块里调用（看板的 `board-view`、`board-item`、`board-discussion`、
  `board-comment` 和 `file-download`）。
- `e2e`：从 `test/e2e` 场景和驱动中出现的端点名标注潜在覆盖。扫描时跳过录制器和比较器。实际调用记录可在对应场景的 golden 中核对。
- 扫描是启发式的。漏掉的两处已写进 `callers.manual.json`，检查时仍要求这个名字还在对应客户端的代码里。

## 数量与计划的对照

| 项 | 计划 | 实测 | 说明 |
| --- | --- | --- | --- |
| 团队通道端点 | 212 | **212** | `handle` 里 194 个 `case`，加 `computer-` 前缀转给 `computerEndpoint` 的 16 个，加只在浏览器路由生效的 `update-restart`、`update-restart-cancel` |
| 只读宿主放行 | 61 | **61** | `READS` 集合 55 个加 6 个 `READS.add('board-*')` |
| App 用到的端点 | 约 119 | **117** | App 自己的代码直接调用 112 个，经同步来的共享模块调用 5 个。计划的数字可能把 App 测试桩或演示宿主里出现的名字也算进去了；只按字面量出现计会得到 123 个，其中有误报 |
| Web 用到的端点 | — | 186 | 其中 89 个只有 Web 调，20 个只有 App 调 |
| 没有调用方的端点 | — | 6 | `bot-goal-get`（只有 e2e 用）、`changes-summary`、`changes-diff`、`computer-open-settings`、`repo-stars`、`secret-store`。基线里没有 Web、App 或测试调用；Go 版仍按契约提供，是否下线另议 |
| typert 方法 | 13 | **13**（+2） | `godbot` 命名空间 13 个；另有 `godbotTeam/call`、`godbotTeam/feed` 两个，是团队通道和推送在 typert 上的映射，计划没有单列 |
| `dispatch` 动作 | 约 97 | **99** | 先从 `plugin.js#dispatch`、`service.js#dispatch` 读出 20 个精确路由和 10 个前缀路由，再在整个 `src/host` 里找对 `action` 做分支的字面量（`===`/`!==`、`switch` 的 `case`、`[…].includes(action)`，以及 `action.slice('<前缀>'.length)` 之后的比较），只收路由能到达的名字。比计划多出的是 `automation.routine.{update,delete,pause,resume,run}`：`native-routines.js` 截掉前缀再比较，旧的字面量扫描看不到 |
| 移动 API 能力 | 41 | **41**（+1） | `CAPABILITIES` 静态 41 项；宿主挂着 typert 网关时 `hello` 再加 `rpc` |
| 推送事件 | 未给数 | 10 | `hello`、`revision`、`live`、`message`、`stream`、`chat-timeline`、`notice`、`room`、`work-board`、`work-board-discussion`。计划「25 种事件」指的是 Godbot 监听的 dsh 会话事件，不是对外推送，见 `semantics/README.md` |
| CLI 退出码 | 0–5 | 0–5 | 实跑：`--help` 0；结果 done 0、failed 1、stopped 1、needs_input 3、超时 4、unknown 5；请求被拒、未知命令、缺令牌都是 2 |
| MCP 工具 | 5 | **5** | `run`、`run_workflow`、`wait`、`inspect`、`export` |

另外两点和计划的写法有出入，Go 版按实测：

- 手机链路能调用除 `phone-*` 以外的所有端点（不只是移动 API 那 10 个），而且调用带 `state` 时回复里会附上新状态。
  typert 远程另外拒绝 `folder-pick`。
- `hello` 的 `feed` 字段是相对路径 `api/godbot/team/feed`，客户端按这个拼地址。
