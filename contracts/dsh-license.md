# dsh 许可核实（P0.5）

问题：Go 版能否移植 dsh 的内置工具描述、参数结构和系统提示词？

结论：**可以**，条件是保留 MIT 声明。

## 核实了什么

核实对象是基线 0.2.71 所依赖的 dsh **0.2.2-rc.5**（`package.json` 的 `godbot.verifiedDsh`），两处来源：

1. 本仓库 `npm ci` 装进 `node_modules/@deepseek-ai/` 的 33 个包（Godbot 直接依赖的部分）。
2. 本机全局安装的 `@deepseek-ai/dsh@0.2.2-rc.5`（`dsh` 命令）连同它 `node_modules/@deepseek-ai/` 下的 339 个包，
   Agent 循环、压缩、内置工具、审批、子代理都在这里。

逐个读了 `package.json` 的 `license` 字段和 `LICENSE` 文件首部（2026-12-01）：

| 范围 | 许可 | 版权行 |
| --- | --- | --- |
| `@deepseek-ai/dsh` 本体与 334 个 `@deepseek-ai/*` 包（327 个 `dsh-*`，加 `cordis`、`cosmokit` 等 7 个），包括 `dsh-system-prompt`、`dsh-agent-loop`、`dsh-agent-instructions`、`dsh-agent-preset`（含 `skills/dsh-doc`）、`dsh-compaction*`、`dsh-permission-presets`、`dsh-user-approval`、`dsh-subagent*`、`dsh-tool-bash`、`dsh-tool-fs`、`dsh-tool-fs-search`、`dsh-tool-str-replace-editor`、`dsh-tool-web`、`dsh-tool-todo`、`dsh-tool-ask-user`、`dsh-tool-subagent`、`dsh-tool-schedule`、`dsh-tool-goal`、`dsh-tools` | MIT | `Copyright (c) 2026 DeepSeek`；`dsh-hmr` 为 `Copyright (c) 2021-present Shigma` |
| `@deepseek-ai/libreoffice-kit*`（3 个） | MPL-2.0 | 带 `NOTICE` |
| `@deepseek-ai/node-addon-system*`（2 个） | BSD-3-Clause | — |
| 第三方依赖（AWS SDK、`@agentclientprotocol/sdk`、`@google/genai` 等 Apache-2.0；`sharp-libvips` LGPL-3.0） | 各自许可 | Go 版不移植 |

每个 dsh 包都随包发布 TypeScript 源码（`src/`），工具描述、参数 schema 和系统提示词的原文都在这些 MIT 包里，没有另附
限制性条款或单独的 NOTICE。

## 移植时要做的

- `THIRD_PARTY_NOTICES` 新增 dsh 一节：`Copyright (c) 2026 DeepSeek`，MIT 全文放 `licenses/dsh-MIT.txt`。
- 从 dsh 移植或改写的 Go 文件，文件头注明来源包和版本，例如 `Adapted from @deepseek-ai/dsh-tool-fs 0.2.2-rc.5 (MIT)`。
  工具描述、系统提示词这类文本资源也一样，在资源文件头或旁边的说明里注明。
- 不搬 `dsh-brand`、`dsh-client-ui-brand-official` 里的品牌素材，不在产品里用 DeepSeek 的名称或标识。MIT 不授予
  商标权。
- 不移植 `libreoffice-kit`（MPL-2.0 是文件级 copyleft，拷文件就要连同改动一起按 MPL 公开）和 `node-addon-system`
  （BSD-3 要求保留声明且不得用作者名背书）。Office 能力按计划由 `internal/office` 自写。
- DS Bot（Apache-2.0）和后续 LoopForge（MIT）的声明照计划另行保留，与本结论无关。

这份结论基于包内的许可文件，不构成法律意见；dsh 版本升级或改许可时需要重新核实。
