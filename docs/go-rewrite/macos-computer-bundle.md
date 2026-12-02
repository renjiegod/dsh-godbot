# macOS Computer Host 同构建签名与验包

标准 macOS 命令行包使用 `io.github.renjiegod.godbot` 及其独立发布证书。图形包使用冻结的 `io.github.renjiegod.godbot.computerhost` 及相应证书。图形证书 pin 从 Ed25519 发布之外独立固定的 0.1.2 Apple 签名归档核对，原归档 SHA-256 为 `6cdd993cd4302963476780fd4b6e430b72ddef03f95a2470cff34b336c53adc0`。

## 制作及验证

1. 在干净发布树构建同一个 Darwin Go 程序。保留候选的版本、提交和内嵌 Web 资产，使用 `CGO_ENABLED=1 -tags godbot_mac_capture_native`，并通过 `-X main.graphicalBundleSignerSHA256=` 编入 `macos-graphical-signer.sha256` 的值。对 arm64、amd64 各构建一次。
2. 对每个目标用 `node scripts/go-rewrite/macos-computer-bundle.mjs stage --binary BUILT_GODBOT --output NEW_DIR --platform darwin-arm64`。新目录包含从同一构建复制的命令行与应用包可执行文件，以及记录签名前摘要的 `staging.json`。
3. 在获授权的签名流程中，以原 CLI 身份签 CLI 文件，以原图形身份签该应用包。将签好的 CLI 文件原样放入该目标的平台发布归档，并生成原有的发布校验表、签名和候选清单。代码签名步骤不在 staging 或 verify 命令里。
4. 对每个有已审计 encoder 的应用包运行 `node scripts/go-rewrite/macos-computer-bundle.mjs verify --bundle APP --candidate candidate.json --go-publisher-key PUB --platform darwin-arm64 --encoder ENCODER_DIR --encoder-sources SOURCE_ASSETS --output PROOF.json`。命令独立验 bundle 文件封装、签名标识和图形证书，复用发布归档签名和 CLI 证书验证。只对隔离副本移除各自的 Apple 签名，逐字节比较规范化后的程序。报告记录归档、清单、两个有签名可执行文件、规范化后的程序、应用包文件、版本、提交、Web 资产和 encoder 身份。

## Encoder 及对应源码

冻结 0.2.71 插件归档在 `package/computer-host/bundled-encoder/` 携带 FFmpeg 8.0.1、libvpx 1.17.0、构建说明、FFmpeg LGPL 2.1 许可证及 libvpx 的许可证和专利条款。`macos-computer-encoder.json` 固定这六个文件的实际字节。源码 `ffmpeg-8.0.1.tar.xz` 和 `libvpx-v1.17.0.tar.gz` 是独立发布资产，用原有 `encoderSources` 校验摘要。当前可审计 encoder 只支持 `darwin-arm64`。Intel 应用可独立完成编译和 staging，完整 encoder 验证需要另行构建并固定 Intel 资产。

`macos-computer-bundle.mjs encoder --platform darwin-arm64 --encoder ENCODER_DIR --encoder-sources SOURCE_ASSETS` 可在签名前检查 encoder，校验器只读取文件、架构、代码签名和系统依赖。添加 `--service-plist FILE --install-root STORE` 可静态核对 LaunchAgent 将 `GODBOT_DESKTOP_FFMPEG` 绑定到原有 `bundled-encoder/<sha256>/ffmpeg` 路径，并核对安装文件摘要、权限及所属用户。静态结果须与隔离运行中的 LaunchAgent 和实际 encoder 进程另行对照。

## 发布及端到端门槛

冻结的 `BUNDLED-COMPUTER-HOST` 要求全新安装默认关闭入站、所有者在浏览器显式开启、未授权请求被拒绝、同版 core 和 desktop manifest、固定标识的已签名 macOS 应用包、从打包目录加载的 encoder、配对、真实 PTY、宿主重启保留配对与终端、停用删除 LaunchAgent。它不打开图形会话。

合入时先将同一分支的 Darwin 原生模式与验包脚本合并。发布归档构建流程需要接入已签的 CLI 文件，独立托管与候选匹配的签名应用包、encoder 和可验证清单。宿主的本机开启流程须安装这些已验证构件，保留独立 LaunchAgent 和终端。之后才能在隔离账户上跑原冻结用例。正式签名、真实窗口批准、TCC 更新连续性及媒体位于另外的真实环境验收。
