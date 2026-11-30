import delegatedTools from './DELEGATED-TOOL-DETAILS.mjs'

export default function boardToolDetails(context) {
  return delegatedTools(context, { fromWorkBoard: true })
}
