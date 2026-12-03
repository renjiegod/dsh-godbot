<div align="center">

<img src="src/host/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>在自己的电脑上运行 AI 编程团队。</strong></p>

<p>在同一个工作台使用 Claude Code、Codex、Antigravity 和 DSH Agent。用私聊或群聊沟通，在工作看板派工，验收时从卡片打开 Bot 的执行会话和交付证据。</p>

<p><strong><a href="#快速开始">快速开始</a></strong> · <a href="docs/user-guide.zh-CN.md">使用指南</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">发布版本</a> · <a href="README.en.md">English</a></p>

<p><sub>macOS 和 Linux 宿主 · Web 与 Android 客户端</sub></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="Godbot 工作看板和一张待验收的任务卡，卡中显示负责人、验收条件和 Bot 提交的证据">
</picture>

<p><sub>演示任务「核对测试说明」已提交，等待人工验收。</sub></p>

</div>

## 快速开始

### 独立 Go 宿主

在 macOS 或支持 systemd 用户服务的 Linux 会话里运行安装命令。

```sh
curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh | sh
```

打开新终端，运行 `godbot start`。工作台默认监听 [127.0.0.1:3090](http://127.0.0.1:3090/)，首次登录使用服务日志中的一次性链接。

### 旧版 DSH 插件

#### 1. 准备 DSH

在 macOS 或 Linux 上准备 Node.js 24.9 或以上版本和 npm。下面的命令安装已验证的 DSH 和 pnpm 版本。已有兼容的 DSH 和 pnpm 可以跳到下一步。

```sh
npm install -g @deepseek-ai/dsh@0.2.2-rc.5 pnpm@11.1.2
```

#### 2. 安装 Godbot 并打开工作台

下载同一版本的 `dsh-godbot-X.Y.Z.tgz` 和 `dsh-godbot-X.Y.Z.tgz.sha256`，放在同一个目录。以下命令中的 `X.Y.Z` 换成下载的版本号。[下载 DSH 插件 v0.2.71](https://github.com/renjiegod/godbot/releases/tag/v0.2.71)

在下载目录校验安装包。macOS 用 `shasum -a 256 -c dsh-godbot-X.Y.Z.tgz.sha256`，Linux 用 `sha256sum -c dsh-godbot-X.Y.Z.tgz.sha256`。校验通过后安装并启动 DSH Web。

```sh
dsh plugin --profile web add --save-exact "$PWD/dsh-godbot-X.Y.Z.tgz" && dsh web
```

打开 DSH 打印的登录链接，在侧栏选择 **Godbot**。无桌面的宿主可运行 `dsh web --no-open`。[安装故障排查](docs/user-guide.zh-CN.md#安装后提示-dsh-依赖有两份)

#### 3. 发第一条消息

在 **GodBot** 的聊天顶部选择模型。还没有可用模型时，从模型选择器打开设置，添加模型供应商。也可以从侧栏创建 Bot，并选择 Agent 和工作文件夹。使用 Claude Code、Codex 或 Antigravity 时，在运行 DSH 的同一系统账号下安装并登录对应的 CLI。[在 Godbot 中登录 CLI](docs/user-guide.zh-CN.md#在页面中登录本机-cli)

把 Bot 的工作文件夹指向一个项目，试着问「这个项目用什么命令跑测试？请指出定义该命令的文件。」

## 从派工到验收

1. 打开 **工作看板 → 新建工作项**，创建「核对测试说明」，填写项目 README 所在位置。
2. 点 **派给 Bot**，设置验收条件「核对 README 和项目配置，指出测试命令及其出处。」Bot 在自己的工作文件夹中执行。它上报的进度和提交的证据会留在卡片里。
3. 卡片进入待验收后，查看 **证据**，或从卡片顶部打开 Bot 的执行会话。选择 **验收通过** 或 **退回修改**。每次交付及验收记录都保留在同一张卡里。[工作看板使用指南](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## 更多用法

- **接手原生会话**。在 Claude Code、Codex 或 Antigravity 的聊天中打开 **原生 Agent**，使用同一会话的原生对话或终端，处理完再交还 Bot 聊天。[原生会话指南](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **运行长任务和定时任务**。用 `/goal` 给 Bot 一个完成条件，在会话里跟踪进度并按需暂停或继续。为会话安排定时任务，或用工作流按验收结果串联多个 Bot。[自动化](docs/user-guide.zh-CN.md#自动化) · [工作流](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **为不同的 Bot 配置环境**。在 Bot 详情设置工作文件夹、模型、权限、技能和 MCP。受支持的 CLI 可以使用独立沙箱账号。[本地 Agent 与沙箱](docs/user-guide.zh-CN.md#本地-agent-与沙箱多账号)

## Android 与远程电脑

在 Web 的 **设置 → 手机** 输入 Godbot Server 的中继地址并开启手机访问。用 Android App 扫描一次性配对码，即可继续聊天、处理审批和查看同一张工作看板。Bot 继续在原 DSH 宿主上运行。[Android 配对指南](https://github.com/renjiegod/godbot-app#readme)

要远程打开自己的桌面或终端，在 Apple 芯片 Mac 的 **远程电脑 → 本机** 开启访问，或者在目标 Linux 机器安装 Godbot Computer Host。电脑访问有单独的配对流程。[Godbot Computer Host](computer-host/README.md)

## 更新

在 **设置 → 关于 Godbot** 查看版本、检查更新和选择更新方式。对以 `.tgz` 安装的版本，Godbot 会在更新前校验 GitHub 安装包的 SHA-256 和 DSH 兼容性。[更新设置与手动更新](docs/user-guide.zh-CN.md#更新)

## 从源码安装

开发或调试时，可以用安装脚本从当前源码构建并安装到 DSH。

```sh
git clone https://github.com/renjiegod/godbot.git
cd godbot
npm ci
node scripts/install-local.mjs web
dsh web
```

## 文档与开发

- 浏览器与桌面接管、同事访问、Webhook、备份和故障排查。[Godbot 使用指南](docs/user-guide.zh-CN.md)
- 开发构建、本地测试和候选包验证。[开发与验证](docs/user-guide.zh-CN.md#开发与验证)
- 功能与测试覆盖。[功能对照](FEATURE_PARITY.md) · [验证记录](VERIFICATION.md)

## 许可证

Godbot 采用 MIT 许可证。第三方组件沿用各自的许可证。[MIT 许可证](LICENSE) · [第三方声明](THIRD_PARTY_NOTICES)
