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

// The writable host's connectors (internal/connectors) need the whole entry: the
// server address, static headers, how it signs in and where the account name is
// read. A deployment's GitHub OAuth client ID is read at run time
// (GODBOT_GITHUB_OAUTH_CLIENT_ID), never stored here.
const full = CATALOG.map(({ auth, ...entry }) => ({
  ...entry,
  auth: { ...auth, ...(auth.client ? { client: { ...auth.client, id: '' } } : {}) },
}))
await writeFile(new URL('../../internal/connectors/catalog.json', import.meta.url),
  '[\n' + full.map(row => '  ' + JSON.stringify(row)).join(',\n') + '\n]\n')
