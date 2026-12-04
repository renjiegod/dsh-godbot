# Agent reply lifecycle

The Go host owns reply status for every Agent route. Web and Android read the same per-session status in `work.replyWaits` and the same saved outcome in the chat timeline.

## Behavior

- Start monitoring when the host opens a reply, including the first reply and later replies after a tool result. Preserve one session and turn identity through streaming, retries, and completion.
- Use text, reasoning, and tool activity to update the progress clock. Treat keepalives and accounting as connection metadata. Use retry notifications for the recovery status. Give a new response phase its own progress clock.
- After two minutes without reply progress, show “The reply is taking longer than usual.” A reported retry immediately shows “Retrying the reply…” through backoff and the next attempt. Clear the notice when progress resumes, the step finishes, or the turn ends. Reloading the chat gets the current notice from the host.
- Keep tool, approval, and question states available during a wait. Suspend the native idle cutoff while a tool is running or approval is pending. Resume the cutoff when that operation settles.
- Use the host's turn outcome for success, cancellation, interruption, and failure. A timeout saves a failed outcome with code `TIMEOUT`. Finish it once, even when the Agent replies to the host's cancellation. Leave completed tool receipts and saved messages available.
- Preserve the configured retry and failover policies and the user's Stop action. A status notice updates the view. For a disconnected remote run, retain the run ID and mark the remote result as unknown.

## Route requirements

| Route | Progress and retry source | Deadline and outcome |
| --- | --- | --- |
| Codex CLI | App-server text, reasoning, tools, and `error` with `willRetry` | Native inactivity cutoff of ten minutes. `turn/completed` or process exit normally settles the turn. |
| Claude Code | Streamed output, tool receipts, and `system/api_retry` or `model_refusal_fallback` when the CLI reports them | Same native cutoff. The result or process exit normally settles the turn. [Claude Agent SDK types](https://code.claude.com/docs/en/agent-sdk/typescript) |
| ACP, including Antigravity and custom Agents | Session output and tool updates. Use the shared waiting notice when the Agent provides no structured retry state. | Same native cutoff. The prompt result or process exit normally settles the turn. [ACP tool calls](https://agentclientprotocol.com/protocol/v1/tool-calls) |
| API models, including Chat Completions, Responses, Messages, and DeepSeek | Model content and tool call deltas. Godbot reads the provider's configured `retryPolicy` and reports the retries it schedules. | Default per-attempt no-progress cutoff of five minutes. With a retry policy configured, the turn can make additional attempts. |
| Remote AG-UI | Streamed output. Use the shared waiting notice when the remote service provides no recognized retry state. | The host waits up to three minutes for the run. On timeout, the host records the outcome of its own wait and retains the remote run receipt. |

For a new Agent integration, verify a normal reply, silence before a reply, silence after tool completion, recovery after reported retries, and a saved failure after the cutoff. Cover cancellation, a slow running tool, pending approval, and late completion. Check that Web and Android show the current status for the correct chat, clear it on progress, and show the saved outcome after reload. An older client can continue to use the existing running state and turn outcome when it has no reply notices.
