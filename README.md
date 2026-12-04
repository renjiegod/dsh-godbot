<div align="center">

<img src="src/host/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>在自己的电脑上运行 AI 编程团队。</strong></p>

<p>Godbot 是运行在 macOS 和 Linux 上的独立 Go 工作台。你可以让内置 Agent、Claude Code、Codex 和 Antigravity 在同一项目上协作，在浏览器或 Android 上与它们聊天、派工和验收。</p>

<p><a href="#快速开始">快速开始</a> · <a href="#从派工到验收">工作看板</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">发布版本</a> · <a href="README.en.md">English</a></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="工作看板上待验收的“核对测试说明”任务，卡片显示验收条件、Bot 提交的证据和执行会话入口">
</picture>

</div>

## 快速开始

在 macOS 桌面终端或 Linux 终端里运行以下命令。支持 arm64 和 amd64，以当前用户身份安装。

```sh
curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh | sh
```

安装器验证发布者签名和归档的 SHA-256，将 `godbot` 放入 `~/.local/bin`，启动并检查后台服务。桌面安装完成后自动打开工作台。Godbot 默认将团队数据保存在 `~/.godbot`。此后用同一浏览器访问 [127.0.0.1:3090](http://127.0.0.1:3090/)。如果当前终端还没有加载 PATH 设置，可以直接运行 `~/.local/bin/godbot`。

Linux 新安装默认用 Godbot 自己的后台进程，无需 systemd。主机重启后可运行 `godbot start` 重新启动它。

通过 SSH 安装时，按安装器提示从浏览器所在的电脑建立本地转发，再在 Godbot 宿主运行 `~/.local/bin/godbot open --print-url`，用浏览器打开一次性登录链接。只安装 CLI 时，将命令末尾改为 `| GODBOT_NO_SERVICE=1 sh`。[安装与服务说明](https://github.com/renjiegod/godbot/blob/v1.1.18/docs/go-rewrite/update.md#install)

| 命令 | 用途 |
| --- | --- |
| `godbot open` | 在浏览器中打开工作台并登录 |
| `godbot start` | 启动后台服务 |
| `godbot status` | 查看本机服务状态 |
| `godbot stop` | 停止服务 |
| `godbot restart` | 重启已安装的服务 |
| `godbot upgrade` | 手动安装通过校验的新版本，并重启正在运行的服务 |

### 发第一条消息

在 **GodBot** 的聊天顶部选择模型。还没有可用模型时，从模型选择器打开设置，添加模型供应商。也可以从侧栏创建 Bot，并选择 Agent 和工作文件夹。使用 Claude Code、Codex 或 Antigravity 时，在运行 Godbot 的同一系统账号下安装并登录对应的 CLI。[在 Godbot 中登录 CLI](docs/user-guide.zh-CN.md#在页面中登录本机-cli)

把 Bot 的工作文件夹指向一个项目，试着问「这个项目用什么命令跑测试？请指出定义该命令的文件。」

## 从派工到验收

1. **选好 Bot 和项目。** 在侧栏打开 **GodBot**，从聊天顶部选择模型。如果列表为空，从模型选择器打开设置并添加供应商。也可以新建 Bot，使用 Claude Code、Codex 或 Antigravity。用运行 Godbot 的系统账号安装并登录对应 CLI，再将 Bot 的工作文件夹设为项目目录。[本机 CLI 登录指南](docs/user-guide.zh-CN.md#在页面中登录本机-cli)
2. **派一项可以核对的任务。** 在 **工作看板 → 新建工作项** 创建「核对测试说明」，选择 **派给 Bot**。填写验收条件，例如「将 README 中的测试命令与项目配置对照，写出命令并指出定义它的文件」。
3. **查看证据并验收。** 卡片进入待验收后，阅读 Bot 提交的证据。需要了解它做过哪些检查时，从卡片顶部打开执行会话。选择 **验收通过** 或 **退回修改**，后续交付会保存在同一张卡里。[工作看板指南](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## 团队协作

- **私聊与群聊。** 在私聊里跟进一个 Bot 的工作，或在群聊中用 `@` 点名成员。使用 Claude Code、Codex 或 Antigravity 的 Bot 可以从私聊打开 **原生 Agent**，由你接手同一会话，完成后选择 **交还聊天**。[原生会话指南](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **成员配置。** 在 Bot 详情中为每个成员选择工作文件夹、权限、技能和 MCP 工具。需要使用同一 CLI 的多个账号时，可以把不同 Bot 指派给各自的沙箱账号。[Bot 专属技能](docs/user-guide.zh-CN.md#为单个-bot-维护技能)
- **长任务与自动化。** 用 `/goal` 指定完成条件，在会话里跟进、暂停或继续任务。需要反复执行时，可以安排定时任务，或用工作流让一个 Bot 在另一个 Bot 通过验收后接手。[工作流指南](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **Android。** 在 Web 的 **设置 → 手机** 确认中继地址并开启手机访问，用 Android App 扫描一次性配对码。宿主继续执行任务，你可以在手机上回复消息、处理审批和查看同一张工作看板。[Android 配对指南](https://github.com/renjiegod/godbot-app#install-and-pair)
- **远程电脑。** 在 **远程电脑 → 远程工作台** 配对后，可以操作另一台电脑上的会话和看板。要把任务派到其他电脑执行，在 **工作看板 → 电脑集群** 邀请工作节点并授权。远程桌面和终端使用单独的电脑配对入口。[工作台与集群指南](https://github.com/renjiegod/godbot/blob/v1.1.15/docs/go-rewrite/computer-cluster.md) · [从 Android 访问桌面和终端](https://github.com/renjiegod/godbot-app#remote-computers)

## 更新

在 **设置 → 关于 Godbot** 查看版本、检查更新和选择自动更新方式。也可以在终端管理服务。

| 命令 | 用途 |
| --- | --- |
| `godbot --version` | 显示已安装的版本 |
| `godbot status` | 查看后台服务状态 |
| `godbot start` / `godbot stop` | 启动或停止后台服务 |
| `godbot restart` | 重启服务 |
| `godbot upgrade` | 校验发布者签名和归档的 SHA-256，安装新版本，并重启正在运行的服务 |

<a id="从源码安装"></a>

## 从源码运行

选择要构建的发布标签，使用该标签 `go.mod` 指定的 Go 工具链。以下以 `v1.1.15` 为例，在临时工作区和空闲端口启动开发实例。

```sh
git clone --depth 1 --branch v1.1.15 https://github.com/renjiegod/godbot.git
cd godbot
go build -o ./godbot ./cmd/godbot
GODBOT_HOME="$(mktemp -d)" ./godbot serve --writable --listen 127.0.0.1:0 --no-open
```

打开终端打印的一次性登录链接。按 Ctrl+C 停止开发实例。

## 许可证

Godbot 采用 MIT 许可证。第三方组件沿用各自的许可证。[MIT 许可证](LICENSE) · [第三方声明](THIRD_PARTY_NOTICES)
