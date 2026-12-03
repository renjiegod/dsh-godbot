// Resolve shared client imports from the same package as the Web shell build.
import { createRequire, registerHooks } from 'node:module'
import path from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import manifest from '../../package.json' with { type: 'json' }

const webDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..')
const webRequire = createRequire(path.join(webDir, 'package.json'))
const packages = Object.keys(manifest.dependencies)

// Like esbuild, a package's ES module build wins over its CommonJS main.
function packageEntry(specifier) {
  if (specifier.endsWith('.css')) return pathToFileURL(path.join(webDir, 'node_modules', specifier)).href
  if (packages.includes(specifier)) {
    const dependency = webRequire(`${specifier}/package.json`)
    if (typeof dependency.module === 'string') return pathToFileURL(path.join(webDir, 'node_modules', specifier, dependency.module)).href
  }
  return pathToFileURL(webRequire.resolve(specifier)).href
}

registerHooks({
  resolve(specifier, context, next) {
    if (packages.some(name => specifier === name || specifier.startsWith(name + '/'))) {
      return { url: packageEntry(specifier), shortCircuit: true }
    }
    return next(specifier, context)
  },
  load(url, context, next) {
    // esbuild loads stylesheets as text.
    if (url.endsWith('.css')) return { format: 'module', source: 'export default ""', shortCircuit: true }
    return next(url, context)
  },
})
