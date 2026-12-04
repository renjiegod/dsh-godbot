<div align="center">

<img src="src/host/assets/godbot-icon-936d999aa57c.svg" width="96" alt="">

<h1>Godbot</h1>

<p><strong>A local workbench for your coding agents.</strong></p>

<p>Godbot runs as a standalone Go service on macOS and Linux. Bring its built-in agent, Claude Code, Codex, and Antigravity into the same project. Chat with them, assign work, and review what they deliver from a browser or Android.</p>

<p><a href="#quick-start">Quick start</a> · <a href="#from-assignment-to-review">Work board</a> · <a href="https://github.com/renjiegod/godbot-app#readme">Android</a> · <a href="https://github.com/renjiegod/godbot/releases">Releases</a> · <a href="README.md">简体中文</a></p>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/workbench-dark.png">
  <img src="docs/screenshots/workbench-light.png" width="960" alt="The work board showing “Check the test instructions” awaiting review, with acceptance criteria, submitted evidence, and a button to open the Bot’s conversation">
</picture>

</div>

## Quick start

Run the installer on macOS or in a Linux session with systemd user services. Both platforms support arm64 and amd64.

```sh
curl -fsSL https://raw.githubusercontent.com/renjiegod/godbot/main/scripts/go-rewrite/install.sh | sh
```

The installer checks the archive’s SHA-256, installs the executable at `~/.local/bin/godbot`, and starts the background service. Open a new terminal and run `godbot status` to check it.

For your first sign-in, read the service log on the computer running Godbot and open the one-time link in your browser.

| Platform | Read the service log |
| --- | --- |
| macOS | `tail -n 50 ~/.godbot/logs/service.log` |
| Linux | `journalctl --user -u io.github.renjiegod.godbot.service -n 50` |

Godbot stores team data in `~/.godbot` by default. To return to your team, open [127.0.0.1:3090](http://127.0.0.1:3090/) in the same browser.

## From assignment to review

1. **Choose a Bot and a project.** Open **GodBot** in the sidebar and choose a model at the top of the chat. If the list is empty, open settings from the model picker to add a provider. You can also create a Bot backed by Claude Code, Codex, or Antigravity. Install and sign in to its CLI as the OS user running Godbot. Set the Bot’s working folder to your project. [Local CLI sign-in guide (中文)](docs/user-guide.zh-CN.md#在页面中登录本机-cli)
2. **Assign a task you can check.** Open **Work board → New work item**, name it “Check the test instructions,” and select **Assign to Bot**. Give the Bot an acceptance criterion such as “Compare the test command in the README with the project configuration. Cite the command and the file that defines it.”
3. **Review the evidence.** When the card is ready for review, read the Bot’s evidence. Open its conversation from the top of the card to see what it checked. Choose **Accept evidence** or **Request changes**. Further submissions stay on the same card. [Work board guide (中文)](docs/user-guide.zh-CN.md#在工作看板跟进任务)

## Working with a team

- **Conversations.** Follow one Bot in a direct chat or mention a teammate with `@` in a group. In a Claude Code, Codex, or Antigravity chat, open **Native Agent** to take over the same session. Hand it back when you finish. [Native sessions (中文)](docs/user-guide.zh-CN.md#接手-bot-的原生-agent)
- **Bot settings.** Choose each Bot’s working folder, permissions, skills, and MCP tools in Bot Details. To use multiple accounts for a supported CLI, assign Bots to separate sandbox accounts. [Per-Bot skills (中文)](docs/user-guide.zh-CN.md#为单个-bot-维护技能)
- **Goals and automation.** Use `/goal` to set a finish condition and follow, pause, or resume work in the conversation. Schedule recurring tasks or use a workflow to assign the next Bot after you accept the previous Bot’s work. [Workflow guide (中文)](docs/user-guide.zh-CN.md#可重复运行的多-bot-工作流)
- **Android.** In the Web workbench, open **Settings → Phone**, check the relay address, and enable phone access. Scan the one-time pairing code with the Android app to reply, handle approvals, and view the same board while the host runs your tasks. [Android pairing guide](https://github.com/renjiegod/godbot-app#install-and-pair)
- **Remote computers.** Pair under **Remote computers → Remote workbenches** to use another computer’s chats and board. To run tasks on other machines, invite and authorize workers under **Work board → Computer cluster**. Remote desktop and terminal access use a separate computer pairing. [Remote workbenches and cluster guide](https://github.com/renjiegod/godbot/blob/v1.1.15/docs/go-rewrite/computer-cluster.md) · [Desktop and terminal access from Android](https://github.com/renjiegod/godbot-app#remote-computers)

## Updates

Open **Settings → About Godbot** to see your version, check for updates, or choose an automatic update mode. You can also manage the service from a terminal.

| Command | What it does |
| --- | --- |
| `godbot --version` | Shows the installed version |
| `godbot status` | Shows the background service state |
| `godbot start` / `godbot stop` | Starts or stops the background service |
| `godbot restart` | Restarts the service |
| `godbot upgrade` | Verifies the publisher’s signature and archive SHA-256, installs the update, and restarts the service if it is running |

## Build from source

Check out the release tag you want to build and use the Go toolchain listed in its `go.mod`. This example builds `v1.1.15` and starts a development instance with a temporary workspace and an available port.

```sh
git clone --depth 1 --branch v1.1.15 https://github.com/renjiegod/godbot.git
cd godbot
go build -o ./godbot ./cmd/godbot
GODBOT_HOME="$(mktemp -d)" ./godbot serve --writable --listen 127.0.0.1:0 --no-open
```

Open the one-time link printed in the terminal. Press Ctrl+C to stop the development instance.

## License

Godbot is released under the MIT License. Third-party components carry their own licenses. [MIT License](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES)
