// The shared client in ../src/client imports React and the DSH primitives by bare
// name; the Web shell's build (scripts/build.mjs) points those at web/node_modules and
// the shims. Tests that render the shell's components resolve them the same way.
import { createRequire, registerHooks } from 'node:module'
import path from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const webDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..')
const repoRoot = path.resolve(webDir, '..')
const webRequire = createRequire(path.join(webDir, 'package.json'))
const shims = new Map([
  ['@deepseek-ai/dsh-client-ui-primitives', path.join(webDir, 'src', 'shims', 'dsh-primitives.js')],
])
const overrides = new Map([
  [path.join(repoRoot, 'src', 'host', 'web-icon.js'), path.join(webDir, 'src', 'shims', 'web-icon.js')],
  [path.join(repoRoot, 'src', 'host', 'web-index.js'), path.join(webDir, 'src', 'shims', 'web-index.js')],
  [path.join(repoRoot, 'package.json'), path.join(webDir, 'src', 'shims', 'host-pkg.js')],
])
const packages = ['react', 'react-dom', 'marked', '@xterm/xterm', '@xterm/addon-fit', 'deep-view', 'qrcode-generator']

// Like esbuild, a package's ES module build wins over its CommonJS main.
function packageEntry(specifier) {
  if (specifier.endsWith('.css')) return pathToFileURL(path.join(webDir, 'node_modules', specifier)).href
  if (packages.includes(specifier)) {
    const manifest = webRequire(`${specifier}/package.json`)
    if (typeof manifest.module === 'string') return pathToFileURL(path.join(webDir, 'node_modules', specifier, manifest.module)).href
  }
  return pathToFileURL(webRequire.resolve(specifier)).href
}

registerHooks({
  resolve(specifier, context, next) {
    if (shims.has(specifier)) return { url: pathToFileURL(shims.get(specifier)).href, shortCircuit: true }
    if (packages.some(name => specifier === name || specifier.startsWith(name + '/'))) {
      return { url: packageEntry(specifier), shortCircuit: true }
    }
    const resolved = next(specifier, context)
    if (resolved.url.startsWith('file:')) {
      const file = fileURLToPath(resolved.url)
      if (overrides.has(file)) return { url: pathToFileURL(overrides.get(file)).href, shortCircuit: true }
    }
    return resolved
  },
  load(url, context, next) {
    // esbuild loads stylesheets as text.
    if (url.endsWith('.css')) return { format: 'module', source: 'export default ""', shortCircuit: true }
    return next(url, context)
  },
})
