# Remote workbenches and cluster workers

Use a remote workbench to operate another team's conversations and board. Use a worker to run selected tasks on another computer. Each direction of workbench access and each cluster worker requires its own invitation. All computers connect outward to the Godbot relay.

## Open another workbench

On the target computer, configure the relay in **Settings → Phone** and enable access. Open **Computers** and create a workbench invitation under **Access to this workbench**. On the controller, open **Computers**, choose **Pair another workbench**, paste the invitation and confirm the target identity.

Select **Open workbench** on a paired computer to read conversations, send messages, create board cards and post comments there. Use **Switch workbench** to choose another paired computer or **This computer** to return to your local workspace. Generate a second invitation on the other computer for reciprocal access. Remove an incoming peer on the target to revoke its access.

Open **Computers → Terminal & desktop** for an interactive terminal or a desktop on a target with graphical support. The independently paired Computer Host determines whether it can offer a terminal, desktop viewing or input.

## Run work across several computers

Choose a home computer for the board and keep its writable Godbot host running. In **Computers → Computer cluster → Workers**, enter your relay URL and create a worker invitation. On the worker, run the following command and paste the invitation at the prompt.

```sh
godbot cluster join --name build-linux
```

On the board's home computer, select the paired worker, enter the allowed capability names and save its grant. For an initial check, grant `system.info`. On the worker run `godbot cluster run`. On the coordinator, open **Dispatch** to select a capability and queue work. Use **Dispatch on computer** on a board card to preselect that card, or use the cluster panel to create a card with a title and acceptance criteria. **Any eligible worker** lets an available worker claim the job. Selecting a specific computer pins execution to that host.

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

The coordinator keeps the board, worker grants, attempts and receipts in its own workspace. Progress and the worker's result appear on the card. The board owner can follow attempts and download returned files in **Computer cluster → Jobs**. A profile can declare up to eight files and return up to 48 KiB of bytes in total. The worker also reports size and SHA-256 for larger declared files within its per-file limit. Compare the digest when collecting a larger file directly from the worker.

Closing the browser leaves the work running. After receiving authorization to start, a worker can finish its bounded local action during a transient outage, then replay its receipt when the relay is available. If a worker process dies during execution, check its workspace and any external effects before issuing another attempt. Cancelling an attempt or revoking a worker prevents the coordinator from accepting its late result. An offline worker learns of revocation when it reconnects.

To run the isolated three-computer smoke test, build the host and relay, then run `node scripts/go-rewrite/smoke-cluster.mjs /path/to/godbot /path/to/godbot-relay`. The test uses three temporary workspaces and its own loopback relay. Add `--browser` to verify the controls in Chromium on desktop and at a narrow width.
