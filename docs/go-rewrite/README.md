# Go 宿主开发

JS 对齐基线是 `v0.2.71`，提交 `29dc3ddbf1635870fd5a426392dc11914bc5f73d`。Go 工程的入口是 `cmd/godbot`，命令装配在 `internal/app`。P0 的可执行文件支持 `--version` 和 `--help`。

```sh
go test -race ./...
go build -trimpath -ldflags="-X main.version=dev-local" -o /tmp/godbot-dev ./cmd/godbot
/tmp/godbot-dev --version
```

## P2：Agent 运行时与模型网关

- [turns.md](turns.md)：回合与收件箱语义的 Go 实现指引——规格在 `contracts/semantics/`，用例由哪个包负责、怎么登记与跳过、现在做到哪里。
- [tools.md](tools.md)：工具与审批（P2.5）——工具名与参数 schema 从冻结的 dsh 与 JS 生成并与 golden 对照、调用管线、审批卡片与竞答、预设、执行策略、OS 沙箱、后台作业、密钥与 `GODBOT_TEST=1` 审批策略文件。
- [g2-e2e-map.md](g2-e2e-map.md)：门槛 G2 要求的冻结 e2e 用例到 Go 测试入口的映射，含假模型的会话请求头和模型请求的语义对照。
- [serve.md](serve.md#the-web-shell-on-a-writable-host)：独立 Web 外壳在可写宿主上的会话视图与输入框（P2.7）：流式回复、工具时间线、审批与提问卡片、附件、`@` 与 `/` 菜单、排队、引导和停止。

## P3：本机 CLI 驱动

- [cli.md](cli.md)：`internal/cli` 的 Claude Code、Codex、ACP 驱动与运行器——夹具覆盖、事件与回合结束的对应、审批、恢复与回放、空闲回收，以及接入回合引擎的执行者和还没做的部分。
- [g3-e2e-map.md](g3-e2e-map.md)：门槛 G3：CLI Bot 在可写 Go 宿主上的接线（回环团队 MCP、审批、恢复、模型目录与选项、登录终端、执行历史），以及冻结用例在 Go 上跑到哪里。

## P4：团队协作与业务功能

- [p4-2.md](p4-2.md)：目标、记忆与技能（P4.2）——记忆库与各范围记忆、分组上下文、Bot 目标与 `/goal`、Bot 技能与能力库、学习卡片的应答，以及冻结用例在 Go 上跑到哪里。
- [board.md](board.md)：工作看板与工作流（P4.3）——卡片索引与动作、派工与验收、工作项生命周期与 work 工具、讨论与运行、工作流图与运行、团队模板，以及冻结用例在 Go 上跑到哪里。
- [p4-4-schedule.md](p4-4-schedule.md)：调度与自动化（P4.4）——一个调度器驱动会话定时任务、例程和 GitHub 事件轮询，宕机后只补一次；
  Webhook、自动化 API 与令牌、Bot 的 automation 工具，以及冻结用例在 Go 上停在哪里。
- [commands.md](commands.md)：命令行与工作区备份（P4.5）——`run`、`wait`、`inspect`、`export`、`mcp` 对照 `bin/godbot.mjs` 的输出与退出码，ACP 的 stdio MCP 桥 `godbot mcp --bridge`，读写 `dsh-godbot-workspace/v2` 备份包
- Web 外壳与聊天面（`node scripts/e2e.mjs --host go --suite web`，用例表 `test/e2e/go-web.mjs`）：冻结用例原样运行，`rest` 写明停在哪里。
  CONVERSATION-TOOLS、E2（原生终端接管，[g3-e2e-map.md](g3-e2e-map.md) §1）和 E13-AGENTS（E13 不涉及沙箱账号的部分：自定义 Agent 增删改、
  `local-agent-usage`、提供商刷新）通过；NEW-SESSION 停在 `NEW-SESSION.mjs:64`（新会话分隔线，Go 外壳的会话视图还没有 PartStart），
  DRAFT-ATTACHMENTS 停在 `DRAFT-ATTACHMENTS.mjs:47`（回到聊天后回车没清空草稿里的图片），BACKGROUND-REPLY 停在 `BACKGROUND-REPLY.mjs:58`
  （宿主没有 `notices` 通知环），E13 与 SANDBOX-ACCOUNT-SWITCH 停在沙箱账号（P6）。E0 的冻结文件停在 `E0.mjs:16`（DSH 壳自己的侧栏），
  其 Web 部分仍由 G2 套件的 `go/E0.mjs` 覆盖；E1 停在 `E1.mjs:182`（Web 外壳在委派会话的聊天里不按 `onlyTools` 读工具回执）。
- [p4-6-usage.md](p4-6-usage.md)：用量与预算（P4.6，部分）——用量回执、`budget.view`/`budget.configure`、超限暂缓与释放、额度耗尽改走备用路线、`GODBOT_E2E_EPOCH` 测试时钟；本机 Agent 用量与额度探测、多人共享与 OIDC 未做

## P6：连接器

- [connectors.md](connectors.md)：MCP 连接器客户端（stdio、Streamable HTTP）、目录与凭据、OAuth 登录、每个 Bot 的开关与只读、
  模型 Bot 与本机 CLI 怎么拿到连接器工具、`connector.tools` 抽屉，以及测试和还没做的部分。

## 登记 JS 行为变化

`parity.json` 记录自基线以后合入的 JS 变更。每条记录填写契约、运行行为、数据格式的影响以及负责对齐的 Go 阶段和任务。对于无影响的字段填明原因。运行下面的命令列出提交、变更指纹和登记状态。

```sh
node scripts/go-rewrite/check-parity.mjs --list HEAD
node scripts/go-rewrite/check-parity.mjs
```

每一行的 `delta` 来自 JS 源码、客户端、打包配置、脚本、测试以及随包远程电脑的 Git 路径、模式和前后内容 ID。把它和 `contract`、`behavior`、`dataFormat`、`goTask` 放入 `changes`。同一提交补写台账时指纹保持稳定。工具也会检查合并冲突解决产生的新内容。压成一个提交的多项改动以压缩后提交的指纹登记。核验需完整 Git 历史和基线标签。

CI 在现有 JS 验证之外运行 Go 1.26 的 vet、staticcheck、race、govulncheck，并分别编译 macOS 和 Linux 的 amd64、arm64 目标。Go 工具链按 1.26 系列获取补丁更新。静态检查器和漏洞扫描器的版本固定在工作流中。

## 复测 JS 性能基线

在安装了冻结版本的 DSH、Chromium、`lsof` 和 `ps` 的测试机上运行以下命令。脚本为指定的正式包创建隔离 profile，使用本机假模型，报告中记录包摘要、构建身份、软硬件版本及原始样本。

```sh
node scripts/go-rewrite/benchmark-js-host.mjs --artifact "$CANDIDATE" --output "$REPORT"
```

安装完成后开始计时，直到浏览器确认加载了对应版本的宿主和客户端。三个 Bot 完成问候后，读取监听进程的 RSS。`state` 和 `turn-process` 各预热一次，再记录 30 次读取的耗时。另向三个 Bot 同时发送消息，假模型每次延迟 250 ms，直到三个回执都可从聊天历史读回。不同版本可在同机相同负载下复测。

冻结版在发版机上的一次实测保留了每次请求的读数。[0.2.71 性能基线](./js-performance-0.2.71.json)

## macOS 签名身份

独立宿主的程序标识是 `io.github.renjiegod.godbot`。发版机使用固定的自签名身份，可从加密的 PKCS#12 文件为本次构建准备临时钥匙串。配置见[安装与更新](./update.md#release-assets)。仓库的 `macos-signer.sha256` 固定签名证书 DER 的 SHA-256。用以下命令检验候选程序的代码签名、程序标识和证书指纹。

```sh
sh scripts/go-rewrite/verify-macos-signature.sh /path/to/godbot
```
