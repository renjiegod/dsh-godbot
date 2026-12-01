export let version = '1.0.0-p1'

export function setHostVersion(next) {
  if (typeof next === 'string' && next.trim() !== '') {
    version = next.trim()
  }
}
