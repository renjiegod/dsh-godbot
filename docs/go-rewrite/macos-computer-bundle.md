# macOS Computer Host 同构建签名与验包

标准 macOS 命令行包使用 `io.github.renjiegod.godbot` 及其独立发布证书。图形包使用冻结的 `io.github.renjiegod.godbot.computerhost` 及相应证书。图形证书 pin 从 Ed25519 发布之外独立固定的 0.1.2 Apple 签名归档核对，原归档 SHA-256 为 `6cdd993cd4302963476780fd4b6e430b72ddef03f95a2470cff34b336c53adc0`。

## 制作及验证

1. 在干净发布树构建同一个 Darwin Go 程序。保留候选的版本、提交和内嵌 Web 资产，使用 `CGO_ENABLED=1 -tags godbot_mac_capture_native`，并通过 `-X main.graphicalBundleSignerSHA256=` 编入 `macos-graphical-signer.sha256` 的值。对 arm64、amd64 各构建一次。
2. 对每个目标用 `node scripts/go-rewrite/macos-computer-bundle.mjs stage --binary BUILT_GODBOT --output NEW_DIR --platform darwin-arm64`。新目录包含从同一构建复制的命令行与应用包可执行文件，以及记录签名前摘要的 `staging.json`。
3. 在获授权的签名流程中，以原 CLI 身份签 CLI 文件，以原图形身份签该应用包。将签好的 CLI 文件原样放入该目标的平台发布归档，并生成原有的发布校验表、签名和候选清单。代码签名步骤不在 staging 或 verify 命令里。
4. 对每个有已审计 encoder 的应用包运行 `node scripts/go-rewrite/macos-computer-bundle.mjs verify --bundle APP --candidate candidate.json --go-publisher-key PUB --platform darwin-arm64 --encoder ENCODER_DIR --encoder-sources SOURCE_ASSETS --output PROOF.json`。命令独立验 bundle 文件封装、签名标识和图形证书，复用发布归档签名和 CLI 证书验证。只对隔离副本移除各自的 Apple 签名，逐字节比较规范化后的程序。报告记录归档、清单、两个有签名可执行文件、规范化后的程序、应用包文件、版本、提交、Web 资产和 encoder 身份。

## Encoder 及对应源码

冻结 0.2.71 插件归档在 `package/computer-host/bundled-encoder/` 携带 FFmpeg 8.0.1、libvpx 1.17.0、构建说明、FFmpeg LGPL 2.1 许可证及 libvpx 的许可证和专利条款。`internal/computer/desktop-encoder-pins.json` 固定这六个文件的实际字节。源码 `ffmpeg-8.0.1.tar.xz` 和 `libvpx-v1.17.0.tar.gz` 是独立发布资产，用原有 `encoderSources` 校验摘要。当前可审计 encoder 只支持 `darwin-arm64`。Intel 应用可独立完成编译和 staging，完整 encoder 验证需要另行构建并固定 Intel 资产。

`macos-computer-bundle.mjs encoder --platform darwin-arm64 --encoder ENCODER_DIR --encoder-sources SOURCE_ASSETS` 可在签名前检查 encoder，校验器只读取文件、架构、代码签名和系统依赖。添加 `--service-plist FILE --install-root STORE` 可静态核对 LaunchAgent 将 `GODBOT_DESKTOP_FFMPEG` 绑定到原有 `bundled-encoder/<sha256>/ffmpeg` 路径，并核对安装文件摘要、权限及所属用户。静态结果须与隔离运行中的 LaunchAgent 和实际 encoder 进程另行对照。

## 离线安装准备

用 `macos-computer-bundle.mjs prepare-install --bundle APP --candidate candidate.json --go-publisher-key PUB --platform darwin-arm64 --encoder ENCODER_DIR --encoder-sources SOURCE_ASSETS --output NEW_INSTALL_DIR` 把同一验包过程核验过的字节写入新目录。父目录须已存在、由当前用户拥有，且无组与其他用户权限。命令拒绝复用既有目标。中断留下没有 `computer-install.json` 的目录时，重新选择新目录进行准备。

新目录保存原签名应用及原始 encoder 文件。最后生成的 `computer-install.json` 保存两份签名所属角色、归档与程序摘要、源文件摘要和实际绝对路径，并为将来的管理器提供 `ProgramArguments` 与 `GODBOT_DESKTOP_FFMPEG`。路径对应应用内的可执行文件和隔离的 `bundled-encoder/<sha256>/ffmpeg`，与调用终端的环境变量无关。归档、应用和 encoder 的校验先于任何安装写入。准备命令不生成可加载的 LaunchAgent 定义。未来管理器仍须核对已安装字节和签名，才能将这些字段纳入受管定义。

终端 LaunchAgent 使用 `computer serve --headless`。本机选窗由显式启动的 Cocoa 伴随应用处理。

## 候选图形归档

