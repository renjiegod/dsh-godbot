// Runs the JS host's secrets-crypto.js for the Go compatibility test.
// argv: <path to secrets-crypto.js> encrypt|decrypt <passphrase>; stdin: the
// payload (encrypt) or the envelope (decrypt); stdout: the other.
import { pathToFileURL } from 'node:url'

const [modulePath, mode, passphrase] = process.argv.slice(2)
const { encryptSecrets, decryptSecrets } = await import(pathToFileURL(modulePath).href)
let input = ''
for await (const chunk of process.stdin) input += chunk
const value = JSON.parse(input)
const output = mode === 'encrypt' ? encryptSecrets(value, passphrase) : decryptSecrets(value, passphrase)
process.stdout.write(JSON.stringify(output))
