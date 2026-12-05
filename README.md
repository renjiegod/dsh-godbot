<div align="center">

<img src="src/client/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>在自己的电脑上运行 AI 编程团队。</strong></p>

<p>在同一个工作台使用 Claude Code、Codex、Antigravity 和 Godbot 内置 Agent。用私聊或群聊沟通，在工作看板派工，验收时从卡片打开 Bot 的执行会话和交付证据。</p>

<p><strong><a href="#快速开始">快速开始</a></strong> · <a href="docs/user-guide.zh-CN.md">使用指南</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">发布版本</a> · <a href="README.en.md">English</a></p>

<p><sub>macOS 和 Linux 宿主 · Web 与 Android 客户端</sub></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="Godbot 工作看板和一张待验收的任务卡，卡中显示负责人、验收条件和 Bot 提交的证据">
</picture>

<p><sub>演示任务「核对测试说明」已提交，等待人工验收。</sub></p>

</div>

## 快速开始

在 macOS 桌面终端或 Linux 终端里运行以下命令。支持 arm64 和 amd64，以当前用户身份安装。

```sh
sh -c 'installer=$(curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh) && exec sh -c "$installer"'
```

安装器验证发布者签名和归档的 SHA-256，将 `godbot` 放入 `~/.local/bin`，启动并检查后台服务。桌面安装完成后自动打开工作台。此后用同一浏览器访问 [127.0.0.1:3090](http://127.0.0.1:3090/)。如果当前终端还没有加载 PATH 设置，可以直接运行 `~/.local/bin/godbot`。

Linux 新安装默认用 Godbot 自己的后台进程，无需 systemd。主机重启后可运行 `godbot start` 重新启动它。

通过 SSH 安装时，按安装器提示从浏览器所在的电脑建立本地转发，再在 Godbot 宿主运行 `~/.local/bin/godbot open --print-url`，用浏览器打开一次性登录链接。需要只安装 CLI 时，在安装命令前加 `GODBOT_NO_SERVICE=1`。[安装与服务说明](docs/go-rewrite/update.md#install)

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

1. 打开 **工作看板 → 新建工作项**，创建「核对测试说明」，填写项目 README 所在位置。
2. 点 **派给 Bot**，设置验收条件「核对 README 和项目配置，指出测试命令及其出处。」Bot 在自己的工作文件夹中执行。它上报的进度和提交的证据会留在卡片里。
3. 卡片进入待验收后，查看 **证据**，或从卡片顶部打开 Bot 的执行会话。选择 **验收通过** 或 **退回修改**。每次交付及验收记录都保留在同一张卡里。[工作看板使用指南](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## 更多用法

- **用 Ego Browser 浏览网页**。当 Godbot 宿主能找到 `ego-browser` 时，Bot 私聊的 **网页浏览器** 默认选中 **Ego Browser**。点击 **打开执行环境** 后，Bot 可使用 Ego Browser 当前个人资料的登录状态。可在同一面板接管网页，也可选择隔离的服务器浏览器或已配置的容器。Bot 已保存的选择优先。
- **接手原生会话**。在 Claude Code、Codex 或 Antigravity 的聊天中打开 **原生 Agent**，使用同一会话的原生对话或终端，处理完再交还 Bot 聊天。[原生会话指南](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **运行长任务和定时任务**。用 `/goal` 给 Bot 一个完成条件，在会话里跟踪进度并按需暂停或继续。为会话安排定时任务，或用工作流按验收结果串联多个 Bot。[自动化](docs/user-guide.zh-CN.md#自动化) · [工作流](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **为 Bot 选择 Agent 路由**。在 Bot 详情选择固定 Agent 或按规则排序的 ACP 候选。已绑定的会话继续使用当前 Agent，只有任务提示尚未发出时才尝试下一候选。[路由、迁移与恢复](docs/user-guide.zh-CN.md#为-bot-选择-agent-路由)
- **为不同的 Bot 配置环境**。在 Bot 详情设置工作文件夹、模型、权限、技能和 MCP。受支持的 CLI 可以使用独立沙箱账号。[本地 Agent 与沙箱](docs/user-guide.zh-CN.md#本地-agent-与沙箱多账号)

## Android 与远程访问

点击 Web 左侧边栏底部的 **账户** 图标，打开 **中继账号**。创建用户名密码账号，或在支持的中继上选择 **使用 GitHub 登录**。其他宿主和 Android 设备登录同一中继的同一账号后，即可选择设备，继续聊天和使用它的工作看板。在 **中继账号 → 管理设备** 中可以重命名账号下的设备。Android 也支持处理审批和使用一次性二维码连接。[Android 使用指南](https://github.com/renjiegod/godbot-app#readme)

其他宿主上线后会自动出现在 **远程访问**，也可以通过邀请共享工作台。要在其他宿主上执行任务，可在 **远程访问 → 工作节点** 邀请并授权节点，再从看板卡片选择 **派给节点**。[远程工作台与工作节点指南](docs/go-rewrite/computer-cluster.md)

在目标设备开启 Computer Host 后，同账号设备即可在 **远程访问 → 终端与桌面** 选中它。目标设备所有者仍需批准远程会话并按系统提示授权。[Godbot Computer Host](computer-host/README.md)

## 更新

运行 `godbot upgrade` 手动升级。Godbot 会验证发布者签名和归档的 SHA-256，再替换可执行文件。用 `godbot --version` 查看已安装版本，或在 **设置 → 关于 Godbot** 选择自动更新方式。[更新说明](docs/go-rewrite/update.md#update)

## 从源码安装

使用 `go.mod` 指定的 Go 版本编译宿主，并在临时工作区运行。

```sh
go build -o ./godbot ./cmd/godbot
GODBOT_HOME="$(mktemp -d)" ./godbot serve --writable --listen 127.0.0.1:3091
```

## 文档与开发

- 浏览器与桌面接管、同事访问、Webhook、备份和故障排查。[Godbot 使用指南](docs/user-guide.zh-CN.md)
- 开发构建、本地测试和候选包验证。[开发与验证](docs/user-guide.zh-CN.md#开发与验证)
- 功能与测试覆盖。[功能对照](FEATURE_PARITY.md) · [验证记录](VERIFICATION.md)

## 许可证

Godbot 采用 MIT 许可证。第三方组件沿用各自的许可证。[MIT 许可证](LICENSE) · [第三方声明](THIRD_PARTY_NOTICES)
