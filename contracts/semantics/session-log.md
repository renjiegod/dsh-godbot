# 会话日志写路径与投影（session-log）

引用约定与规范用语见 [README.md](README.md)。本文件在 P2 准备时补写，覆盖 Go 版自己写会话日志时要保证的规则：
事件编号、surface 标记、替换校验、模型视图与对话视图的投影、未知事件、被打断回合的补齐。用例为 test-cases.md 的 SEM-LOG-*。

dsh 是日志唯一写入者时，这些规则由 `@deepseek-ai/dsh-session` 保证；Godbot 只读日志。Go 版既读导入的 dsh 日志，又自己追加新事件，
两者 MUST 在同一套规则下可读。

## 1. 存放与行格式

- P1 已把 dsh v4 日志逐行导入主库 `session_events(session_id, seq, type, time, line)`，`line` 是事件原文
  （`internal/store/schema/0001_core.sql`；读取见 `internal/store/read.go` 的 `Events`，解码见 `internal/session/v4log`）。
- Go 写路径 MUST 写同样的行：`{"type","seq","time","data"}`，外加只在有值时出现的 `ignorable`、`sourceEventSeqs`、`surfaceOp`，按这个顺序
  （`dsh/dsh-session/src/index.ts:521-546`；`dsh/dsh-session-format-v1-to-v2/src/codec.ts:21-22`）。`sourceEventSeqs` 在行里是 dsh 的
  区间写法：严格递增时，连续三个以上的 seq 折成 `[start, end]`（`codec.ts:178-232`，读取时展开并校验）。字符串按 `JSON.stringify` 的方式写
  （不转义 `<`、`>`、`&`、U+2028、U+2029），所以同一事件 Go 写出的行与 dsh 写出的逐字节相同（seq、time 除外）。P1 的读路径（`chat`、`earlier`、`turn-process`、`chat-tool`）因此无需区分事件是导入的还是 Go 写的（SEM-LOG-008）。
- 来源标记（主库迁移 `0003_session_origin.sql`）：`sessions.origin` 为 `import`（导入器从 dsh 日志复制）或 `go`（Go 宿主新建）。
  `source_path`、`source_sha256` 只描述导入来源，`go` 会话为空；导入会话另记 `source_events`、`source_last_seq`，即导入写入的那一段，
  之后 Go 续写的事件排在它后面。`event_count`、`last_seq` 跟随实际日志。`go` 会话的 `reason` 为 `created`。`godbot migrate verify`
  只比对导入写入的部分：`go` 会话不参与来源比对，导入会话被续写后仍能通过校验，导入部分被改动仍会被发现。

## 2. 事件编号（SEM-LOG-001）

- `seq` 是该事件在日志中的下标：第一条为 0，之后每条加 1（`dsh/dsh-session/src/index.ts:868`）。`time` 是追加时刻（毫秒）。
- 导入的会话从最后一条的 seq + 1 继续。同一会话的追加串行化；一次批量追加要么全部写入要么都不写，失败不占号。
- 读取时 seq 倒退视为日志损坏（`internal/session/v4log/v4log.go:296`）。

## 3. surface 标记（SEM-LOG-002、003）

模型可见的消息只来自五类事件：`system/message`、`developer/message`、`user/message`、`assistant/message`、`tool/result`
（`dsh/dsh-session/src/surface.ts:50-56`）。

- 这五类 MUST 带 `surfaceOp`：`'append'`（加在 surface 末尾）或 `{op:'replace', startSeq, endSeq}`（替换一段）。
- 其他已知类型 MUST NOT 带 `surfaceOp` 或 `sourceEventSeqs`。不在已知类型表里、带 `ignorable:true` 的事件例外，其元数据原样保留（`surface.ts:302-330`）。
- 替换：对象恰好有 `op`、`startSeq`、`endSeq` 三个键；两个端点都早于本事件的 seq；`startSeq` 必须在当前 surface 里；
  `sourceEventSeqs` 若出现须非空、无重复、全部早于本事件，并且 MUST 包含被遮蔽的每个 surface 节点；`assistant/message`
  不能带 `sourceEventSeqs`（它的来源是自己内嵌的流）（`surface.ts:290-300`、`332-372`、`400-420`）。
- 压缩检查点就是一条带 replace 的 `user/message`（compaction.md §2）。

