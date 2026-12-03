import { createHash } from 'node:crypto'
import { copyFileSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { build } from 'esbuild'
import manifest from '../package.json' with { type: 'json' }
import { webIconFile, webIconPngFile } from '../../src/client/assets/icons.js'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const webDir = path.resolve(__dirname, '..')
const repoRoot = path.resolve(webDir, '..')
const outDir = path.join(repoRoot, 'internal', 'httpapi', 'web')

// Resolving aliases starts at absWorkingDir, even for imports in the shared client.
const webPackages = Object.fromEntries(Object.keys(manifest.dependencies).map(name => [name, name]))

export async function buildStandaloneWeb({ targetOutDir = outDir } = {}) {
  const assetsDir = path.join(targetOutDir, 'assets')
  const browser = await build({
    absWorkingDir: webDir,
    entryPoints: [path.join(webDir, 'src', 'main.js')],
    outfile: path.join(assetsDir, 'app.js'),
    alias: webPackages,
    bundle: true,
    conditions: ['godbot-standalone'],
    format: 'esm',
    platform: 'browser',
    target: ['es2022'],
    metafile: true,
    minify: true,
    write: false,
    loader: { '.css': 'text' },
    define: {
      'process.env.NODE_ENV': '"production"',
    },
  })
  const legacy = Object.keys(browser.metafile.inputs).filter(file =>
    file.startsWith('../src/host/') || file.startsWith('../node_modules/') ||
    file.includes('/@deepseek-ai/') || file === '../package.json')
  if (legacy.length) throw new Error(`Standalone Web includes legacy DSH inputs: ${legacy.join(', ')}`)

  const styles = await build({
    entryPoints: [path.join(webDir, 'src', 'shell', 'shell.css')],
    outfile: path.join(assetsDir, 'app.css'),
    bundle: true,
    minify: true,
    write: false,
  })

  rmSync(assetsDir, { recursive: true, force: true })
  mkdirSync(assetsDir, { recursive: true })
  for (const output of [...browser.outputFiles, ...styles.outputFiles]) {
    writeFileSync(output.path, output.contents)
  }
  const iconFiles = [webIconFile, webIconPngFile]
  for (const file of iconFiles) {
    copyFileSync(path.join(repoRoot, 'src', 'client', 'assets', file), path.join(assetsDir, file))
  }

  const html = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Godbot</title>
  <link rel="icon" type="image/svg+xml" href="./assets/${webIconFile}">
  <link rel="icon" type="image/png" href="./assets/${webIconPngFile}">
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
    ...iconFiles.map(file => `assets/${file}`),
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
