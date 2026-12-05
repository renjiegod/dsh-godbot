import { createElement as h, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { call } from '../../../src/client/team-ui/api.js'
import { ApprovalCard } from '../../../src/client/team-ui/member-status.js'
import { WidgetDock } from '../../../src/client/team-ui/widget-cell.js'
import { LearningDock } from '../../../src/client/team-ui/learning-card.js'
import { QuestionDock } from '../../../src/client/team-ui/questions.js'
import { QueueDock } from '../../../src/client/team-ui/queue-dock.js'
import { enterSteers, steerQueued } from '../../../src/client/team-ui/enter-steer.js'
import { ArrowUpIcon, CloseIcon, PaperclipIcon } from '../../../src/client/team-ui/icons.js'
import { ComposerPlus } from '../../../src/client/team-ui/composer.js'
import { BotMark } from '../../../src/client/team-ui/mark.js'
import { BotGoalChip } from '../../../src/client/team-ui/bot-goal.js'
import { hostText, language, t } from '../../../src/client/team-ui/i18n.js'
import { submitSide } from '../../../src/client/team-ui/side-model.js'
import {
  acceptsImage,
  approvalsFor,
  bytesToBase64,
  draftEmpty,
  enterSends,
  goalInvocation,
  goalNote,
  goalSurface,
  MAX_DRAFT_IMAGES,
  MAX_STAGE_BYTES,
  mentionMenu,
  mentionPattern,
  mentionRuns,
  menuKey,
  newRequestId,
  scaledSize,
  sendPayload,
  STAGED_TYPES,
  slashMenu,
  submission,
  triggerAt,
} from './composer-model.js'

const keepFocus = event => event.preventDefault()

// The send button reads as the DSH composer's does ("发送消息" in Chinese), not as
// the team's shorter "Send" of other surfaces.
const sendLabel = () => (language().toLowerCase().startsWith('zh') ? '发送消息' : 'Send message')

function StopIcon() {
  return h('svg', { width: 14, height: 14, viewBox: '0 0 14 14', 'aria-hidden': true },
    h('rect', { x: 2, y: 2, width: 10, height: 10, rx: 2, fill: 'currentColor' }))
}

// --- the editable box ----------------------------------------------------------------------

// The box's text as the user sees it: line breaks from <br> and from the blocks a
// browser makes on Enter.
function nodeText(node) {
  let out = ''
  const walk = (current) => {
    for (const child of current.childNodes) {
      if (child.nodeType === 3) out += child.nodeValue
      else if (child.nodeName === 'BR') out += '\n'
      else if (child.nodeType === 1) {
        const block = child.nodeName === 'DIV' || child.nodeName === 'P'
        if (block && out !== '' && !out.endsWith('\n')) out += '\n'
        walk(child)
      }
    }
  }
  walk(node)
  return out
}

function readBox(box) {
  if (!box) return ''
  const text = nodeText(box)
  // A lone trailing <br> is the browser's placeholder for an empty last line.
  return box.lastChild?.nodeName === 'BR' && text.endsWith('\n') ? text.slice(0, -1) : text
}

function writeBox(box, text) {
  if (!box) return
  box.textContent = ''
  const lines = String(text ?? '').split('\n')
  lines.forEach((line, index) => {
    if (index > 0) box.appendChild(document.createElement('br'))
    if (line !== '') box.appendChild(document.createTextNode(line))
  })
  if (text && text.endsWith('\n')) box.appendChild(document.createElement('br'))
}

function textBeforeCaret(box) {
  const selection = window.getSelection?.()
  if (!box || !selection || selection.rangeCount === 0) return null
  const range = selection.getRangeAt(0)
  if (!box.contains(range.endContainer)) return null
  const before = document.createRange()
  before.selectNodeContents(box)
  before.setEnd(range.endContainer, range.endOffset)
  const holder = document.createElement('div')
  holder.appendChild(before.cloneContents())
  return nodeText(holder)
}

function placeCaretAtEnd(box) {
  const selection = window.getSelection?.()
  if (!box || !selection) return
  const range = document.createRange()
  range.selectNodeContents(box)
  range.collapse(false)
  selection.removeAllRanges()
  selection.addRange(range)
}

// The caret as a point in a text node: a browser can leave it on the box between
// two children, after the text just typed.
function caretInText(range) {
  let node = range.endContainer
  let offset = range.endOffset
  if (node.nodeType === 1) {
    const before = node.childNodes[offset - 1]
    if (before?.nodeType !== 3) return { node, offset }
    node = before
    offset = before.nodeValue.length
  }
  return { node, offset }
}

// Replace the `length` characters before the caret (the "@query" being typed) with
// `text`, as typing would, so undo and the input event behave.
function replaceBeforeCaret(box, length, text) {
  const selection = window.getSelection?.()
  if (selection && selection.rangeCount > 0) {
    const { node, offset } = caretInText(selection.getRangeAt(0))
    if (box.contains(node) && node.nodeType === 3 && offset >= length) {
      const replace = document.createRange()
      replace.setStart(node, offset - length)
      replace.setEnd(node, offset)
      selection.removeAllRanges()
      selection.addRange(replace)
    }
  }
  if (!document.execCommand?.('insertText', false, text)) {
    writeBox(box, readBox(box) + text)
    placeCaretAtEnd(box)
    box.dispatchEvent(new Event('input', { bubbles: true }))
  }
}

// --- mentions ------------------------------------------------------------------------------

// A Bot picked from the menu stands as a chip; a name typed out in full is marked as
// a reference, as the DSH composer shows them. Both read as "@Name" in the message.
const CHIP = 'data-composer-chip'
const TEXT_REF = 'data-composer-text-ref'
function isChip(node) {
  return node?.nodeType === 1 && node.hasAttribute(CHIP)
}

// The box as segments: chips as they are, everything else as text with its line breaks.
function boxSegments(box) {
  const segments = []
  const pushText = (text) => {
    const last = segments.at(-1)
    if (last && last.chip === undefined) last.text += text
    else segments.push({ text })
  }
  for (const child of box.childNodes) {
    if (isChip(child)) segments.push({ chip: child, text: nodeText(child) })
    else if (child.nodeType === 3) pushText(child.nodeValue)
    else if (child.nodeName === 'BR') pushText('\n')
    else if (child.nodeType === 1) {
      const block = child.nodeName === 'DIV' || child.nodeName === 'P'
      const before = segments.at(-1)
      if (block && before && before.text !== '' && !before.text.endsWith('\n')) pushText('\n')
      pushText(nodeText(child))
    }
  }
  return segments
}

function caretOffset(box) {
  const before = textBeforeCaret(box)
  return before === null ? null : before.length
}

function placeCaretAt(box, offset) {
  const selection = window.getSelection?.()
  if (!selection) return
  let left = offset
  const range = document.createRange()
  for (const child of box.childNodes) {
    const text = child.nodeName === 'BR' ? '\n' : nodeText(child)
    if (left <= text.length && !(child.nodeName === 'BR' && left === 1)) {
      if (child.nodeType === 3) range.setStart(child, left)
      else if (isChip(child) || child.nodeName === 'BR') {
        if (left === 0) range.setStartBefore(child)
        else range.setStartAfter(child)
      } else if (child.firstChild?.nodeType === 3) range.setStart(child.firstChild, left)
      else range.setStartAfter(child)
      range.collapse(true)
      selection.removeAllRanges()
      selection.addRange(range)
      return
    }
    left -= text.length
  }
  placeCaretAtEnd(box)
}

// Marks the names typed out in full; the caret stays where it was. Nothing changes
// while the text already shows as it should.
function markMentions(box, pattern) {
  if (!box) return
  const desired = []
  for (const segment of boxSegments(box)) {
    if (segment.chip) { desired.push(segment); continue }
    segment.text.split('\n').forEach((line, index) => {
      if (index > 0) desired.push({ br: true })
      for (const run of mentionRuns(line, pattern)) desired.push(run)
    })
  }
  const nodes = [...box.childNodes].filter(node => node.nodeType !== 3 || node.nodeValue !== '')
  const same = nodes.length === desired.length && nodes.every((node, index) => {
    const want = desired[index]
    if (want.chip) return node === want.chip
    if (want.br) return node.nodeName === 'BR'
    if (want.ref) return node.nodeType === 1 && node.hasAttribute(TEXT_REF) && node.textContent === want.text
    return node.nodeType === 3 && node.nodeValue === want.text
  })
  if (same) return
  const offset = box.contains(window.getSelection?.()?.anchorNode ?? null) ? caretOffset(box) : null
  box.textContent = ''
  for (const want of desired) {
    if (want.chip) box.appendChild(want.chip)
    else if (want.br) box.appendChild(document.createElement('br'))
    else if (want.ref) {
      const ref = document.createElement('span')
      ref.setAttribute(TEXT_REF, '')
      ref.className = 'gb-cmp-ref'
      ref.textContent = want.text
      box.appendChild(ref)
    } else if (want.text !== '') box.appendChild(document.createTextNode(want.text))
  }
  if (box.lastChild?.nodeName === 'BR') box.appendChild(document.createElement('br'))
  if (offset !== null) placeCaretAt(box, offset)
}

// Replaces the "@query" before the caret with a chip for the Bot picked.
function insertChip(box, length, name) {
  const selection = window.getSelection?.()
  if (!selection || selection.rangeCount === 0) return false
  const { node, offset } = caretInText(selection.getRangeAt(0))
  if (!box.contains(node) || node.nodeType !== 3 || offset < length) return false
  const target = document.createRange()
  target.setStart(node, offset - length)
  target.setEnd(node, offset)
  target.deleteContents()
  const chip = document.createElement('span')
  chip.setAttribute(CHIP, 'godbot')
  chip.setAttribute('contenteditable', 'false')
  chip.className = 'gb-cmp-chip-wrap'
  const label = document.createElement('span')
  label.className = 'gb-cmp-chip'
  label.title = name
  label.textContent = '@' + name
  chip.appendChild(label)
  const space = document.createTextNode(' ')
  target.insertNode(space)
  target.insertNode(chip)
  const after = document.createRange()
  after.setStart(space, 1)
  after.collapse(true)
  selection.removeAllRanges()
  selection.addRange(after)
  box.dispatchEvent(new Event('input', { bubbles: true }))
  return true
}

function replaceAll(box, text) {
  box.focus()
  const selection = window.getSelection?.()
  if (selection) {
    const range = document.createRange()
    range.selectNodeContents(box)
    selection.removeAllRanges()
    selection.addRange(range)
  }
  if (!document.execCommand?.('insertText', false, text)) {
    writeBox(box, text)
    placeCaretAtEnd(box)
    box.dispatchEvent(new Event('input', { bubbles: true }))
  }
}

// --- photos ---------------------------------------------------------------------------------

function blobOf(canvas, type, quality) {
  return new Promise((resolve, reject) => canvas.toBlob(blob => (blob ? resolve(blob) : reject(new Error('encode'))), type, quality))
}

// A photo the host can stage: under the request limit, scaled down as JPEG when it is not.
async function preparePhoto(file) {
  if (!acceptsImage(file)) throw new Error('只能发送 JPEG、PNG、WebP 或 GIF 照片。')
  let blob = file
  let mediaType = file.type
  if (file.size > MAX_STAGE_BYTES) {
    if (file.type === 'image/gif') throw new Error('这张照片太大，无法发送。')
    const bitmap = await createImageBitmap(file)
    let { width, height } = scaledSize(bitmap.width, bitmap.height, file.size)
    let quality = 0.86
    for (let attempt = 0; attempt < 6; attempt += 1) {
      const canvas = document.createElement('canvas')
      canvas.width = width
      canvas.height = height
      canvas.getContext('2d').drawImage(bitmap, 0, 0, width, height)
      blob = await blobOf(canvas, 'image/jpeg', quality)
      if (blob.size <= MAX_STAGE_BYTES) break
      width = Math.max(1, Math.round(width * 0.8))
      height = Math.max(1, Math.round(height * 0.8))
      quality = Math.max(0.6, quality - 0.08)
    }
    bitmap.close?.()
    mediaType = 'image/jpeg'
    if (blob.size > MAX_STAGE_BYTES) throw new Error('这张照片太大，无法发送。')
  }
  const bytes = new Uint8Array(await blob.arrayBuffer())
  return {
    key: newRequestId(),
    name: file.name || 'image',
    mediaType,
    data: bytesToBase64(bytes),
    bytes: bytes.length,
    previewUrl: URL.createObjectURL(blob),
  }
}

// --- docks above the card ------------------------------------------------------------------

function ApprovalDock({ approvals, roster, actions }) {
  if (approvals.length === 0) return null
  return h('div', { className: 'gb-cmp-approvals', 'data-approval-dock': '' },
    approvals.map(approval => h(ApprovalCard, {
      key: approval.id,
      approval,
      bot: roster.byId?.[approval.botId] ?? { id: approval.botId, name: t('A Bot') },
      actions,
      answerHere: true,
    })))
}

function MenuRow({ row, active, onPick, onHover, roster }) {
  return h('div', {
    role: 'option',
    className: 'gb-cmp-option',
    'aria-selected': active,
    'data-active': active || undefined,
    onMouseDown: keepFocus,
    onMouseEnter: onHover,
    onClick: onPick,
  },
  row.bot ? h('span', { className: 'gb-cmp-option-mark', 'aria-hidden': true }, h(BotMark, { bot: roster.byId?.[row.bot.id] ?? row.bot, size: 18 })) : null,
  h('span', { className: 'gb-cmp-option-label' }, row.label),
  row.description ? h('span', { className: 'gb-cmp-option-desc' }, row.description) : null)
}

// --- the composer ---------------------------------------------------------------------------

export function WritableComposer({ target, draftId = target.sessionId, roster, rosterStore, actions, useRoster, useUi, useWork, useCards, useHeldCards, drafts, live, onSent }) {
  const sessionId = target.sessionId
  const boxRef = useRef(null)
  const fileRef = useRef(null)
  const composingRef = useRef(false)
  const [menu, setMenu] = useState(null)
  const [busy, setBusyState] = useState(false)
  // A send still on its way holds the next one: Enter pressed before its answer is
  // back submits once it is (a busy host answers a send after the model already
  // has it). The refs see the latest state from any closure.
  const busyRef = useRef(false)
  const queuedRef = useRef(false)
  const submitRef = useRef(null)
  const setBusy = (value) => {
    busyRef.current = value
    setBusyState(value)
    if (!value && queuedRef.current) {
      queuedRef.current = false
      setTimeout(() => { void submitRef.current?.() }, 0)
    }
  }
  const [stopping, setStopping] = useState(false)
  const [note, setNote] = useState('')
  // A command picked from the "/" menu (the Bot's goal): what is typed is its input.
  const [command, setCommand] = useState(null)
  const draft = useSyncExternalStore(drafts.subscribe, () => drafts.get(draftId), () => drafts.get(draftId))
  const { running, inbox: queue, pendingSubmissions } = useSyncExternalStore(live.store.subscribe, live.store.getSnapshot, live.store.getSnapshot)
  const work = useWork(value => value)
  const approvals = useMemo(() => approvalsFor(work, target), [work, target])
  const owner = target.kind === 'room' ? roster.roomsById?.[target.roomId] : roster.byId?.[target.botId]

  // Each conversation keeps its own draft in the box.
  useLayoutEffect(() => {
    const box = boxRef.current
    const saved = drafts.get(draftId)
    writeBox(box, saved.text)
    // Restore the editing position when returning to an unfinished draft.
    if (box && !draftEmpty(saved) && matchMedia('(pointer: fine)').matches) {
      box.focus({ preventScroll: true })
      placeCaretAtEnd(box)
    }
    markNames()
    setMenu(null)
    setNote('')
    setCommand(null)
  }, [draftId])

  useEffect(() => {
    if (!note) return undefined
    const timer = setTimeout(() => setNote(''), 4000)
    return () => clearTimeout(timer)
  }, [note])

  const closeMenu = () => setMenu(null)

  const refreshMenu = useCallback(() => {
    const box = boxRef.current
    if (!box || composingRef.current) return
    const text = readBox(box)
    const before = textBeforeCaret(box)
    const hit = before === null ? null : triggerAt(before, text)
    if (!hit) { setMenu(null); return }
    const rows = hit.trigger === '@'
      ? mentionMenu(rosterStore.getSnapshot(), sessionId, hit.query)
      : slashMenu({ roster: rosterStore, actions, sessionId, query: hit.query })
    if (rows.length === 0) { setMenu(null); return }
    setMenu(prev => ({ ...hit, rows, index: prev && prev.trigger === hit.trigger && prev.query === hit.query ? Math.min(prev.index, rows.length - 1) : 0 }))
  }, [rosterStore, actions, sessionId])

  const markNames = useCallback(() => {
    if (composingRef.current) return
    const names = mentionMenu(rosterStore.getSnapshot(), sessionId, '').filter(row => row.bot).map(row => row.bot.name)
    markMentions(boxRef.current, mentionPattern(names))
  }, [rosterStore, sessionId])

  const onInput = () => {
    markNames()
    drafts.set(draftId, { text: readBox(boxRef.current) })
    refreshMenu()
  }

  const pick = (row) => {
    const box = boxRef.current
    if (!box || !menu) return
    if (menu.trigger === '@') {
      if (!row.bot || !insertChip(box, menu.length, row.bot.name)) replaceBeforeCaret(box, menu.length, row.insert)
    } else if (row.command) {
      replaceAll(box, '')
      drafts.set(draftId, { text: '' })
      setCommand(row.command)
      box.focus()
    } else if (row.run) {
      replaceAll(box, '')
      drafts.set(draftId, { text: '' })
      row.run()
    } else if (row.insert) {
      replaceAll(box, row.insert)
    }
    setMenu(null)
  }

  const addPhotos = async (files) => {
    const list = [...(files ?? [])]
    if (list.length === 0) return
    const room = MAX_DRAFT_IMAGES - drafts.get(draftId).images.length
    if (room <= 0) { setNote(`一条消息最多附 ${MAX_DRAFT_IMAGES} 张照片。`); return }
    for (const file of list.slice(0, room)) {
      try {
        const photo = await preparePhoto(file)
        drafts.set(draftId, prev => ({ images: [...prev.images, photo] }))
      } catch (error) {
        setNote(hostText(error?.message ?? 'This is not a photo Godbot can send'))
      }
    }
  }

  const removePhoto = (key) => {
    drafts.set(draftId, prev => {
      const gone = prev.images.find(image => image.key === key)
      if (gone?.previewUrl) URL.revokeObjectURL(gone.previewUrl)
      return { images: prev.images.filter(image => image.key !== key) }
    })
  }

  const steerSession = useMemo(() => ({
    projections: { faceOf: () => ({ getSnapshot: () => live.store.getSnapshot().inbox }) },
    updateQueue: live.updateQueue,
  }), [live])

  const steer = async () => {
    if (await steerQueued(steerSession) === 'failed') {
      actions.reportError(new Error(t('Couldn’t steer the queued messages. Try again.')), 'steer-queue')
    }
    live.refresh()
  }

  // `/goal …` runs the Bot conversation's goal command instead of sending a message.
  const runGoal = async (input, current) => {
    setBusy(true)
    drafts.clear(draftId)
    writeBox(boxRef.current, '')
    setCommand(null)
    setMenu(null)
    try {
      const goal = await call('bot-goal-command', { botId: target.botId, sessionId, input, requestId: newRequestId() })
      setNote(goalNote(input, goal))
    } catch (error) {
      if (draftEmpty(drafts.get(draftId))) {
        drafts.set(draftId, { text: current.text, images: current.images })
        writeBox(boxRef.current, current.text)
      }
      actions.reportError(error, 'goal')
    } finally {
      setBusy(false)
    }
  }

  const submit = async () => {
    if (busyRef.current) {
      queuedRef.current = true
      return
    }
    const current = drafts.get(draftId)
    if (target.kind === 'bot' && goalSurface(rosterStore.getSnapshot(), sessionId)) {
      const typed = command === 'goal' ? String(current.text ?? '').trim() : goalInvocation(current.text)
      if (typed !== null && current.images.length === 0) {
        await runGoal(typed, current)
        return
      }
    }
    const plan = submission(current, { sessionId, running: live.store.getSnapshot().running })
    if (plan.kind === 'empty') return
    if (plan.kind === 'side') {
      setBusy(true)
      try {
        await submitSide({
          call, roster: rosterStore.getSnapshot(), sessionId, args: plan.args, attachments: plan.attachments,
          open: chatId => actions.openSideChat?.(sessionId, chatId),
        })
        drafts.clear(draftId)
        writeBox(boxRef.current, '')
      } catch (error) {
        actions.reportError(error, 'side')
      } finally {
        setBusy(false)
      }
      return
    }
    const requestId = newRequestId()
    const entry = {
      requestId,
      text: plan.text,
      placement: plan.placement,
      at: Date.now(),
      sent: false,
      attachments: plan.images.map(image => ({ type: 'image', value: { previewUrl: image.previewUrl } })),
    }
    live.addPending(entry)
    drafts.clear(draftId)
    writeBox(boxRef.current, '')
    setMenu(null)
    setBusy(true)
    try {
      const ids = []
      for (const image of plan.images) {
        const staged = await call('stage-image', { mediaType: image.mediaType, data: image.data })
        ids.push(staged.id)
      }
      await call('send', sendPayload({ sessionId, text: plan.text, requestId }, ids))
      live.markSent(requestId)
      onSent?.()
    } catch (error) {
      live.dropPending(requestId)
      // The words and photos come back unless the user already started another draft.
      if (draftEmpty(drafts.get(draftId))) {
        drafts.set(draftId, { text: current.text, images: current.images })
        writeBox(boxRef.current, current.text)
      }
      actions.reportError(error, 'send')
    } finally {
      setBusy(false)
    }
  }

  submitRef.current = submit

  const stop = async () => {
    if (stopping) return
    setStopping(true)
    try {
      if (target.kind === 'room') await actions.stopRoomWork(target.roomId)
      else await actions.stopChat(target.botId, sessionId)
    } catch (error) {
      actions.reportError(error, 'stop')
    } finally {
      setStopping(false)
      live.refresh()
    }
  }

  const onKeyDown = (event) => {
    if (menu) {
      const intent = menuKey(event, menu.rows.length)
      if (intent === 'dismiss') { event.preventDefault(); closeMenu(); return }
      if (intent === 'next' || intent === 'previous') {
        event.preventDefault()
        const step = intent === 'next' ? 1 : -1
        setMenu(prev => prev && ({ ...prev, index: (prev.index + step + prev.rows.length) % prev.rows.length }))
        return
      }
      if (intent === 'pick') {
        event.preventDefault()
        pick(menu.rows[menu.index])
        return
      }
    }
    if (event.key === 'Backspace' && command && readBox(boxRef.current) === '') {
      event.preventDefault()
      setCommand(null)
      return
    }
    if (event.key !== 'Enter') return
    if (event.isComposing || event.keyCode === 229) return
    if (!enterSends(event, roster.prefs)) {
      if (!event.ctrlKey && !event.metaKey && !event.altKey) {
        event.preventDefault()
        document.execCommand?.('insertLineBreak')
      }
      return
    }
    event.preventDefault()
    const current = drafts.get(draftId)
    const input = { phase: 'plain', draft: current.text, attachmentIds: current.images.map(image => image.key), queue: queue?.['next-turn'] ?? [] }
    if (waitingForTurn && enterSteers(event, input)) {
      void steer()
      return
    }
    void submit()
  }

  const onPaste = (event) => {
    const files = [...(event.clipboardData?.files ?? [])].filter(acceptsImage)
    if (files.length > 0) {
      event.preventDefault()
      void addPhotos(files)
      return
    }
    const text = event.clipboardData?.getData('text/plain')
    if (typeof text === 'string') {
      event.preventDefault()
      if (!document.execCommand?.('insertText', false, text)) {
        writeBox(boxRef.current, readBox(boxRef.current) + text)
        onInput()
      }
    }
  }

  const onDrop = (event) => {
    const files = [...(event.dataTransfer?.files ?? [])]
    if (files.length === 0) return
    event.preventDefault()
    void addPhotos(files)
  }

  const empty = draftEmpty(draft)
  const name = owner?.name ?? ''
  const placeholder = name ? t('Message {name}', { name }) : t('Send message')
  const inChat = pendingSubmissions.filter(entry => entry.placement === 'transcript')
  const waitingForTurn = running && (queue?.['next-turn'] ?? []).some(row => row?.source?.kind === 'user' &&
    !inChat.some(entry => entry.requestId === row.source.rpcId))
  const steerReady = empty && waitingForTurn
  const sendStatus = waitingForTurn ? t('Waiting for the current turn')
    : inChat.some(entry => entry.sent) ? t('Message accepted. Starting…')
      : inChat.length > 0 ? t('Sending…') : null

  return h('div', { className: 'gb-cmp-stack' },
    h(ApprovalDock, { approvals, roster, actions }),
    h(QuestionDock, { sessionId, useRoster, useCards, useHeldCards, actions }),
    h(WidgetDock, { sessionId, useRoster, useCards, useHeldCards, actions }),
    h(LearningDock, { sessionId, useRoster, actions }),
    h(QueueDock, {
      useSession: live.useSession,
      useProjection: live.useProjection,
      updateQueue: live.updateQueue,
      loadImage: () => Promise.reject(new Error('unavailable')),
      actions,
    }),
    h('div', {
      className: 'gb_card gb-sv-composer-card gb-cmp-card',
      'data-composer-card': '',
      'data-writable': '',
      'data-running': running || undefined,
      onDragOver: (event) => { if ([...(event.dataTransfer?.types ?? [])].includes('Files')) event.preventDefault() },
      onDrop,
    },
    menu ? h('div', {
      className: 'gb-cmp-menu',
      role: 'listbox',
      'aria-label': menu.trigger === '@' ? t('Bots') : '命令',
      'data-trigger': menu.trigger,
    }, menu.rows.map((row, index) => h(MenuRow, {
      key: row.key,
      row,
      roster,
      active: index === menu.index,
      onHover: () => setMenu(prev => prev && ({ ...prev, index })),
      onPick: () => pick(row),
    }))) : null,
    draft.images.length > 0 ? h('div', { className: 'gb-cmp-attachments', 'data-slot': 'conversation.input.attachments' },
      h('div', { role: 'group', 'aria-label': t('Add files'), className: 'gb-cmp-tiles' },
        draft.images.map(image => h('div', { key: image.key, className: 'gb-cmp-tile', title: image.name },
          h('img', { src: image.previewUrl, alt: image.name }),
          h('button', {
            type: 'button', className: 'gb-cmp-tile-x', 'aria-label': t('Remove photo'), title: t('Remove photo'),
            onMouseDown: keepFocus, onClick: () => removePhoto(image.key),
          }, h(CloseIcon)))))) : null,
    command ? h('div', { className: 'gb-cmp-commandline' },
      h('span', { className: 'gb-cmp-command', 'data-composer-command': command },
        '/' + command,
        h('button', {
          type: 'button', className: 'gb-cmp-command-x', 'aria-label': t('Remove'), title: t('Remove'),
          onMouseDown: keepFocus, onClick: () => { setCommand(null); boxRef.current?.focus() },
        }, h(CloseIcon)))) : null,
    h('div', {
      ref: boxRef,
      className: 'gb-cmp-box',
      contentEditable: true,
      suppressContentEditableWarning: true,
      role: 'textbox',
      'aria-multiline': true,
      'aria-label': placeholder,
      'aria-autocomplete': 'list',
      'aria-expanded': Boolean(menu),
      spellCheck: true,
      'data-placeholder': command === 'goal' ? t('Describe the goal. The Bot keeps working until it is done') : steerReady ? t('Press Enter to steer queued messages') : placeholder,
      'data-empty': draft.text === '' ? '' : undefined,
      onInput,
      onKeyDown,
      onKeyUp: (event) => { if (event.key.startsWith('Arrow') && !menu) refreshMenu() },
      onClick: refreshMenu,
      onBlur: () => setTimeout(() => setMenu(null), 120),
      onPaste,
      onCompositionStart: (event) => { composingRef.current = true; event.currentTarget.setAttribute('data-composer-composing', '') },
      onCompositionEnd: (event) => { composingRef.current = false; event.currentTarget.removeAttribute('data-composer-composing'); onInput() },
    }),
    h('div', { className: 'gb-cmp-row' },
      h('div', { className: 'gb-cmp-left' },
        // The team's "+" (files, a goal, this chat's scheduled tasks) and the chip
        // that opens the conversation's schedules, as in the DSH shell's composer.
        actions.godbot?.conversationSchedules ? h(ComposerPlus, { sessionId, useRoster, actions }) : null,
        target.kind === 'bot' && useUi ? h(BotGoalChip, { sessionId, useRoster, useUi, actions }) : null,
        h('button', {
          type: 'button', className: 'gb-cmp-icon', 'aria-label': t('Add files'), title: t('Add files'),
          onMouseDown: keepFocus, onClick: () => fileRef.current?.click(),
        }, h(PaperclipIcon)),
        h('input', {
          ref: fileRef, type: 'file', accept: [...STAGED_TYPES].join(','), multiple: true, hidden: true,
          onChange: (event) => { void addPhotos(event.target.files); event.target.value = '' },
        }),
        note ? h('span', { className: 'gb-cmp-note', role: 'status' }, note)
          : sendStatus ? h('span', { className: 'gb-cmp-send-status', role: 'status' }, sendStatus) : null),
      h('div', { className: 'gb-cmp-right' },
        running ? h('button', {
          type: 'button', className: 'gb-cmp-stop', 'aria-label': t('Stop'), title: t('Stop'), disabled: stopping,
          'data-gb-stop': '', onMouseDown: keepFocus, onClick: () => { void stop() },
        }, h(StopIcon)) : null,
        !running || !empty ? h('button', {
          type: 'button', className: 'gb-cmp-send', 'aria-label': sendLabel(), title: sendLabel(),
          disabled: empty || busy, onMouseDown: keepFocus, onClick: () => { void submit() },
        }, h(ArrowUpIcon)) : null))))
}

// The read-only seat: a read-only host, an earlier part (its banner leads back to the
// current one), or an imported DSH Agent session.
export function ReadOnlyComposer({ mode, roster }) {
  const note = mode === 'read-only'
    ? (roster.readOnly ? hostText(roster.readOnly) : '当前工作台为只读预览模式，P2 阶段接入对话写入能力。')
    : mode === 'archived'
      ? '这是较早的会话片段，回到当前会话后可以继续发送消息。'
      : '导入的 DSH Agent 会话只能查看。'
  return h('div', { className: 'gb_card gb-sv-composer-card', 'data-composer-card': '', 'data-readonly': mode },
    h('div', { className: 'gb-sv-readonly-row' },
      h('span', { className: 'gb-sv-readonly-badge' }, '只读模式'),
      h('span', { className: 'gb-sv-readonly-note' }, note)))
}

export function ComposerSeat({ mode, children }) {
  return h('div', { className: 'gb_root gb-sv-composer-wrap', 'data-composer-seat': '', 'data-composer-mode': mode }, children)
}

