// Inputs and the frozen host's answers: mobileToolDetail (mobile-tool-timeline.js:68-72)
// and JSON.stringify, run on Node.
const replacer = (_, value) => value?.type === 'base64' && typeof value.data === 'string' ? { ...value, data: '…' } : value
const detail = (tool, key) => {
  const text = typeof tool[key] === 'string' ? tool[key] : JSON.stringify(tool[key], replacer, 2)
  return text.length > 8192 || tool.truncatedFields?.includes(key) ? text.slice(0, 8192) + '…' : text
}
const result = '{"turn":1,"step":1,"message":{"role":"tool","source":{"kind":"tool","callId":"c1"},"toolCallId":"c1","content":[{"type":"text","text":"a: hello <world> & friends next"},{"type":"image","source":{"type":"base64","data":"QUJD","mediaType":"image/png"}}],"isError":false,"id":"m1"}}'
const row = '{"type":"tool","id":"t2","name":"lookup","status":"completed","input":{"z":1.50,"a":"<&>","10":true,"2":null,"b":-0,"c":1e2,"nested":{"y":[],"x":{}}},"output":{"type":"base64","data":"AAAA","mimeType":"image/png"},"truncatedFields":["input"]}'
const long = JSON.stringify({ type: 'tool', id: 't3', name: 'long', status: 'completed', output: ['x' + '😀'.repeat(5000)] })
const parsed = JSON.parse(row)
const strings = ['x <y> & z     "q" \\u2028 \u0001\b\f\n\t é']
console.log(JSON.stringify({
  loggedResult: result,
  loggedOutput: detail({ output: JSON.parse(result).message.content }, 'output'),
  historyRow: row,
  historyInput: detail(parsed, 'input'),
  historyOutput: detail(parsed, 'output'),
  longRow: long,
  longOutput: detail(JSON.parse(long), 'output'),
  strings,
  stringified: strings.map(s => JSON.stringify(s)),
}, null, 2))
