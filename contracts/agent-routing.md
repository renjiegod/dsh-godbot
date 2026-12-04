# Go 宿主的 ACP Agent 路由

写入版 Go 宿主在 `hello.capabilities` 中发布 `agent-routing`。此能力代替 `bot-failover`。旧宿主仍可按其原有能力提供旧故障转移设置。工作台配对授权不包含路由设置。

Web 和配对 Android 使用现有团队通道。客户端向 `state` 发送 `agentRouting: true`，连同已有的 revision、liveKey 和 modelsKey 游标。回复包含如下字段。

| 字段 | 内容 |
| --- | --- |
| `agentRoutingAvailable` | 完整快照中的主机支持标记，独立于 `readOnly` |
| `bots[].agentRouting` | 已生效配置。缺失表示 Fixed，编辑使用修订号 0 |
| `bots[].agentRoutingDraft` | 可选迁移草稿，形状与生效配置相同，保存前由用户核对 |
| `bots[].agentRoutingMigration` | 可选迁移提示代码。现有代码为 `unqualified-candidates`、`backup-bots`、`trigger-policy`、`quota-backup` |
| `models[].agentRoutingEligible` | 宿主注册的 ACP 模型标记。实际可用性由宿主按 Bot 及会话环境判定 |
| `agentRoutes` | 以宿主 session ID 为键的当前绑定；随 liveKey 更新，不含 ACP 会话 ID、命令、凭据或提示内容 |

`chat` 请求传入同一 opt-in 字段后，响应包含 `agentRoute`。该字段使用响应中的 `sessionId`，未绑定时返回 null。路由有 `profileId`、`name`、`model`、`status`、`generation`，以及可选的 `reason`、`pinnedProfileId`、`attempted`。候选记录公开 `profileId`、`name`、`status` 和可选 `reason`。会话状态为 `ready`、`running`、`completed`、`needs-recovery`、`blocked`。

`update-bot` 接收 `{id, agentRouting}`。配置包含 `mode`（`fixed` 或 `auto`）、`revision`、`profiles`、`rules` 和 `defaultCandidates`。配置修订冲突时重新读取宿主，用户可重新应用编辑。

- `profiles` 每项有 `id`、`name`、`model` 与可选的 `effort`。`model` 使用目录中的完整模型引用。
- `rules` 每项有 `source` 和按顺序排列的 `candidates`。来源可为 `chat`、`inbox`、`group`、`goal`、`automation` 或 `work`。选择候选时使用首条匹配规则或默认候选。
- Auto 的 `defaultCandidates` 至少有一个配置 ID。每个候选列表中的 ID 必须唯一并且在配置中存在。

`set-agent-route` 接收 `{id, sessionId, profileId}`。`id` 是 Bot ID，`sessionId` 是可写的当前会话头，`profileId` 为空字符串时重新按规则选取。此操作需要工作区所有者权限和闲置会话，会开启新的 Agent 会话并保留 Godbot 聊天历史。用户可在需要恢复的会话中显式选择这一操作。

旧 `failoverHistory` 仍可显示已有记录和目标会话链接。宿主在确认任务提示尚未发给 Agent 时可选择下一候选；投递结果不明确的回合保留恢复状态。
