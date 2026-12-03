// Carried only on the in-process request, never in a Session event or on the wire.
export const INBOX_DELIVERY = Symbol('godbot inbox delivery')

// Codex records the exact user input in its native thread. This marker correlates
// it with the host inbox when the transport cannot tell us whether it accepted.
export const inboxMarker = id => `[Godbot message ID: ${id}]`

export const boardCommentRunPrefix = 'board-comment/'
export const isBoardCommentRun = id => typeof id === 'string' && id.startsWith(boardCommentRunPrefix)

// A Work Board comment opens the same kind of private request without a sending Bot.
export const hasPrivateRequestTools = source => source?.kind === 'bot' && source.role === 'request' &&
  !source.handoff && !source.roomId && !source.senderRoomId && source.audience !== 'user' &&
  (isBoardCommentRun(source.exchangeId) || (typeof source.senderSessionId === 'string' && source.senderSessionId !== ''))
