# Godbot 使用指南

[项目首页](../README.md) · [English overview](../README.en.md)

## 安装

在 DSH Web 的 `web` profile 安装正式包，请按[快速开始](../README.md#快速开始)操作。要运行开发副本，请按[从源码安装](../README.md#从源码安装)执行安装脚本。

安装脚本会：

1. 构建浏览器插件，校验随包附带的主机组件，把带内容摘要的 `.tgz` 写到 `~/.local/share/dsh-godbot/packages/`；
2. 安装到指定 profile（上例为 `web`）；
3. 把插件的 DSH 依赖链接到当前运行的 dsh 安装。工具权限依赖同一份作用域注册表，升级或移动 dsh 后重新运行脚本即可重建链接。

运行 `dsh web` 后，使用 DSH 提供的登录入口打开网页，在侧栏选择 **Godbot**，或直接打开 `/#/godbot`。

新建 profile 的团队数据保存在 Godbot 数据目录的 `team-workspace/` 下。已有 profile 继续使用原团队目录，保留会话和工作文件的绝对路径。

## 更新

开启自动安装或下载后询问时，宿主启动后约每 5 分钟检查新版本。多个已打开的 Godbot 页面共用宿主的检查结果，发现新版本后侧栏会自动显示通知。宿主将安装包下载到 `~/.local/share/dsh-godbot/packages/`，并按发布记录校验 SHA-256。 [GitHub Releases](https://github.com/renjiegod/godbot/releases)

当前运行的 DSH 版本须符合安装包内 `engines.dsh` 声明的范围。插件复用宿主已有的 DSH 模块。安装包声明的必需 peer 依赖须已链接到当前 profile。

不满足时，**设置 → 关于 Godbot** 只显示原因（例如需要的 DSH 版本），不会安装。在同一页面的 **自动更新** 中选择行为：

| 模式 | 行为 |
| --- | --- |
| **自动安装**（默认） | 下载并校验后，等 Godbot 连续空闲 2 分钟（没有 Bot 正在运行回合，也没有被接管的原生终端），安装到 profile，下次启动 DSH 时生效。 |
| **下载后询问** | 下载并校验后，侧栏顶部的云朵按钮和关于页提供 **更新**，由你决定何时安装。 |
| **手动检查** | 只在点击 **检查更新** 时查询；点 **更新** 时再下载并安装。 |

页面根据宿主实际运行的版本显示更新结果。新版本已生效时显示完成。宿主仍运行旧版本时，可以等会话空闲后重启 DSH。

支持就地重载的 DSH Web 优先通过独立的 `dsh plugin --profile <名称> add` 安装，以便当前宿主在 pnpm 调整依赖时继续工作。自动安装由持有团队写锁的宿主负责。

- 自动更新适用于通过发布包或源码安装脚本安装的 `.tgz` 版本。以 `link:` 或文件夹方式安装的开发副本，请在源码目录中更新。
- 预发布版（版本号带 `-`）跟随更新的预发布版，正式版只跟随正式版。
- 管理员可以在该 profile 的 `cordis.patch.yml` 中调整（`updateMode` 只决定尚未选择过模式的 profile）：

```yaml
- id: godbot
  config:
    teamWorkspace:
      updateCheck: false        # 关闭全部检查；也可设置环境变量 GODBOT_UPDATE_CHECK=0
      updateMode: notify        # auto | notify | off
      updateChannel: stable     # stable | prerelease
```

**手动更新。** 让活跃任务收尾，重新运行 `node scripts/install-local.mjs web`，然后重启 dsh 并刷新浏览器。在 **插件管理** 中停用再启用 `dsh-godbot` 也能加载新版本，但那是就地重载，遇到上面说的依赖挪动会加载失败，所以优先重启。

## 使用指南

### 团队工作台

从 dsh 侧栏选择 **Godbot**，或打开 `/#/godbot`。团队工作台在当前 dsh 窗口打开，每个 profile 保存自己的成员、群聊和工作目录。在 **设置 → 任务板** 查看任务和工作流，在 Godbot 左侧栏或 **设置 → 自动化** 管理自动化。Godbot 侧栏的 ← 按钮返回进入 Godbot 前的 dsh 页面。

- **搭建团队。** 首次进入时选择 GodBot 使用的模型。可以让 GodBot 创建其他 Bot、组建群聊、指派管理员，也可以在侧栏手动创建。每个 Bot 的详情中可设置身份、职责、工作文件夹、权限、模型与推理档位。
- **协作与追踪。** 成员可直接聊天、在群聊中使用 `@成员` 或由管理员调度。群组有独立历史、任务板、待办和阶段目标。运行中可补充消息、处理审批或提问，`/side` 可就当前上下文开旁聊。工作台还提供聊天检索、分段历史、文件与图片、交互卡片和用量统计。
- **记忆与隐私。** 在 Bot 或群聊详情中管理记忆条目、主题、固定、变更历史与撤销，也可以在对话中让 Bot 记住或回忆。私密 Bot 需要独立目录，并受群成员身份和对外分享审批约束；删除后私密目录保护仍有效。CLI 的 shell 和网络访问服从各自运行环境的权限。
- **从工作中学习。** 团队空闲时（最多每 12 小时一次），Godbot 回顾 Bot 最近较长的工作，觉得值得时在它的私聊里以卡片提议一个技能，或修改项目文件夹的 AGENTS.md，由你批准或拒绝。批准的技能存进 设置 → 能力 的共享能力并挂到该 Bot 上，不会写成文件；Bot 自己也知道卡片的内容和结果。用本地或远程 Agent 的 Bot 读不到团队技能，不会收到技能提议。两类提议都可以在 设置 → 通用 → 记忆 里关掉；管理员也可以在 `cordis.patch.yml` 的 `teamWorkspace` 里设 `learning: false`（全部关闭）或 `agentsMd: false`（只关 AGENTS.md 提议）。
- **定时任务与集成。** 设置中可管理计划、共享 MCP、技能、连接器和通讯渠道。计划使用当前 dsh 的调度服务，真实账号连接沿用各服务的授权流程。设备能力以宿主为准：浏览器接管依赖桌面桥，电脑操控需要可用的执行器和系统授权。
- **手机配对。** 在团队设置的「手机」页面填入 WebSocket 中继地址（godbot-server，例如 `wss://relay.example.org/v1/link`），开启访问后，用 Godbot Android App 扫描一次性配对码。管理员也可以通过 `teamWorkspace.phoneRelay` 为新 profile 指定中继，已有配对继续使用之前的中继。中继支持推送时，「推送通知」开着的情况下，手机没连接时也会收到需要你处理的审批、提问和 Bot 回复；通知内容在电脑上加密，中继和 FCM 看不到。同一页面有从中继下载 App 的二维码。

每个 DSH profile 使用自己的 Bot 名单和任务板。首次运行这个版本会清理该 profile 原独立团队的成员、任务、工作流和关联历史；已有的 Bot、群聊、私聊历史和账号配置继续由 Bot 工作区保存。

### 为单个 Bot 维护技能

在 Bot 的对话里可以说「把这套步骤保存为你自己的 release-check 技能」。Godbot 按 Bot ID 把技能存到宿主数据目录的 `skills/bots/<Bot ID>/<技能名>/SKILL.md`。可以让 Bot 列出自己的技能和目录路径，也可以在宿主上直接添加或编辑文件。技能名使用小写字母、数字和单连字符。

在 Web 或 Android 的 **Bot 详情 → 专属技能** 为该 Bot 逐项开启或停用技能。文件加入后默认开启。停用会从 Bot 的技能清单中移除该技能并阻止按需读取。手动添加文件后，可以点 **刷新技能** 更新列表。

- 在 `SKILL.md` 开头写 YAML frontmatter。填写与目录同名的 `name`，以及说明何时使用的 `description`。后面写操作步骤，参考资料可以放在同一技能目录的 `references/`。
- Godbot 模型和本地 CLI Bot 会在下一轮收到自己的技能清单，遇到匹配任务时按需读取。新会话沿用同一目录。沙箱 CLI 也通过 Godbot 工具读取宿主上的文件。
- 团队公用的技能在 **设置 → 能力** 里管理。远程 AG-UI Agent 的技能在远端维护。

### 接手 Bot 的原生 Agent

打开 Claude Code、Codex 或 Antigravity 的 Bot 私聊，先在聊天中完成一个回合，然后点击右上角的终端图标（**原生 Agent**）：

| 模式 | 适用场景 |
| --- | --- |
| **原生对话** | 消息输入框，可发送文本或 `/` 命令、查看 CLI 实时输出，也可以展开当前 Bot 已绑定的会话记录。 |
| **原生终端** | 完整的 CLI 界面，可直接使用原生菜单、快捷键和交互工具。 |

两种模式共用这个 Bot 的原生会话 ID、工作目录、运行账号和同一个终端进程，可在面板内随时切换。

- **收起原生 Agent** 保留进程，再次打开时可接回。
- **输出高亮**（终端头部的星形按钮）为 CLI 未着色的输出补充颜色：路径、链接、数字、行内代码、错误与警告、diff 和代码片段。CLI 自己设置的颜色保持不变；开关状态保存在当前浏览器。
- 终端中的网址悬停时显示下划线，按住 ⌘（macOS）或 Ctrl 点击在新标签页打开。
- **交还聊天** 结束该进程，让 Bot 在原会话中继续。若在 CLI 内用 `/new`、`/clear` 或 `/resume` 切换了会话，交还后 Bot 会接回最初绑定的会话。

> [!NOTE]
> 选择任一模式前，请先处理正在运行的回合和待审批项。受宿主强制只读保护的工作区继续在 Bot 聊天中操作。选择 Claude Code 的原生模式时，Godbot 会核对并确认 CLI 提示中的 Bot 工作目录，后续工具调用沿用 Claude Code 的权限设置。

### 输入原生命令

在 Claude Code、Codex 或 Antigravity 的 Bot 私聊中，在输入框开头键入 `/`。继续输入可按命令名筛选，方向键选择，选中后可补参数并发送。命令目录随成员及工作目录切换：

- Claude Code 的项目命令来自本机 CLI；
- Antigravity 使用 ACP 公布的命令；
- Codex 技能按原生 `$技能名` 传入当前线程。

模型选择等交互会打开对应的 Godbot 控件，需要完整终端界面的项目会标注「原生终端」。群聊使用群自身的命令和 `@成员`。

在 Claude Code 私聊中：

- `/usage` 直接显示会话与周额度、重置时间、过去 24 小时和 7 天的使用构成，也可以展开 CLI 原文。**Session** 显示执行该命令时的耗时、代码改动、模型 token 和 API 等价费用。旧消息优先使用保存的命令回执，缺少明细时仅在原生会话中匹配同一条记录。
- `/cost` 查看同一用量报告。
- `/stats` 默认打开 **Stats**，按页面标出的截止日展示本机 Claude Code 缓存的活动统计。

### 给 Bot 分配任务

打开 **设置 → 任务板 → 分配任务**，选择当前 Bot 团队中的负责人，填写任务和验收条件。派工会送入该 Bot 的实际私聊。点击任务上的 Bot 名称可打开对应会话；Bot 回复后，在任务板查看证据、验收或退回。点击聊天顶部的 Bot 名称，打开详情并编辑名称、模型、账号或工作目录。

### 在工作看板跟进任务

从 Web 侧栏或已配对的 Android 团队菜单打开 **工作看板**。新建时可以先记标题，也可以填写任务描述、负责人、标签、开始和截止日期、验收条件。人工任务可标记完成或重开。在**管理看板**里定义自定义状态与属性。正式派工的完成以验收结果为准。派工后可编辑要求，变更保留在卡片的编辑历史里。按旧要求提交的证据需要退回，让 Bot 按当前要求重新交付。

- **任务关系**。从卡片或评论新建子任务。来自评论的子任务保留当时的讨论和附件快照。在编辑表单设置前置任务和子任务阶段，前置结束后宿主才放行等待中的派工。详情显示父任务、完成进度、依赖和重复项。
- **运行**。按次查看消息、工具调用、失败原因和状态。可停止当前这次或重试失败的执行。评论命中正在处理该卡的 Bot 时，可选等本轮结束、插话、停止后另起一轮或仅留言。插话选项取决于执行引擎，带附件的评论可以等本轮结束。
- **查找与整理**。搜索覆盖卡号、标题、描述和评论。使用筛选、分组、排序和多选批量修改。常用配置可保存为视图，共享链接可以在同一授权宿主上打开。Web 提供看板、列表、表格、泳道、甘特图，Android 提供适合触屏的分组与日期展示。
- **讨论和交付文件**。引用描述或评论中的具体文字并添加批注。可以把一条回复标记为讨论结论。从**交付文件**查看同名同格式附件的不同版本，下载或定位到对应评论。

### 可重复运行的多 Bot 工作流

1. 打开 **设置 → 任务板 → 新建工作流**，为每个节点选择负责人，填写任务名称和验收标准。
2. 点选起点后选 **从此节点连线**，再点终点、选择连线条件并添加；也可以用起点和终点下拉框。
3. 保存后点 **运行工作流**。每次运行都有独立的任务、证据和运行 ID，运行记录可以打开原始任务验收。

**示例：** 让调研和分析分别提交证据，将两条线连到审核节点，汇合条件选「全部条件满足」。审核 Bot 的报告经人工验收后，证据包含 `SHIP-OK` 时走发布分支，不包含时走修改分支。把两条分支连到交付节点并选「任一条件满足」，即可收集本次实际执行分支的证据。

- 文本匹配区分大小写。
- 汇合会等所有直接前置节点通过验收或被跳过；前置任务失败时会阻塞下游，可以在任务板重试。
- **导出工作流模板** 保存节点、连线、条件和负责人引用。单独导入工作流时，将引用指向当前 Bot。导出 Bot 团队模板也会包含负责人都在导出范围内的工作流，导入时一起建立对应关系。
- **设置 → 自动化 → 新建自动化** 可以选择已保存的工作流，按固定版本定时执行。编辑工作流后，已有计划继续执行所绑定的版本，可在计划设置中选择新版本。

从外部脚本运行时，展开任务板的 **从 CI 运行** 取得当前工作流的 ID 和版本，使用工作区 CI 凭据执行（凭据签发见 [CI、Webhook 与用量控制](#ciwebhook-与用量控制)）。多次提交同一请求时，沿用同一个请求 ID：

```sh
godbot run --workflow "$WORKFLOW_ID" --revision "$REVISION" --request-id "$CI_JOB_ID" --wait
godbot export "$RUN_ID" --output workflow-evidence.json
```

stdio MCP 的 `run_workflow` 接收 `workflowId`、`revision` 和 `requestId`，沿用 `wait`、`inspect` 和 `export` 查询同一次运行。导出的记录包含当时的流程图、报告和验收回执。

### 自动化

从 Godbot 左侧栏或 **设置 → 自动化** 打开列表，可按执行方式筛选。Bot 的详情和会话里的快捷入口会打开同一个页面。已有的会话消息、派工计划和事件触发器都在列表中。

点击 **新建自动化**，选择执行方式和触发规则。

- **会话消息** 把消息或指令发送到一个 Bot 或群聊。启用 DSH 的「自动化任务」插件后，可选择一次、间隔、每日、每周、五字段 Cron 或 iCalendar RRULE。例如选择时区 \`Asia/Shanghai\` 和 \`0 9 * * 1-5\`，工作日上午九点就会发到目标会话。
- **Bot 派工** 给负责人创建任务，要求提交证据并由你验收。可选择一次、间隔、每日、每周、签名 Webhook 或 GitHub 公开仓库事件。
- **工作流** 运行任务板中已保存的工作流，可选择同样的触发规则，并绑定指定的工作流版本。

展开一项日程可编辑、立即运行、暂停、恢复或删除。**运行记录** 可打开投递会话，或在任务板查看对应的任务或工作流。派工与工作流计划保留最近 50 条运行记录。删除计划后，已派发的任务仍可在任务板查看。

本机 Host 负责调度，浏览器可以关闭。Host 重启后，周期派工把停机期间错过的时段合并为一次，随后回到原周期。暂停后恢复的计划从下一个有效时间开始。

### 工作台收件箱和团队模板

- 左栏的 **工作台收件箱** 汇总当前 Bot 私聊和群聊中可处理的审批与提问。
- 展开 **群聊自动分派** 可让管理员优先的群使用 DSH 模型选择执行者。显式点名优先，判断不明确或模型超时由管理员接手。
- 收件箱里的 **团队模板** 支持导出全部公开成员和群，或只导出所选群。JSON 包含角色、指令、群成员关系、技能名称与计划定义。导入页面先展示预览，确认后生成新 ID。技能清单供目标 owner 核对配置，计划要逐项点击 **启用计划** 才会执行。模板不携带原会话、记忆或连接器授权。

### 查看成员实际使用的连接器

在完整团队中打开一个 Bot 私聊，点聊天标题，在详情中展开 **连接器工具**。这里显示当前模型后端、连接器状态、最近一次工具目录和调用回执。

DSH、Claude Code 和 Codex 成员可从当前会话调用已授权的应用工具，实际操作沿用宿主审批和连接器只读设置。撤销成员授权会对已打开的会话生效。CLI 不能表示某个工具的参数约束时，详情会说明原因。任务使用负责 Bot 的工具和权限配置。

### 远程访问 Mac 和 Linux 的终端与桌面

在 Apple 芯片 Mac 的 Godbot 工作台打开 **远程访问 → 终端与桌面 → 本机**，选择 **开启远程访问**。Godbot 会启动随包提供的签名组件。通过 **打开 macOS 权限设置** 授予屏幕录制和辅助功能权限。组件会随 Godbot 自动更新，等当前会话结束后再切换。

在 Linux 目标端安装 Godbot Computer Host，运行 `godbot-computer manage`，选择 **Pair controller**。Mac 可以直接在 **本机** 面板创建配对链接。在 Android App 的 **远程访问** 或 Web 工作台的 **远程访问 → 终端与桌面** 粘贴配对链接并核对指纹。每个控制端使用单独的一次性配对链接。

有图形会话时可以 **查看桌面**，设备所有者同意后才能使用鼠标和键盘。无桌面的 Linux 服务器可以 **打开终端**。终端以目标账号运行。目标端可以随时结束会话、移除已记住的权限或撤销控制端。[远程终端与桌面的安装、权限、网络和升级说明](../computer-host/README.md)

### Bot 的浏览器和桌面

在标准 DSH Web 的完整团队中打开一个 Bot 私聊，选择标题旁的 **浏览器 → 打开执行环境**。默认在 DSH 服务器上按 Bot 启动独立的 Chromium 配置目录。宿主需要有 Chrome 或 Playwright Chromium，也可以通过下方配置的 `executablePath` 指定浏览器绝对路径。

- 面板显示实时画面。点 **接管网页** 后可以点击画面、输入文字、滚动或打开网址。
- **交还给 Bot** 让成员继续操作同一页面。
- 断开面板连接且 20 秒无心跳时，接管权自动释放。

**独立 Linux 桌面。** 要给每个 Bot 分配独立桌面，先在目标 Docker 引擎上构建镜像（在仓库根目录执行；使用云端 Docker context 时，在该 context 上构建或预置同一镜像）：

```sh
docker build -t dsh-godbot-browser:1 src/host/team-runtime/browser-container
```

然后在该 web profile 的 `cordis.patch.yml` 合并 Godbot 配置并重启 Host。`cloudContext` 填写管理员已配置的远程 Docker context，仅使用本机容器时可省略；可按需补充 `containerContext`、`cloudImage` 或 `dockerCommand`。

```yaml
- id: godbot
  config:
    teamWorkspace:
      serverBrowser:
        containerImage: dsh-godbot-browser:1
        cloudContext: my-dedicated-cloud
```

从面板选择 **独立容器** 或 **云端容器**，运行后可在 **网页 / 完整桌面** 之间切换。完整桌面包含 X11、Openbox、Chromium 和终端，每个 Bot 的工作目录 `/profile/work` 随其专属数据卷保留。

Bot 可用 `godbot_desktop_view` 读取当前画面与窗口标识，再用 `godbot_desktop_input` 申请对该窗口进行一次输入，owner 的批准只对该次请求生效。关闭执行环境会结束该 Bot 的进程，其他 Bot 可继续工作。桌面图像、输入和控制权通过 Host 的 owner 接口传输；Docker 通过容器内连接访问 Chromium。

### 网页搜索

Godbot 提供 `auto` 网页搜索，可在 DSH profile 中启用。DSH 按当前 profile 的选择运行 `web_search`：启用 `auto` 后，搜索先尝试当前会话模型线路支持的原生搜索；该线路缺少 API key 或无法搜索时，改用 Bing、DuckDuckGo 的公开结果页。每次结果的 `Search backend` 字段说明实际来源。

DSH Web 0.2.2-rc.1 的网页搜索设置页提供内置 DeepSeek 选项。要选择 `auto`，在该 profile 的 `cordis.patch.yml`（默认 web profile 位于 `~/.dsh/profiles/web/cordis.patch.yml`）合并以下配置并重启 DSH。若已有 `web` 配置，保留原有字段及所选 `fetchProvider`，仅修改 `searchProvider`。该选择适用于该 profile 内使用 DSH `web_search` 的会话。

```yaml
- id: web
  config:
    searchProvider: auto
    fetchProvider: http
```

## 浏览器示范、执行策略与远程 Agent

- **浏览器示范。** 在 Bot 私聊打开网页浏览器并接管网页，展开「浏览器示范」，填写目标后录制。Godbot 保存网页来源、点击、表单输入动作和按键次序。输入值、网页正文、截图及完整网址不进入示范。结束后点「整理成 Skill 提案」，回 Bot 私聊检查并批准。获批后技能分配给此 Bot，可在能力设置里授权给其他 Bot。录制使用 DSH Web 的服务端浏览器。
- **执行策略。** 在「设置 → 执行策略」按 Bot、发起来源、工具和可选目标加规则，先用「预览规则结果」确认匹配。工具填写具体名称、前缀加 `*`，或用 `changes` 匹配可能修改状态的工具。匹配到禁止时直接拒绝，匹配到要求批准时沿用审批卡。审计保留触发来源和审批结果，可按 Bot、来源和决定筛选并导出。规则覆盖 Godbot 接管的工具调用。原生 CLI 的内部能力仍由其沙箱及审批机制约束。
- **远程 AG-UI。** 在「设置 → 远程 Agent」注册 AG-UI 的运行地址，按需保存 Bearer 凭据，再在 Bot 的模型设置选取该 Agent。远端接收该 Bot 的文字对话，工作台流式显示回复，工具状态可在「查看会话执行记录」里续读。Host 不会将本机工具或文件提供给远端。停止会关闭本端的流，远端的内部审批、执行及取消由其服务负责。执行地址默认使用公网 HTTPS。可在 `config.teamWorkspace.remoteAgents.allowPrivateOrigins` 中为已知的内网服务加精确的协议、域名和端口。
- **执行策略。** 新建自动化时可选择「只检查并反馈」，限制经过 Host 工具网关的修改类工具。自动派工的发起来源会保留到后续转派。
- **业务组件。** 「设置 → 业务组件」编辑 JSON 蓝图、预览、保存草稿并发布。通过同一页单独授权 Bot 和数据函数。Bot 可用 `list_components` 查看获准版本，用 `show_component` 提交参数或显示表单。组件用 Deep View 的声明式控件。发布新版与修改草稿分开，撤销授权对后续调用立即生效。

### 组织账号登录共享工作区

如果已有 OIDC 身份提供商，可在工作区 Host 的 Godbot 配置增加以下设置。可使用实体组织已有的应用注册。

```yaml
- id: godbot
  config:
    automation:
      publicUrl: https://godbot.example.com
      oidc:
        issuer: https://id.example.com/organization
        clientId: godbot-sharing
        clientSecretEnv: GODBOT_SHARING_OIDC_SECRET
```

提供商的回调地址设为共享站点的 `/share/oidc/callback`，并在 ID Token 提供已核验的邮箱。配置 `clientSecretEnv` 时，由 Host 的环境提供密钥。将 `/share/` 反代到共享监听端口，并保留公网 Host。管理员在「多人共享与审计」为已有共享用户保存组织账号邮箱。该用户可从共享主页使用组织账号登录，权限沿用已分配的范围。已有的一次性邀请同样可用。

## 为 Bot 选择 Agent 路由

在 Web 或 Android 的 Bot 详情打开 **Agent 路由**。固定模式使用现有的主 Agent。自动模式可为已注册的本机 ACP Agent 创建配置，按消息来源指定候选顺序，并设置默认候选。宿主按顺序验证候选的会话恢复、权限、MCP 和本轮所需的输入能力。Agent 使用宿主账号及该会话工作目录，并自行管理登录、推理和计费。

第一次派发成功后，会话继续使用绑定的 Agent。在聊天的路由选择中可以明确切换 Agent 或重新按规则选择。切换会建立新的 ACP 原生会话，请在下一条消息中提供所需的衔接信息。若断线或重启时任务可能已被 Agent 接收，聊天会显示待恢复。先检查该任务的实际结果，再决定后续操作。运行中发送的追加消息排入下一回合。

这次升级退役旧的 Bot 故障转移。现有 Bot 以固定模式继续使用原来的主 Agent。原配置和历史可查阅。能迁移的 ACP 候选会生成待确认草稿。旧备用 Bot 可通过显式派工处理任务。

自动模式首版使用本机 ACP 启动器。沙箱账号使用固定模式。OpenCode 的 `build` 和 Gemini CLI 的 `yolo` 只适用于明确授予完整权限的直接用户回合。两者较低权限模式的内置策略需要单独验证。使用其他权限预设时，宿主按 Agent 实际声明和确认的模式判断能否使用。

## 本地 Agent 与沙箱多账号

打开 **设置 → 本地 Agent**。列表按提供商显示本机检测到的 CLI、自定义 ACP 以及已有隔离环境支持的 Agent。点开 Antigravity、Claude Code 或 Codex，即可管理该提供商的本机账号和隔离账号。

- **单账号** 使用本机 CLI。需要隔离账号时，在 **设置 → 沙箱** 开启 **启用沙箱多账号**，开关按 DSH profile 保存。
- **自动创建沙箱** 在 **设置 → 沙箱 → 创建沙箱** 选择提供商和要共享的项目目录，也可使用新的空目录。macOS 14 或更新的 Mac，以及 x86-64 和 ARM64 Linux 宿主机支持自动创建。实例详情会显示准备 Lima、启动 Ubuntu、安装 CLI 和核验挂载的进度。创建后在提供商账号页完成 CLI 登录。
- **管理沙箱实例** 支持按名称、提供商、路径或 ID 搜索，并按状态筛选。打开实例详情可启动、停止或重试失败的创建。手动停止会保留虚拟机中的登录状态，之后从详情页启动可继续使用。正在使用的沙箱需等 Agent 或登录终端结束后才能停止。
- **删除沙箱** 会删除 Godbot 管理的虚拟机及其登录数据，保留共享项目目录。当前 profile 还有 Bot 绑定时，先更换对应 Bot 的账号。外部登记的沙箱在这里可以查看，生命周期操作由原运行时负责。
- **添加账号** 时选择已登记的隔离环境，可以填写便于识别的名称。没有可用环境时，可从提示直接进入对应提供商的沙箱设置。点 **登录** 完成厂商授权，再点 **核验身份** 获取 CLI 返回的登录状态及可用的账号标识。
- **设为默认** 后，为新 Bot 选择该提供商时会使用首选账号。也可以给不同 Bot 显式选择不同账号和允许挂载的工作目录，既有会话继续使用已绑定的账号。
- **更多操作** 可以编辑名称、查看目录和登录命令，或将账号从该提供商的列表移出。已登记的环境可以再次添加，账号盘上的厂商登录仍可使用。

Linux 上请以普通用户运行 Godbot，并安装 QEMU、相应 EFI 固件和 OpenSSH 客户端。沙箱通过 QEMU 的 9p 文件系统共享所选目录。Ubuntu 24.04 的安装示例如下。

```sh
# x86-64
sudo apt install qemu-system-x86 qemu-utils ovmf ipxe-qemu openssh-client curl tar

# ARM64
sudo apt install qemu-system-arm qemu-utils qemu-efi-aarch64 ipxe-qemu openssh-client curl tar
```

若宿主已提供 `/dev/kvm`，运行 Godbot 的用户需要能读写该设备。完成配置后，回到 **设置 → 沙箱** 刷新检测。参考 [Lima 的 QEMU 说明](https://lima-vm.io/docs/config/vmtype/qemu/)。

### 在页面中登录本机 CLI

本机 CLI 没登录或登录过期时，Bot 的这一轮会以修复卡片结束，卡片上有 **登录**。也可以在 **设置 → 本地 Agent** 的 CLI 详情（Claude Code、Codex 是本机账号那一行）或新建 Bot 时 CLI 卡片上点 **登录**。Godbot 在宿主上运行 CLI 自己的登录命令，把它给出的链接、一次性码或登录界面放到页面上。凭据由 CLI 自己保存，Godbot 不读取也不保存。登录成功后，修复卡片上的 **重试** 会重新运行失败的那一轮。

| CLI | Godbot 运行的命令 | 页面上怎么完成 |
| --- | --- | --- |
| Claude Code | `claude auth login --claudeai` | 页面和宿主在同一台电脑上时，打开登录页面，浏览器完成后自动结束。在其他设备上打开时，登录页面会显示授权码，把它粘贴回 Godbot。 |
| Codex | `codex login --device-auth` | 打开 `auth.openai.com/codex/device`，输入页面显示的一次性码。账号不允许设备码登录时，可以改用浏览器登录（`codex login`）。 |
| 其他内置 CLI（Gemini、Cursor、Devin、Qwen 等） | 该 CLI 的登录命令 | 页面里打开一个终端，按 CLI 自己的登录界面操作，链接可以直接点开。 |

自定义 ACP Agent 没有已知的登录命令，需要按它自己的文档登录。沙箱账号仍用下面的 `godbot sandbox login`。

### 在沙箱中登录 CLI

在运行 Godbot Host 的机器上查看账号，并在交互终端给需要的 CLI 登录，登录可以在创建第一个聊天前完成。下例使用已登记的账号 ID `sandbox-agy-a`。用本地安装脚本安装时，可通过 `~/.dsh/profiles/web/node_modules/.bin/godbot` 调用该命令。

```sh
godbot sandbox list
godbot sandbox login sandbox-agy-a antigravity
godbot sandbox login sandbox-agy-a claude
godbot sandbox login sandbox-agy-a codex
```

登录与聊天使用同一个 Linux 用户、HOME 和钥匙环。Codex 走原生设备码登录，个人账号或组织须允许该方式。账号沙箱按需启动，聊天使用的 Agent 协议经 SSH stdio 传递，模型请求由 guest 内的官方 CLI 发出。切换账号应新建会话；已绑定的会话在相同账号和工作目录恢复。参考：[Codex 官方登录说明](https://developers.openai.com/codex/auth) · [Claude Code 登录说明](https://code.claude.com/docs/en/authentication)

### 宿主账号清单

Host 按需读取 `~/.local/share/dsh-godbot/sandbox-accounts/<id>.json`，也可以给 Host 和本机 `godbot` 命令设置相同的 `GODBOT_SANDBOX_ACCOUNTS_DIR`。账号目录和 JSON 清单由 Host 用户持有，可分别设为 `0700`、`0600`。公开给 Bot 选择器的只有账号显示名、CLI 类型和授权目录；真实凭据始终交给 guest 内的 CLI 管理。

以下示例描述一台已配置好的 Lima VZ Ubuntu 虚拟机。把示例值换成实际的绝对路径、`/etc/machine-id`、非 root 用户 UID 和挂载源标签。管理脚本由宿主部署提供：

- `start` 启动或复用对应 guest，并使账号钥匙环就绪；
- `ssh` 以该账号用户执行命令，支持 `-T` 或 `-tt`、仅限回环的 `-R`，以及 `--` 后的逐个参数。

Guest 需要 `/usr/bin/python3` 和该用户的 systemd user manager，用于验证挂载与回收 Agent 进程树。

```json
{
  "id": "sandbox-agy-a",
  "name": "沙箱 A",
  "machineId": "0123456789abcdef0123456789abcdef",
  "uid": 1000,
  "start": ["/Users/owner/.local/lib/godbot/vmctl", "start", "a"],
  "ssh": ["/Users/owner/.local/lib/godbot/slot-ssh", "a"],
  "programs": {
    "antigravity": "/usr/local/bin/agy",
    "claude": "/usr/local/bin/claude",
    "codex": "/usr/local/bin/codex"
  },
  "workspaces": [
    {
      "hostPath": "/Users/owner/code/project-a",
      "guestPath": "/mnt/godbot-shared/project-a",
      "filesystem": "virtiofs",
      "source": "lima-0123456789abcdef",
      "readOnly": false
    }
  ]
}
```

### 给现有沙箱增加本机项目

设置里的目录选择器列出清单中的挂载根目录，原生运行接口也接受这些目录下的真实子目录。增加一个项目需要同时配置虚拟机挂载和账号清单。准备好要导出的项目目录，先结束该 VM 中活动的任务和终端，再按以下顺序操作。命令示例使用实例 `a`，`LIMA_HOME` 指向该部署的实例目录，`vmctl` 和 `slot-ssh` 指向上面清单使用的管理脚本。

```sh
vmctl stop a
limactl edit -y --set '.mounts += [{"location":"/Users/owner/code/project-b","mountPoint":"/mnt/godbot-shared/project-b","writable":true}]' a
vmctl start a
slot-ssh a -- findmnt --mountpoint /mnt/godbot-shared/project-b -n -o TARGET,FSTYPE,SOURCE,OPTIONS
```

1. 在该账号的 `workspaces` 追加一项。宿主路径填写真实绝对路径；guest 路径、`filesystem` 和 `source` 填写 `findmnt` 在**精确挂载点**读回的值。只读项目在 Lima 设置 `writable: false`，确认 guest 显示 `ro` 后将清单设为 `readOnly: true`。
2. 运行 `godbot sandbox list` 核对，然后在 **Bot 详情 → 运行环境** 中选择该目录。Host 每次启动都会核对 guest 机器身份、用户、挂载点、文件系统、来源和读写属性；路径未登记、挂载缺失或身份变化会在启动时报错。
3. 多个账号协作时，可以导出同一宿主项目供读取。并行修改代码时，为各账号分别导出独立 checkout。普通 Git linked worktree 的 `.git` 文件可能引用宿主的公共 Git 目录，guest 需要独立执行 Git 命令时请使用独立 clone。宿主项目之外的目录始终按单独授权处理。参考：[Lima 文件系统挂载](https://lima-vm.io/docs/config/mount/#virtiofs)

设计与验收细节见 [MULTI_ACCOUNT_DESIGN.md](../MULTI_ACCOUNT_DESIGN.md) 和 [MULTI_ACCOUNT_ACCEPTANCE.md](../MULTI_ACCOUNT_ACCEPTANCE.md)。

## CI、Webhook 与用量控制

### 签发凭据并从 CI 派工

1. 在「设置 → 任务板 → CI 凭据」给当前团队签发凭据，按用途勾选派工、查看与等待、导出证据。凭据可覆盖当前 Bot 工作区，也可以限定到单个 Bot 或群聊；每个团队可单独撤销。
2. 将只显示一次的凭据写入 CI 的 secret 文件，设置 `GODBOT_URL` 为面板显示的地址，`GODBOT_TOKEN_FILE` 指向该文件。
3. 插件的 npm 包自带 `godbot` 命令，客户端可通过 `npm install <插件包.tgz>` 安装，再用 `npx --no-install godbot` 运行。Host 只在同机回环地址监听，远程 CI 可以通过受控隧道连接。

```sh
godbot run --bot "$BOT_ID" --title "复核本次变更" --criteria "提交测试结果和结论" --request-id "$CI_JOB_ID"
godbot wait "$RUN_ID" --timeout 120
godbot inspect "$RUN_ID"
godbot export "$RUN_ID" --output evidence.json
```

- 工作区凭据可用 `--bot` 指定 Bot 名称或 ID，省略时由团队负责人接单；`--member` 是同一参数的别名。绑定单个 Bot 或群聊的凭据直接使用已授权目标，运行时省略这两个参数。
- `run` 的 JSON 输出给出 `runId`。同一身份重复发送相同的请求 ID 和内容，会收到原运行 ID。
- `wait` 追踪负责人和下游任务，可用原 ID 继续等待。`export` 导出证据文本、版本及验收回执。
- 使用外部 MCP 客户端时，配置 stdio 命令 `godbot mcp` 和同一组环境变量。CLI 和 stdio MCP 可按同一个运行 ID 查看状态和证据。
- 在「CI 凭据」面板可以验收指定目标的回报或要求返工。Bot 转为私密后，相关外部访问会关闭。

`godbot wait` 的退出码：

| 退出码 | 含义 |
| --- | --- |
| `0` | 全部已验收 |
| `1` | 失败或已停止 |
| `2` | 输入或授权错误 |
| `3` | 需要审批、补证据或人工验收 |
| `4` | 等待超时 |
| `5` | 需要核对原生执行结果 |

### Webhook

在 **设置 → 自动化 → 新建自动化** 选择 Bot 派工或工作流，将触发方式设为 **Webhook**。将创建后显示的 URL 和签名密钥交给事件发送方。发送 JSON 时：

- `X-Godbot-Delivery`：稳定的投递 ID；
- `X-Godbot-Signature`：`HMAC-SHA256(secret, deliveryId + "\n" + 原始请求体)` 的小写十六进制值。

有效请求返回 HTTP 202 和运行 ID。暂停触发器后停止接收新事件。

**GitHub 事件。** GitHub 公开仓库也可在此订阅仓库和事件类型，由 Host 轮询官方事件列表。默认从订阅时的游标开始；勾选「创建时处理最近一条匹配事件」可取回一个已有事件来核对执行结果。

### 用量上限与备用模型

打开「设置 → 用量 → 用量上限与备用模型」，选择整个 profile 或单个 Bot，可设置 UTC 日、月 token 与估算美元门槛。美元值使用配置的每百万 token 费率，界面单列未定价调用和未报告用量。

- 达到上限后，新工作延迟派发，已经启动的任务可以结束；手动任务是否也受限制由「达到上限时暂停」决定。
- 使用 DSH 模型路由时，可给成员指定一个已配置的 API 备用模型。只有 Host 收到明确的额度拒绝、且本次请求尚无输出时，才会切到备用模型；到供应商给定的时间再试原路由，未给时间时一分钟后重试。

## 与同事共享工作区

在「设置 → 任务板」展开 **多人共享与审计**，为每位同事创建个人邀请，再为该身份选择资源及权限并保存。对方从个人邀请进入单独的共享页面。邀请只能兑换一次，有效期 15 分钟；登录会话有效期 7 天。可以给该人生成新的设备邀请，或立即撤销此人的所有登录。

| 权限 | 范围 |
| --- | --- |
| **查看** | 读取获准成员或群聊的历史、搜索、下载附件和导出会话证据。 |
| **聊天** | 另可发送消息或上传附件（每个最多 2 MiB）。 |
| **管理与审批** | 处理对应资源的工具审批和该 Bot 已报告的任务。 |

- 每种资源单独授权，可选择普通 Bot 或群聊。Bot 转私密后，其私聊及仍包含它的群从共享入口撤下。共享会话时，历史消息和曾经在该会话分享的材料也对获准人可见。
- 共享导出的内容包括该对话的历史消息和证据。邀请及登录凭据由身份服务保管。完整团队中由 Bot 交付的本机文件，须仍在获准资源的公开工作目录中才能下载；修改工作目录、文件指向或撤权后，旧下载地址会重新检查。
- 共享用户通过自己的配对身份操作，服务端记录授权变化、聊天、上传、导出、验收和审批，owner 可在同一面板查看审计。授权成员聊天会使用该成员已配置的模型、工具与执行权限。
- 默认邀请使用本机回环地址。同事从其他设备访问时，可由运维配置 HTTPS 反向代理，把共享站点的 `/share/` 转发到界面显示的本机监听端口，并将 Godbot 插件配置的 `automation.publicUrl` 设为该 HTTPS 站点的来源地址，保留对应 Host 头。

## 加密备份和换机

先结束活动任务，关闭使用源或目标 DSH 数据目录的 Host。目标 profile 需先安装并启动一次 Godbot。

备份包含 Bot 任务与工作流数据库、完整团队状态和记忆、所属的 DSH v4 JSONL 会话、引用的附件，以及工作台创建的工作目录。文件使用 scrypt 派生密钥和 AES-256-GCM 加密，命令会输出归档的 SHA-256。密码文件应只允许本人读取。

```sh
godbot workspace backup  --home /old/dsh --profile web --file team.godbot --password-file /private/backup-key
godbot workspace restore --home /new/dsh --profile web --file team.godbot --password-file /private/backup-key --map /old/project=/new/project
```

- 每个外部项目可指定一次 `--map`。备份格式为 v2，覆盖 Bot 团队和任务板。项目目录在目标机器上准备好后，可以用路径映射恢复会话。
- **需要在目标机重新配置：** 注册的自定义 CLI、CLI 登录、MCP 授权、浏览器登录态、CI 令牌和真人会话。
- 恢复会保留共享附件和审计记录，并清空真人权限，暂停计划与 GitHub 订阅。Claude、Codex、Antigravity 和自定义 ACP 的原生会话还依赖各工具在目标机可访问的会话存储。
- **中断恢复：** 关闭目标 Host，运行 `godbot workspace recover --home /new/dsh --profile web`。
- **回滚：** 完成恢复后可用 `godbot workspace rollback --home /new/dsh --profile web` 回到该次恢复前的工作台，回退会撤销恢复后在目标工作台产生的修改。
- 自定义了 Godbot `stateDir` 的 profile，需给每条命令加 `--state-dir`。

## 命令行速查

| 命令 | 用途 |
| --- | --- |
| `godbot sandbox list` | 列出已登记的沙箱账号 |
| `godbot sandbox login <账号ID> <antigravity\|claude\|codex>` | 在沙箱账号内登录对应 CLI |
| `godbot run --bot <Bot> --title … --criteria …` | 给 Bot 派工 |
| `godbot run --workflow <ID> --revision <版本>` | 运行指定版本的工作流 |
| `godbot wait <runId>` | 等待运行结束，退出码见上表 |
| `godbot inspect <runId>` | 查看运行状态 |
| `godbot export <runId> --output <文件>` | 导出证据、版本和验收回执 |
| `godbot mcp` | 以 stdio MCP 服务运行 |
| `godbot workspace backup\|restore\|recover\|rollback` | 加密备份、恢复、中断恢复与回滚 |

常用环境变量：

| 变量 | 用途 |
| --- | --- |
| `GODBOT_URL` | CI 访问的 Godbot 地址 |
| `GODBOT_TOKEN_FILE` | 保存 CI 凭据的 secret 文件路径 |
| `GODBOT_SANDBOX_ACCOUNTS_DIR` | 自定义沙箱账号清单目录 |
| `GODBOT_UPDATE_CHECK` | 设为 `0` 时 Host 不检查、不下载、不安装更新 |
| `GODBOT_UPDATE_API` | 从另一个与 GitHub API 同形的服务读取发布列表（测试用）；安装包仍按其声明的 SHA-256 校验 |
| `GODBOT_E2E_CLAUDE_CONFIG_DIR` / `GODBOT_E2E_CODEX_HOME` | 真实 E2E 测试使用的账号目录 |

## 故障排查

### 安装后提示 DSH 依赖有两份

如果团队工作台提示 `This DSH profile uses a separate copy of @deepseek-ai/dsh-scope`，该 profile 里的包管理器装了另一份 DSH 作用域依赖。Godbot 需要与 DSH 共用这份依赖，才能让每个 Bot 只使用获准的工具。

退出这个 profile 的 DSH 进程，然后在 Godbot 源码目录运行修复命令，再启动同一个 profile。

```sh
npm exec --yes --package=pnpm@11.29.0 -- node scripts/install-local.mjs web --repair
dsh web
```

如果使用了自定义 profile，把两条命令中的 `web` 换成原来的名称。修复时会临时使用 pnpm 11.29.0，按当前安装的 Godbot 版本链接 DSH 依赖，原安装包和团队数据继续使用。

| 现象 | 处理 |
| --- | --- |
| **CLI 启动失败** | 以运行 DSH 的系统用户检查 `codex --version`、`claude --version` 或 `agy --version` 及登录状态，然后在该 Bot 的私聊重试。没登录或登录过期时，点修复卡片上的 **登录**。登录和授权交给原生 CLI，无需把订阅凭据填入团队聊天。 |
| **会话中断或投递状态待核对** | 先用原生会话 ID 检查历史与工作区，再决定是否重发。原会话无法恢复时，用交接摘要新开会话，保留新旧会话的关联。刷新浏览器会从 Host 重新读取状态。 |
| **终端仍控制会话** | 在该 Bot 的原生面板点击「交还聊天」。终端确认退出后，等待中的 Bot 消息才会继续。 |
| **DSH 模型报错** | 查看成员实际使用的 provider、model、HTTP 状态和错误信息，也可在普通 dsh 会话中用同一路由对照。确认另一条路由可用后，可在空闲成员面板显式切换。 |
| **侧栏缺失或连接失败** | 核对当前 profile 的插件状态、DSH 版本与 owner 登录。默认状态目录为 `$DSH_HOME/godbot/<profile>`，使用默认 home 时位于 `~/.dsh/godbot/<profile>`。 |
| **`GODBOT_STATE_IN_USE`** | 每个状态目录只允许一个 Host 持有。核对已有 Host；两个独立实例应使用不同的状态目录。 |
| **自动更新失败** | 原因显示在「设置 → 关于 Godbot」，Host 诊断日志也有记录。下载失败会在 30 分钟后自动重试；安装由 DSH 插件管理器执行，`spawn pnpm ENOENT` 表示运行 dsh 的环境里找不到 pnpm，需把 pnpm 加入该环境的 `PATH`（或为插件管理器配置 `pnpmCommand`）后点「重试」。自动安装失败的版本不会再自动重试。 |

## 开发与验证

```sh
npm ci
npm run build
npm test
npm pack --dry-run
```

构建会生成手机链路（`src/link` → `src/host/team-runtime/mobile-link.js`）、浏览器入口和 Host 构建标识，三者都要和源码一起提交；`npm run typecheck` 检查 `src/link` 的类型。常规测试使用本地夹具，覆盖协议回执、迟到事件、工作区、审批和任务依赖。

| 命令 | 说明 |
| --- | --- |
| `npm test` | 单元与集成测试 |
| `npm run test:e2e` | 浏览器端到端测试，默认 `release` 套件；可加 `--artifact <tgz>` 测试指定安装包 |
| `npm run test:e2e -- --suite release --strict --retries 1 --artifact <tgz>` | 发布结论用的严格模式：跳过的用例算未通过，除非用 `--allow-skip <用例> --waiver-reason <原因>` 写明；失败的用例在同一安装包上重跑，每次结果都留在报告里（重跑的证据放在 `<用例>.attempt-<n>`） |
| `npm run test:e2e -- --suite release --jobs <1-8>` | 同时跑几个用例。每个用例有自己的 Host：目录、DSH home、端口、模型 fixture 和浏览器 context 都是独立的。`release` 套件默认 4 个，可用 `--jobs` 或环境变量 `GODBOT_E2E_JOBS` 改，设成 1 就恢复逐个跑；最长的几个用例先开始跑。只有 `release` 和 `all` 套件能并行，live 套件共用真实账号，仍然逐个跑。中断后用 `--resume-from` 接着跑时，所有已通过的用例都会保留，不要求它们按顺序连在一起 |
| `npm run test:e2e -- --case UPGRADE-PREVIOUS --previous <tgz>` | 从上一公开版升级：先装指定的旧版安装包，建 Bot、会话和看板任务，再升级到当前构建，检查 Bot、会话和任务都保留，升级后能接新任务，重启后仍在。发版工具传入最新的已发布安装包；未传 `--previous` 时记为 `skipped` |
| `npm run test:e2e -- --case E12` | 0.1.0 迁移测试：用仓库里的 0.1.0 基线提交构建旧版并升级，两套名册切换为一套后只保留 Bot 的数据。仓库中没有该提交时记为 `skipped` |
| `npm run test:e2e -- --case UPDATE` | 自动更新：从本机模拟的发布列表下载、校验新版本，经 DSH 插件管理器安装，重启后运行新版本 |
| `GODBOT_RELAY_BIN=<godbot-relay> npm run test:e2e -- --case PHONE` | 手机链路：经 godbot-server 中继配对、调用团队接口、交换推送密钥，离线时经（模拟的）FCM 收到加密推送，移除后无法再连。未设置 `GODBOT_RELAY_BIN` 时记为 `skipped` |
| `GODBOT_RELAY_BIN=<godbot-relay> npm run test:e2e -- --case PHONE-PAGES` | 手机 App 的每个页面经加密链路各做一次读和一次写（Bot、群、记忆、日程、工作文件夹、用量、Bot 浏览器、密钥、模型服务商、连接器、能力、更新、诊断、侧聊），写入都在电脑上核对 |
| `GODBOT_RELAY_BIN=<godbot-relay> node test/e2e/phone-host.mjs` | 常驻的测试宿主：隔离的 Godbot、中继和一个本地控制接口，给手机 App 的 UI 测试用（打印配对链接） |
| `GODBOT_RELAY_BIN=<godbot-relay> GODBOT_ANDROID_E2E=<godbot-app> npm run test:e2e -- --case PHONE-ANDROID` | 真机流程：模拟器上的 Godbot Android App 扫码配对、加载团队、给主 Bot 发消息并显示回复。需要已构建的 App 和一台运行中的模拟器 |
| `GODBOT_RELAY_BIN=<godbot-relay> GODBOT_ANDROID_E2E=<godbot-app> npm run test:e2e -- --case PHONE-MEMBER-WORK` | 群成员的工作过程：同一个成员同一轮，在网页的工作面板和 App 的底部弹层里核对工具数量和状态（运行中、结束后各一次），再从手机停止成员的工作。运行期间关闭模拟器的系统动画，结束后恢复 |
| `npm run test:e2e -- --case E1` | 验证跨后端读取连接器工具 |
| `npm run test:e2e -- --case E2` | 验证写入审批、撤权、重启和终端交还 |
| `npm run test:e2e -- --suite live-connectors` | 通过本机已登录的 Claude Code、Codex 调用测试工单服务 |
| `npm run test:e2e -- --suite live-routines` | 在临时 DSH 工作区中验证定时任务：群聊双成员回复、Bot 会话定时投递、重启后的运行记录 |
| `node test/external/live-control.mjs codex` | 对新 CLI 版本做真实插话验证，参数可换成 `claude` 或 `antigravity` |

> [!WARNING]
> `live-*` 套件和 `test/external/live-control.mjs` 使用本机已登录的账号，会消耗对应订阅或模型额度。测试用的 DSH profile 和工单数据均为临时创建。`L-BOT-WORKFLOW` 可通过 `GODBOT_E2E_CLAUDE_CONFIG_DIR` 和 `GODBOT_E2E_CODEX_HOME` 指定测试账号目录。

仓库的 GitHub Actions（`.github/workflows/verification.yml`）在每次 push 和 Pull Request 时于 macOS 上运行单元测试、构建和 `npm pack --dry-run`，并核对提交的构建产物（`client.js`、`src/host/build-id.js`、`src/host/team-runtime/mobile-link.js`）与源码构建结果一致；合并后这些文件不要手工合并，解决源码冲突后重新 `npm run build`。它还在 Ubuntu 上用两版 DSH 验证打包安装、Bot 对话和重启后的会话恢复。在 Actions 页面选择 **Verify Godbot package → Run workflow** 可运行完整的 `release` E2E 套件；这里没有中继，手机用例会跳过，所以不能作为发布结论。

正式打包时，`npm pack` 会暂存并校验来自 [v0.2.0-rc.22](https://github.com/renjiegod/godbot/releases/tag/v0.2.0-rc.22) 的签名版 Mac 主机组件。设置 `GODBOT_BUNDLED_HOST_ASSETS_DIR` 为现有下载文件所在目录可离线暂存，仍使用相同的签名和校验和。Apple 芯片 Mac 首次打包还会使用 Xcode 命令行工具构建视频编码器，后续打包复用已校验的文件。单元测试、类型检查和客户端构建无需这些资产。

### 发布新版本

发布包只构建一次，验证过的和发布出去的是同一份字节：

1. 修改 `package.json` 的 `version`，运行 `npm run build`，提交并合入 `main`。
2. 在 Actions 页面运行 **Build Godbot release candidate**（`.github/workflows/candidate.yml`），填入这个提交的完整 SHA。它核对提交的构建产物与源码一致，运行类型检查和单元测试，打包并校验 Mac 主机和编码器，把安装包、校验和、Mac 视频编码器源码包和 `candidate.json`（提交、版本、SHA-256、宿主 build ID）放进该版本的草稿 Release，并记录构建来源证明（`gh attestation verify <tgz> -R renjiegod/godbot` 可核对）。已安装的 Godbot 不读草稿；同一版本重新构建会替换草稿。
3. 下载草稿里的安装包，用严格模式跑完整 `release` 套件，升级用例从上一公开版开始：`GODBOT_RELAY_BIN=<godbot-relay> npm run test:e2e -- --suite release --strict --retries 1 --artifact <tgz> --previous <上一公开版 tgz>`。再用 `node scripts/release-candidate.mjs verification <report.json> --candidate candidate.json > verification.json` 生成验证记录，上传到同一个草稿。报告的安装包与 `candidate.json` 不一致、不是严格模式或有用例未通过时，不会生成验证记录。
4. 先用 `node scripts/release-candidate.mjs promote --repo renjiegod/godbot --tag v<version> --dry-run --before-tag` 预检，再推送指向候选提交的同名 tag，例如 `git tag v0.2.0 <提交> && git push origin v0.2.0`。`.github/workflows/release.yml` 不构建也不上传：tag 指向候选提交且该提交在 `main` 上、安装包字节与 GitHub 记录的摘要、`candidate.json`、`.sha256` 和 `verification.json` 一致、没有更新的版本已经发布时，它才把草稿转为正式发布，然后按已安装 Godbot 的方式读取发布列表、下载并核对安装包。版本号带 `-`（如 `0.2.0-rc.4`）时标记为预发布。已发布的 Release 不会再被改动；需要修正时发更高的版本。

已安装的 Godbot 会在下一次检查时发现这个版本（见 [更新](#更新)）。

## 相关文档与第三方声明

| 文档 | 内容 |
| --- | --- |
| [FEATURE_PARITY.md](../FEATURE_PARITY.md) | 功能对照与验证范围 |
| [IMPLEMENTATION_PLAN.md](../IMPLEMENTATION_PLAN.md) | 架构与实现计划 |
| [MULTI_ACCOUNT_DESIGN.md](../MULTI_ACCOUNT_DESIGN.md) | 沙箱多账号设计 |
| [MULTI_ACCOUNT_ACCEPTANCE.md](../MULTI_ACCOUNT_ACCEPTANCE.md) | 沙箱多账号验收记录 |
| [VERIFICATION.md](../VERIFICATION.md) | 发布候选版本验证记录 |

复用组件、原始版权和修改范围见 [THIRD_PARTY_NOTICES](../THIRD_PARTY_NOTICES)，相关许可证全文位于 [`licenses/`](../licenses/)。

## 许可证

本项目以 [MIT 许可证](../LICENSE) 发布。其中来自第三方的部分（例如源自 DS-Bot 的代码，使用 Apache-2.0）继续沿用各自的许可证，详见 [THIRD_PARTY_NOTICES](../THIRD_PARTY_NOTICES)。
