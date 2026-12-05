# Remote workbenches and cluster workers

Use **Remote Access** to open another workbench, connect to a terminal or desktop, or dispatch tasks to workers. Each host connects outward to the Godbot relay.

## Connect devices on one account

Select the **Account** icon at the bottom of the Web sidebar and enter your relay address in **Relay account**. Create a username and password or select **Sign in with GitHub** when the relay offers it. Complete GitHub authorization in your browser, then return to Godbot. GitHub verifies your identity and the relay signs your device membership. Workbench and remote session traffic is encrypted between devices.

Use the same relay address and sign-in method on your other devices. Connected Godbot hosts appear in **Remote Access**. Choose **Open workbench** to read conversations, send messages, create board cards and post comments on a target. Use **Switch workbench** to choose another workbench or **This device** to return to your local workspace. Open **Relay account → Manage devices** to rename a device or remove it from your account.

To offer terminal or desktop access, enable Computer Host on the target. In **Remote Access → Terminal & desktop → This device** an Apple silicon Mac can enable remote access from its workbench. For a Linux or WSL target with a headless Computer Host, run the following from the same Linux user account as Godbot, using its workspace directory and relay.

```sh
godbot computer serve --headless --home "${GODBOT_HOME:-$HOME/.godbot}/computer-host" --relay wss://relay.example.org/v1/link
```

Open **Remote Access → Terminal & desktop** on a signed-in controller and select the target. Computer Host determines which terminal, desktop viewing, or input modes are available. The target owner approves requests when prompted. On a headless host, use `godbot computer sessions --home DIR` and `godbot computer approve --home DIR SESSION_ID`.

## Share by invitation

For manual workbench access, configure the target relay in **Settings → Phone** and enable access. On the target, open **Remote Access → Access to this workbench** and create an invitation. On the controller, open **Remote Access → Pair another workbench**, paste the invitation and confirm the target identity. Generate a second invitation for reciprocal access. Remove an incoming peer on the target to revoke its access.

Manual terminal and desktop invitations come from Computer Host. Open **Remote Access → Terminal & desktop** and use the add button to accept one.

## Run tasks on workers

Keep the board's writable Godbot host running. In **Remote Access → Worker cluster → Workers**, enter your relay URL and create a worker invitation. On the worker, run the following command and paste the invitation at the prompt.

```sh
godbot cluster join --name build-linux
```

On the board's host, select the paired worker, enter the allowed capability names and save its grant. For an initial check, grant `system.info`. On the worker run `godbot cluster run`. On the coordinator, open **Dispatch** to select a capability and queue work. Choose **Dispatch to worker** on a board card to preselect that card, or use the cluster panel to create a card with a title and acceptance criteria. **Any eligible worker** lets an available worker claim the job. Select a worker to run the job on that host.

Each worker runs one job at a time. For a build or test, the worker owner configures the executable, arguments, working directory and timeout in a local profiles file. The coordinator queues the capability name. Give a repository-specific capability its own name so multiple workers advertise it only when their checkouts are suitable. For reproducible builds, point the profile at a clean worktree for the intended commit.

```json
{
  "project.test": {
    "argv": ["/usr/local/go/bin/go", "test", "./..."],
    "workdir": "/work/project",
    "timeoutSeconds": 600,
    "gitSource": true
  },
  "project.report": {
    "argv": ["/work/project/scripts/report"],
    "workdir": "/work/project",
    "artifacts": ["reports/result.json"]
  }
}
```

Use absolute paths from the worker. Run `godbot cluster run --profiles /path/to/profiles.json` and grant the chosen names on the coordinator. A foreground worker stops when its process exits. To run it as part of the node's writable Godbot host, start that host with `godbot serve --writable --cluster-worker-profiles /path/to/profiles.json`. This form can also expose a local Bot profile such as `{"draft.review":{"botId":"LOCAL_BOT_ID","timeoutSeconds":600}}` for text work with that Bot's configured model. Both modes use the pairing in the same Godbot home. `godbot cluster status` displays that identity and enrollment.

## Results and interruption

The coordinator keeps the board, worker grants, attempts and receipts in its own workspace. Progress and the worker's result appear on the card. The board owner can follow attempts and download returned files in **Worker cluster → Jobs**. A profile can declare up to eight files and return up to 48 KiB of bytes in total. The worker also reports size and SHA-256 for larger declared files within its per-file limit. Compare the digest when collecting a larger file directly from the worker.

Closing the browser leaves the work running. After receiving authorization to start, a worker can finish its bounded local action during a transient outage, then replay its receipt when the relay is available. If a worker process dies during execution, check its workspace and any external effects before issuing another attempt. Cancelling an attempt or revoking a worker prevents the coordinator from accepting its late result. An offline worker learns of revocation when it reconnects.

To run the isolated three-computer smoke test, build the host and relay, then run `node scripts/go-rewrite/smoke-cluster.mjs /path/to/godbot /path/to/godbot-relay`. The test uses three temporary workspaces and its own loopback relay. Add `--browser` to verify the controls in Chromium on desktop and at a narrow width.

To verify account sign-in, account isolation, revocation, and the approved headless terminal, run `node scripts/go-rewrite/smoke-account.mjs /path/to/godbot /path/to/godbot-relay --browser`. Add `--companion` to exercise desktop approval and signaling with the JS Computer Host and a display fixture.