在已配置 [CLI 签名](./update.md#release-assets)的 macOS 发布机上，给 `package-host.sh` 提供 `GODBOT_MACOS_GRAPHICAL_SIGN_P12` 和 `GODBOT_MACOS_GRAPHICAL_SIGN_P12_PASSWORD_FILE`，分别指向包含固定 Apple 签名身份的加密 PKCS#12 文件和私有密码文件。同时设置 `GODBOT_MACOS_ENCODER_DIR` 和 `GODBOT_MACOS_ENCODER_SOURCES` 为已审计的编码器及源码目录绝对路径。脚本用 `rcodesign` 从同一份 Darwin ARM64 原生构建生成分别签名的 CLI 和应用包。CLI 的 Mach-O 最低系统版本维持 macOS 12.0，应用包需要 macOS 14.2。脚本从验签成功的四个平台归档生成 `candidate.json`。图形归档内带同候选验证记录、原签名应用、编码器和对应源码，文件名为 `godbot-computer-VERSION-darwin-arm64.tar.gz`，由独立的 `COMPUTER-SHA256SUMS` 和 `.sig` 验证。标准安装和更新继续读取各平台 CLI 归档及其校验表。

可在离线 macOS 运行以下命令核对已打包归档。准备命令另外将验过的内容写入指定的新私有目录，供 `godbot computer install --prepared-desktop DIR --check` 核对。

```sh
node scripts/go-rewrite/macos-computer-bundle.mjs verify-release --release-directory DIST --candidate DIST/candidate.json --go-publisher-key PUB --platform darwin-arm64
node scripts/go-rewrite/macos-computer-bundle.mjs prepare-install --release-directory DIST --candidate DIST/candidate.json --go-publisher-key PUB --platform darwin-arm64 --output NEW_INSTALL_DIR
```

## 由受管安装入口执行预检

本机所有者可运行 `godbot computer install --prepared-desktop NEW_INSTALL_DIR --check --relay URL [--home DIR] [--name NAME]`。Go 宿主从准备目录重验路径、同包 encoder、当前 CLI 和图形应用各自的 Apple 证书以及去除签名后的同构建字节。预检在隔离副本执行静态检查，输出计划中的绝对路径、受管宿主设置和图形启动字段。该命令无需 Node 或外网。

成功预检也会报告图形启用当前不可用。CLI 的 `--prepared-desktop` 只用于 `--check`。常规 `computer install --relay URL` 继续安装原有终端服务。

在可写宿主的本机启动环境提供绝对路径 `GODBOT_COMPUTER_PREPARED_DESKTOP` 后，浏览器所有者可在「远程访问 → 终端与桌面 → 本机」选择「开启远程访问」。宿主启动和状态查询只读配置。开启请求只指定中继，安装目录取自宿主启动环境。

Go 安装层核对版本与构建后，将同一批验过的字节一次发布到 `~/.local/share/godbot-computer`，提供 `current` 和 `desktop-current` 两份清单、encoder 和 `~/.local/bin/godbot-computer`。受管 LaunchAgent 使用该 launcher 启动终端服务，并把 encoder 设置为已验绝对路径。状态从受管记录和两份安装清单读回版本。正在使用的终端完成后，待停用请求删除 LaunchAgent。

升级时，先由所有者停用当前受管远程访问，并等在用终端结束。用新版本的同构建准备目录启动 Web 宿主后，再在「远程访问 → 终端与桌面 → 本机」开启远程访问。安装层核对原安装的归属、两份清单和所有文件，只允许同一电脑目录升级到更高版本。配对资料继续保存在原电脑目录中。升级期间运行的终端和受管图形请求会阻止替换。现有安装缺少归属记录时，仅支持原候选重试。新服务启动失败且已确认停止时，安装层会恢复上一个伴随包。签名权限连续性仍需正式包在 macOS 图形会话验证。

## 私密 Bot 的一次选窗

启用受管伴随应用后，在团队电脑设置开启电脑功能，并为一个私密 Bot 选择允许查看的电脑权限。由所有者直接在当前私聊发起请求，Bot 须使用支持图像输入的内置模型。所有者先在聊天中批准，随后在 Mac 的伴随应用内选择窗口并点「Allow Once」。一张 PNG 只进入同一工具调用的下一次模型请求。聊天只向所有者显示模型的文字答复，后续模型上下文不会带入该答复。停用电脑权限、切换私聊或变更模型网关会使待用许可失效。

## 发布及端到端门槛

冻结的 `BUNDLED-COMPUTER-HOST` 要求全新安装默认关闭入站、所有者在浏览器显式开启、未授权请求被拒绝、同版 core 和 desktop manifest、固定标识的已签名 macOS 应用包、从打包目录加载的 encoder、配对、真实 PTY、宿主重启保留配对与终端、停用删除 LaunchAgent。它不打开图形会话。

在隔离 Apple Silicon Mac 登录中，使用正式同候选双签包运行冻结用例。设置 GODBOT_RELAY_BIN 指向用例自己的本地中继二进制。伴随包目录须包含 COMPUTER-SHA256SUMS、对应签名和同版本归档。

    node scripts/e2e.mjs --host go --case BUNDLED-COMPUTER-HOST --strict --artifact DIST/candidate.json --go-publisher-key PUB --go-macos-companion DIST

同一参数可用于严格发布套件。驱动先核对发布归档和两个 Apple 签名身份，再将准备目录仅提供给冻结用例的目标宿主。省略伴随包参数时标记未运行，验证失败会记录环境失败。两种结果都不能算作发布通过。真实窗口批准、TCC 更新连续性及媒体另需实际环境证据。