## 4. 两种投影（SEM-LOG-004、005）

- **模型视图**：按 surface 节点顺序取消息。`user/message` 的 data 本身就是消息；其余四类取 `data.message`。
  空内容的 system / developer / assistant 消息、`assistant/attempt`、回合与步骤边界、其他记录不产生消息（`surface.ts:110-140`）。
  替换后被遮蔽的区间只剩替换消息；**旧事件仍在日志中，只是视图变了**。`image/offload` 事件改写已有消息的图片为占位（它是唯一需要专门解释器的类型，`known-event-types.ts`）。
- **对话视图**：给人看的历史只用 `surfaceOp:'append'` 的事件；替换产生的副本只进模型视图（`surface.ts:80-93`）。
  所以压缩不会让用户看过的对话从界面上消失。

## 5. 未知事件（SEM-LOG-006）

dsh 的读路径遇到不在已知类型表（`dsh/dsh-session/src/known-event-types.ts`，63 种）里的事件：带 `ignorable:true` 则跳过，
不带则拒绝解释整个会话——它多半由更新的版本写入，静默跳过会重建出错误的会话。

Go 版 MUST 同样处理导入的日志。Go 版自己新增的事件类型（如果有）MUST 带 `ignorable:true` 写入，或先登记进 Go 的已知类型表。

## 6. 被打断回合的补齐（SEM-LOG-007）

打开会话时，若最后一个回合没有 `turn/end`，在同一批里追加（`dsh/dsh-agent-loop/src/index.ts:796-804`；`dsh/dsh-session/src/repair.ts:120-195`）：

1. 每个未答复的工具调用一条 `tool/result`（`isError:true`，`surfaceOp:'append'`）：已有 `tool/call` 的，错误码
   `TOOL_OUTCOME_UNKNOWN` 并带 `sourceEventSeqs:[callSeq]`；只出现在 `assistant/message` 里的，错误码 `TOOL_NOT_STARTED`。
   顺序同调用在对话里的顺序——供应商拒绝悬空的工具调用。
2. `step/end`（若该步未结束）。
3. `turn/end{reason:{kind:'interrupted'}}`。

补齐后的回合归一化为 `interrupted / host-interrupted`（turns.md §2.3），`restartInterrupted` 为真，交给重启恢复（turns.md §11、§13.4）。
冻结 JS 宿主停机时留下的会话在导入后同样可能缺 `turn/end`：dsh 是在下次打开会话时才补的。

## 7. 歧义与风险

1. **批量原子性**：dsh 的批量追加在同一次发布里提交；Go 版用一个数据库事务实现。批量里任一事件校验失败，整批都不写。
2. **导入会话的来源列**：已由 P2 第 1 步的迁移 `0003` 解决，见 §1 最后一条。
3. **`time` 的单调性**：dsh 不保证 `time` 单调（系统时钟可回拨）；读者只能按 seq 排序，Go 版不要依赖 `time` 排序。
4. **补齐事件的键顺序**：dsh 的崩溃补齐（`repair.ts`）构造的 `tool/result` 先放 `surfaceOp` 再放 `sourceEventSeqs`，经 v4 编码器原样写出；
   普通追加是先 `sourceEventSeqs` 后 `surfaceOp`。Go 版所有事件都按编码器的键顺序写（§1）。读者按 JSON 解析，读法不受影响。
5. **校验范围**：Go 版追加时执行 dsh 的 surface 规则、`validateSessionEventData` 与 v4 行准入里关于消息角色与来源、`tool/result`、
   `system/message`、废弃的 tool-result 包装块的检查；回放已提交的日志时只执行 dsh 回放时执行的检查，所以 dsh 接受的日志 Go 也能读。
   v4 迁移器的跨事件关系检查（`relationships.ts`）未搬过来：Go 写入的事件由 Go 代码按 dsh 的形状构造。
6. **附件**：文件逐字节存放，路径与 dsh 的 `attachments/v1` 相同（`files/file-objects`、`files/files/<2>/<sha256>/<名字>`）；图片
   校验类型、字节与像素上限后原样存放在 `files/objects`。dsh 存图前还会用 sharp 归一化（方向、去元数据、缩放、重新编码），Go 版
   暂不做；按模型尺寸生成请求用的图片由请求装配负责（P2.3）。
