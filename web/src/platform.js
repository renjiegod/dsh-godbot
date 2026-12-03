import { webIconFile } from '../../src/client/assets/icons.js'

export const webIconUrl = './assets/' + webIconFile
export let hostVersion = '1.0.0-p1'

export function setHostVersion(next) {
  if (typeof next === 'string' && next.trim() !== '') hostVersion = next.trim()
}
