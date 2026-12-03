// Platform services used when the shared client is bundled as a DSH plugin.
import manifest from '../../package.json' with { type: 'json' }

export { webIconUrl } from '../host/web-icon.js'
export const hostVersion = manifest.version
