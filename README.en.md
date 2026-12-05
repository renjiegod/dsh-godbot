<div align="center">

<img src="src/client/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>A local workbench for your coding agents.</strong></p>

<p>Use Claude Code, Codex, Antigravity, and Godbot’s built-in agent side by side. Chat with Bots one-on-one or in a group, assign work on the board, and review the evidence alongside the conversation that produced it.</p>

<p><strong><a href="#quick-start">Quick start</a></strong> · <a href="docs/user-guide.zh-CN.md">User guide (中文)</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">Releases</a> · <a href="README.md">简体中文</a></p>

<p><sub>macOS and Linux host · Web and Android clients</sub></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="Godbot work board with a task awaiting review and its assignee, acceptance criteria, and Bot evidence visible">
</picture>

<p><sub>A Bot submitted the demo task “Check the test instructions” for review.</sub></p>

</div>

## Quick start

Run this command in a macOS desktop terminal or a Linux terminal. It installs for the current user on arm64 or amd64.

```sh
sh -c 'installer=$(curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh) && exec sh -c "$installer"'
```

The installer verifies the publisher signature and archive checksum, installs `godbot` in `~/.local/bin`, and checks that the background service is ready. On a desktop it opens the workbench. Return to [127.0.0.1:3090](http://127.0.0.1:3090/) in the same browser. Use `~/.local/bin/godbot` in your current terminal if it has yet to load the PATH change.

Fresh Linux installs use Godbot's built-in background supervisor and work without systemd. After rebooting the host, run `godbot start` to start it again.

Over SSH, follow the printed tunnel command on the computer with your browser. Run `~/.local/bin/godbot open --print-url` on the Godbot host and open the one-time link through the tunnel. Prefix the install command with `GODBOT_NO_SERVICE=1` for a CLI-only install. [Installation and service options](docs/go-rewrite/update.md#install)

| Command | What it does |
| --- | --- |
| `godbot open` | Opens the workbench and signs in |
| `godbot start` | Starts the background service |
| `godbot status` | Shows the local service state |
| `godbot stop` | Stops the service |
| `godbot restart` | Restarts the installed service |
| `godbot upgrade` | Installs a newer verified release and restarts the running service |

### Send your first message

Choose a model at the top of the **GodBot** chat. If you need to set up a provider, open settings from the model picker. You can also create a Bot from the sidebar and choose its agent and working folder. For Claude Code, Codex, or Antigravity, install and sign in to the CLI under the same OS user that runs Godbot. [Sign in from Godbot (中文)](docs/user-guide.zh-CN.md#在页面中登录本机-cli)

Point the Bot at a project folder and ask “Which command runs this project’s tests? Cite the file where it’s defined.”

## From assignment to review

1. Open **Work board → New work item**. Name the card “Check the test instructions” and tell the Bot where to find the project README.
2. Choose **Assign to Bot** and set the acceptance criteria to “Compare the README with the project configuration. Cite the test command and where it’s defined.” The Bot works in its configured folder. Its progress updates and evidence appear on the card.
3. When the card is ready for review, read **Evidence** or open the Bot’s execution conversation from the top of the card. Select **Accept evidence** or **Request changes**. The same card keeps each submission and review. [Work board guide (中文)](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## More ways to work

- **Browse with Ego Browser.** When `ego-browser` is available on the Godbot host, **Web browser** in a Bot's private chat selects **Ego Browser** by default. Open the environment to let the Bot use the signed-in state of the current Ego Browser profile. Use the same panel to take over the page or select an isolated server browser or configured container. A Bot's saved choice takes precedence.
- **Route a Bot to ACP agents.** Choose a fixed agent or order ACP profiles by the source of a turn in Bot details. Conversations keep their bound agent. A new conversation can try the next eligible profile during setup, before it sends the task. [Routing, migration, and recovery (中文)](docs/user-guide.zh-CN.md#为-bot-选择-agent-路由)
- **Take over a native session.** Open **Native Agent** in a Claude Code, Codex, or Antigravity chat to use the native conversation or terminal, then hand the session back to Bot chat. [Native sessions (中文)](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **Run longer or recurring tasks.** Set a finish condition with `/goal` and follow, pause, or resume progress in the conversation. Schedule recurring work from a chat or use a workflow to connect Bots and branch on review outcomes. [Automation (中文)](docs/user-guide.zh-CN.md#自动化) · [Workflows (中文)](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **Configure each Bot’s environment.** Set its working folder, model, permissions, skills, and MCP in Bot Details. Supported CLIs can use separate sandbox accounts. [Local agents and sandboxes (中文)](docs/user-guide.zh-CN.md#本地-agent-与沙箱多账号)

## Android and Remote Access

Select the **Account** icon at the bottom of the Web sidebar to open **Relay account**. Create a password account, or select **Sign in with GitHub** when your relay offers it. Sign in to the same account and relay on your other hosts and Android devices. Choose a host to continue conversations and use its work board. Open **Relay account → Manage devices** to rename a device on your account. Android also supports QR pairing and responding to approvals. [Android setup](https://github.com/renjiegod/godbot-app#readme)

In **Remote Access**, your other hosts appear as soon as they connect. You can still share a workbench by invitation. To run tasks on other hosts, enroll workers in **Remote Access → Worker cluster**, then select **Dispatch to worker** on a board card. [Remote workbenches and cluster setup](docs/go-rewrite/computer-cluster.md)

To offer terminal or desktop sessions, enable Computer Host on the target. Your signed-in devices can select it under **Remote Access → Terminal & desktop**. The target owner approves session requests and grants the required OS permissions. [Godbot Computer Host](computer-host/README.md)

## Updates

Run `godbot upgrade` to upgrade manually. Godbot checks the publisher’s signature and the archive’s SHA-256 before replacing the executable. Run `godbot --version` to see the installed version or open **Settings → About Godbot** to choose an automatic update mode. [Update details](docs/go-rewrite/update.md#update)

## Build from source

Use the Go version listed in `go.mod` to build the host and run it with a temporary workspace.

```sh
go build -o ./godbot ./cmd/godbot
GODBOT_HOME="$(mktemp -d)" ./godbot serve --writable --listen 127.0.0.1:3091
```

## Docs and development

- Browser and desktop takeover, teammate access, webhooks, backups, and troubleshooting. [User guide (中文)](docs/user-guide.zh-CN.md)
- Development builds, local tests, and release candidate verification. [Build and test guide (中文)](docs/user-guide.zh-CN.md#开发与验证)
- Implementation and test coverage. [Feature coverage](FEATURE_PARITY.md) · [Verification records](VERIFICATION.md)

## License

Godbot is released under the MIT License. Third-party components carry their own licenses. [MIT License](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES)
