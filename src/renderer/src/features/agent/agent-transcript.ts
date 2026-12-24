import type { AgentToolEvent } from '../../../../shared/types'

/** One line of the UI-owned transcript; the model's own history lives in Go. */
export type AgentEntry =
  | { kind: 'user'; id: string; text: string }
  | { kind: 'assistant'; id: string; text: string }
  | {
      kind: 'tool'
      id: string
      callId?: string
      name: string
      summary: string
      ok: boolean
      detail?: string
    }
  | { kind: 'notice'; id: string; text: string; tone: 'error' | 'muted' }

export type Transcripts = Record<string, AgentEntry[]>

export const EMPTY_ENTRIES: AgentEntry[] = []

export function appendEntry(
  transcripts: Transcripts,
  sessionId: string,
  entry: AgentEntry
): Transcripts {
  return {
    ...transcripts,
    [sessionId]: [...(transcripts[sessionId] ?? []), entry]
  }
}

/** Extend the assistant entry still being written, or start a fresh one. */
export function appendDelta(
  transcripts: Transcripts,
  sessionId: string,
  delta: string,
  newEntryId: () => string
): Transcripts {
  const entries = transcripts[sessionId] ?? []
  const last = entries[entries.length - 1]
  if (last?.kind === 'assistant') {
    return {
      ...transcripts,
      [sessionId]: [...entries.slice(0, -1), { ...last, text: last.text + delta }]
    }
  }
  return {
    ...transcripts,
    [sessionId]: [...entries, { kind: 'assistant', id: newEntryId(), text: delta }]
  }
}

/**
 * A backend callId identifies one tool call across updates; without one the
 * fallback id is unique, so the event appends instead of matching anything.
 */
export function upsertToolEntry(
  transcripts: Transcripts,
  sessionId: string,
  event: AgentToolEvent,
  fallbackId: string
): Transcripts {
  const id = event.callId || fallbackId
  const entries = transcripts[sessionId] ?? []
  const entry: AgentEntry = {
    kind: 'tool',
    id,
    callId: event.callId || undefined,
    name: event.name,
    summary: event.summary,
    ok: event.ok,
    detail: event.detail
  }
  const idx = entries.findIndex((e) => e.kind === 'tool' && e.callId === id)
  if (idx < 0) return { ...transcripts, [sessionId]: [...entries, entry] }
  const next = [...entries]
  next[idx] = entry
  return { ...transcripts, [sessionId]: next }
}

export function clearTranscript(transcripts: Transcripts, sessionId: string): Transcripts {
  return { ...transcripts, [sessionId]: [] }
}

export function removeSession<T>(map: Record<string, T>, sessionId: string): Record<string, T> {
  if (!(sessionId in map)) return map
  const next = { ...map }
  delete next[sessionId]
  return next
}
