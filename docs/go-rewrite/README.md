# Go 宿主开发

JS 对齐基线是 `v0.2.71`，提交 `29dc3ddbf1635870fd5a426392dc11914bc5f73d`。Go 工程的入口是 `cmd/godbot`，命令装配在 `internal/app`。P0 的可执行文件支持 `--version` 和 `--help`。

```sh
go test -race ./...
go build -trimpath -ldflags="-X main.version=dev-local" -o /tmp/godbot-dev ./cmd/godbot
/tmp/godbot-dev --version
```

## 登记 JS 行为变化

`parity.json` 记录自基线以后合入的 JS 变更。每条记录填写契约、运行行为、数据格式的影响以及负责对齐的 Go 阶段和任务。对于无影响的字段填明原因。运行下面的命令列出提交、变更指纹和登记状态。

```sh
node scripts/go-rewrite/check-parity.mjs --list HEAD
node scripts/go-rewrite/check-parity.mjs
```

每一行的 `delta` 来自 JS 源码、客户端、打包配置、脚本、测试以及随包远程电脑的 Git 路径、模式和前后内容 ID。把它和 `contract`、`behavior`、`dataFormat`、`goTask` 放入 `changes`。同一提交补写台账时指纹保持稳定。工具也会检查合并冲突解决产生的新内容。压成一个提交的多项改动以压缩后提交的指纹登记。核验需完整 Git 历史和基线标签。

CI 在现有 JS 验证之外运行 Go 1.26 的 vet、staticcheck、race、govulncheck，并分别编译 macOS 和 Linux 的 amd64、arm64 目标。Go 工具链按 1.26 系列获取补丁更新。静态检查器和漏洞扫描器的版本固定在工作流中。

## macOS 签名身份

独立宿主的程序标识是 `io.github.renjiegod.godbot`。发版机在专用钥匙串里保存 20 年期自签名身份。仓库的 `macos-signer.sha256` 固定签名证书 DER 的 SHA-256。用以下命令检验候选程序的代码签名、程序标识和证书指纹。

```sh
sh scripts/go-rewrite/verify-macos-signature.sh /path/to/godbot
```
