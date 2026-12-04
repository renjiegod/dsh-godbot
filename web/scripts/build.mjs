import { createHash } from 'node:crypto'
import { copyFileSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { build } from 'esbuild'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const webDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(webDir, '..')
const outDir = path.join(repoRoot, 'internal', 'httpapi', 'web')
const webRequire = createRequire(path.join(webDir, 'package.json'))

const webIconSvgName = 'godbot-icon-936d999aa57c.svg'
const webIconPngName = 'godbot-icon-9a45db225bb5.png'

const aliasMap = new Map([
  ['@deepseek-ai/dsh-client-ui-primitives', path.join(webDir, 'src', 'shims', 'dsh-primitives.js')],
  ['react', webRequire.resolve('react')],
  ['react-dom', webRequire.resolve('react-dom')],
  ['react-dom/client', webRequire.resolve('react-dom/client')],
  ['marked', webRequire.resolve('marked')],
  ['@xterm/xterm', webRequire.resolve('@xterm/xterm')],
  ['@xterm/addon-fit', webRequire.resolve('@xterm/addon-fit')],
  ['@xterm/xterm/css/xterm.css', webRequire.resolve('@xterm/xterm/css/xterm.css')],
  ['deep-view/react', webRequire.resolve('deep-view/react')],
  ['deep-view/core', webRequire.resolve('deep-view/core')],
  ['qrcode-generator', webRequire.resolve('qrcode-generator')],
])

const pathOverrideMap = new Map([
  [path.join(repoRoot, 'src', 'host', 'web-icon.js'), path.join(webDir, 'src', 'shims', 'web-icon.js')],
  [path.join(repoRoot, 'src', 'host', 'web-index.js'), path.join(webDir, 'src', 'shims', 'web-index.js')],
  [path.join(repoRoot, 'package.json'), path.join(webDir, 'src', 'shims', 'host-pkg.js')],
])

function resolveStandalonePlugin() {
  return {
    name: 'godbot-standalone-resolve',
    setup(buildCtx) {
      buildCtx.onResolve({ filter: /.*/ }, (args) => {
        if (aliasMap.has(args.path)) {
          return { path: aliasMap.get(args.path) }
        }
        if (args.path.startsWith('.')) {
          const candidate = path.resolve(args.resolveDir, args.path)
          if (pathOverrideMap.has(candidate)) {
            return { path: pathOverrideMap.get(candidate) }
          }
        }
        return null
      })
    },
  }
}

export async function buildStandaloneWeb({ targetOutDir = outDir } = {}) {
  const assetsDir = path.join(targetOutDir, 'assets')
  rmSync(assetsDir, { recursive: true, force: true })
  mkdirSync(assetsDir, { recursive: true })

  await build({
    entryPoints: [path.join(webDir, 'src', 'main.js')],
    outfile: path.join(assetsDir, 'app.js'),
    bundle: true,
    format: 'esm',
    platform: 'browser',
    target: ['es2022'],
    minify: true,
    loader: { '.css': 'text' },
    define: {
      'process.env.NODE_ENV': '"production"',
    },
    plugins: [resolveStandalonePlugin()],
  })

  await build({
    entryPoints: [path.join(webDir, 'src', 'shell', 'shell.css')],
    outfile: path.join(assetsDir, 'app.css'),
    bundle: true,
    minify: true,
  })

  copyFileSync(
    path.join(repoRoot, 'src', 'host', 'assets', webIconSvgName),
    path.join(assetsDir, webIconSvgName),
  )
  copyFileSync(
    path.join(repoRoot, 'src', 'host', 'assets', webIconPngName),
    path.join(assetsDir, webIconPngName),
  )

  const html = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Godbot</title>
  <link rel="icon" type="image/svg+xml" href="./assets/${webIconSvgName}">
  <link rel="icon" type="image/png" href="./assets/${webIconPngName}">
  <link rel="stylesheet" href="./assets/app.css">
</head>
<body>
  <div id="root"></div>
  <script type="module" src="./assets/app.js"></script>
</body>
</html>
`
  writeFileSync(path.join(targetOutDir, 'index.html'), html, 'utf8')

  const files = [
    'index.html',
    'assets/app.js',
    'assets/app.css',
    `assets/${webIconSvgName}`,
    `assets/${webIconPngName}`,
  ]
  const manifest = files.map((rel) => {
    const bytes = readFileSync(path.join(targetOutDir, rel))
    const sha256 = createHash('sha256').update(bytes).digest('hex')
    return { path: rel, bytes: bytes.length, sha256 }
  })
  return { outDir: targetOutDir, files: manifest }
}

if (path.resolve(process.argv[1] || '') === fileURLToPath(import.meta.url)) {
  const result = await buildStandaloneWeb()
  for (const item of result.files) {
    console.log(`${item.path}\t${item.bytes}\t${item.sha256.slice(0, 12)}`)
  }
}
