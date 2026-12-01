import { writeFile } from 'node:fs/promises'
import { CATALOG } from '../../src/host/team-runtime/core/connectors/catalog.js'

// Retain the public fields used in the state reply. Deployment IDs, remote
// destinations, static headers and the runtime's credential state stay out.
const entries = CATALOG.filter(entry => entry.id !== 'mail').map(({ id, name, category, about, auth }) => ({
  id, name, category, about,
  auth: Object.assign(Object.fromEntries(['kind', 'scopes', 'token', 'keyUrl', 'query']
    .filter(key => Object.hasOwn(auth, key)).map(key => [key, auth[key]])),
  auth.client?.deviceFlow ? { client: { id: '', deviceFlow: true } } : {}),
}))
await writeFile(new URL('../../internal/team/connector_catalog.json', import.meta.url),
  '[\n' + entries.map(row => '  ' + JSON.stringify(row)).join(',\n') + '\n]\n')
