<div align="center">

<img src="src/host/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>A local workbench for your coding agents.</strong></p>

<p>Use Claude Code, Codex, Antigravity, and DSH agents side by side. Chat with Bots one-on-one or in a group, assign work on the board, and review the evidence alongside the conversation that produced it.</p>

<p><strong><a href="#quick-start">Quick start</a></strong> · <a href="docs/user-guide.zh-CN.md">User guide (中文)</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">Releases</a> · <a href="README.md">简体中文</a></p>

<p><sub>macOS and Linux hosts · Web and Android clients</sub></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="Godbot work board with a task awaiting review and its assignee, acceptance criteria, and Bot evidence visible">
</picture>

<p><sub>A Bot submitted the demo task “Check the test instructions” for review.</sub></p>

</div>

## Quick start

### Standalone Go host

Run the installer on macOS or in a Linux session with systemd user services.

```sh
curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh | sh
```

Open a new terminal and run `godbot start`. The workbench listens at [127.0.0.1:3090](http://127.0.0.1:3090/) by default. For your first sign-in, open the one-time link in the service log.

### Legacy DSH plugin

#### 1. Set up DSH

Use macOS or Linux with Node.js 24.9 or later and npm. Install the verified DSH and pnpm versions below, or skip ahead if you already have compatible versions.

```sh
npm install -g @deepseek-ai/dsh@0.2.2-rc.5 pnpm@11.1.2
```

#### 2. Install Godbot and open the workbench

Download `dsh-godbot-X.Y.Z.tgz` and its matching `dsh-godbot-X.Y.Z.tgz.sha256` to the same directory. Replace `X.Y.Z` in the commands with the version you downloaded. [Download DSH plugin v0.2.71](https://github.com/renjiegod/godbot/releases/tag/v0.2.71)

Check the archive from the download directory. Run `shasum -a 256 -c dsh-godbot-X.Y.Z.tgz.sha256` on macOS or `sha256sum -c dsh-godbot-X.Y.Z.tgz.sha256` on Linux. Once the checksum passes, install the plugin and start DSH Web.

```sh
dsh plugin --profile web add --save-exact "$PWD/dsh-godbot-X.Y.Z.tgz" && dsh web
```

Open the sign-in link printed by DSH and select **Godbot** in the sidebar. On a headless host, use `dsh web --no-open`. [Installation troubleshooting (中文)](docs/user-guide.zh-CN.md#安装后提示-dsh-依赖有两份)

#### 3. Send your first message

Choose a model at the top of the **GodBot** chat. If you need to set up a provider, open settings from the model picker. You can also create a Bot from the sidebar and choose its agent and working folder. For Claude Code, Codex, or Antigravity, install and sign in to the CLI under the same OS user that runs DSH. [Sign in from Godbot (中文)](docs/user-guide.zh-CN.md#在页面中登录本机-cli)

Point the Bot at a project folder and ask “Which command runs this project’s tests? Cite the file where it’s defined.”

## From assignment to review

1. Open **Work board → New work item**. Name the card “Check the test instructions” and tell the Bot where to find the project README.
2. Choose **Assign to Bot** and set the acceptance criteria to “Compare the README with the project configuration. Cite the test command and where it’s defined.” The Bot works in its configured folder. Its progress updates and evidence appear on the card.
3. When the card is ready for review, read **Evidence** or open the Bot’s execution conversation from the top of the card. Select **Accept evidence** or **Request changes**. The same card keeps each submission and review. [Work board guide (中文)](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## More ways to work

- **Take over a native session.** Open **Native Agent** in a Claude Code, Codex, or Antigravity chat to use the native conversation or terminal, then hand the session back to Bot chat. [Native sessions (中文)](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **Run longer or recurring tasks.** Set a finish condition with `/goal` and follow, pause, or resume progress in the conversation. Schedule recurring work from a chat or use a workflow to connect Bots and branch on review outcomes. [Automation (中文)](docs/user-guide.zh-CN.md#自动化) · [Workflows (中文)](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **Configure each Bot’s environment.** Set its working folder, model, permissions, skills, and MCP in Bot Details. Supported CLIs can use separate sandbox accounts. [Local agents and sandboxes (中文)](docs/user-guide.zh-CN.md#本地-agent-与沙箱多账号)

## Android and remote computers

In Web, open **Settings → Phone**, enter the Godbot Server relay URL, and enable phone access. Scan the one-time code in the Android app to continue conversations, answer approvals, and open the same work board. Bots keep running on the DSH host. [Android pairing guide](https://github.com/renjiegod/godbot-app#readme)

To reach your desktop or terminal remotely, enable **Remote computers → This computer** on an Apple silicon Mac or install Godbot Computer Host on a Linux target. Computer access uses its own pairing flow. [Godbot Computer Host](computer-host/README.md)

## Updates

Use **Settings → About Godbot** to check your version and choose an update mode. For `.tgz` installations, Godbot verifies the GitHub download’s SHA-256 and DSH compatibility before applying an update. [Update settings and manual updates (中文)](docs/user-guide.zh-CN.md#更新)

## Build from source

For development, the install script builds and installs Godbot into DSH from your checkout.

```sh
git clone https://github.com/renjiegod/godbot.git
cd godbot
npm ci
node scripts/install-local.mjs web
dsh web
```

## Docs and development

- Browser and desktop takeover, teammate access, webhooks, backups, and troubleshooting. [User guide (中文)](docs/user-guide.zh-CN.md)
- Development builds, local tests, and release candidate verification. [Build and test guide (中文)](docs/user-guide.zh-CN.md#开发与验证)
- Implementation and test coverage. [Feature coverage](FEATURE_PARITY.md) · [Verification records](VERIFICATION.md)

## License

Godbot is released under the MIT License. Third-party components carry their own licenses. [MIT License](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES)
