import { describe, expect, it, vi } from 'vitest'
import type { AgentToolEvent } from '../../src/shared/types'
import {
  appendDelta,
  appendEntry,
  clearTranscript,
  removeSession,
  upsertToolEntry,
  type AgentEntry,
  type Transcripts
} from '../../src/renderer/src/features/agent/agent-transcript'

const user: AgentEntry = { kind: 'user', id: 'a1', text: 'hi' }
const tool: AgentEntry = {
  kind: 'tool',
  id: 't1',
  callId: 'c1',
  name: 'bash',
  summary: 'uptime',
  ok: true
}

function toolEvent(overrides: Partial<AgentToolEvent> = {}): AgentToolEvent {
  return {
    sessionId: 's1',
    callId: 'c1',
    name: 'bash',
    summary: 'uptime',
    ok: true,
    ...overrides
  }
}

describe('agent transcript entries', () => {
  it('appends entries per session without mutating earlier transcripts', () => {
    const first = appendEntry({}, 's1', user)
    const second = appendEntry(first, 's2', { kind: 'user', id: 'a2', text: 'other' })
    const third = appendEntry(second, 's1', { kind: 'assistant', id: 'a3', text: 'hello' })

    expect(first).toEqual({ s1: [user] })
    expect(second.s1).toBe(first.s1)
    expect(third.s1?.map((e) => e.id)).toEqual(['a1', 'a3'])
    expect(third.s2).toEqual([{ kind: 'user', id: 'a2', text: 'other' }])
  })

  it('extends the last assistant entry and starts a new one after any other entry', () => {
    const mint = vi.fn(() => 'a9')
    const both = appendEntry({}, 's1', user)
    const started = appendDelta(both, 's1', 'Hel', mint)
    expect(mint).toHaveBeenCalledTimes(1)
    expect(started.s1?.[1]).toEqual({ kind: 'assistant', id: 'a9', text: 'Hel' })

    const extended = appendDelta(started, 's1', 'lo', mint)
    expect(mint).toHaveBeenCalledTimes(1)
    expect(extended.s1?.[1]).toEqual({ kind: 'assistant', id: 'a9', text: 'Hello' })
    expect(extended.s1).toHaveLength(2)
    expect(started.s1?.[1]).toEqual({ kind: 'assistant', id: 'a9', text: 'Hel' })

    const afterTool = appendDelta(appendEntry(extended, 's1', tool), 's1', 'Next', () => 'a10')
    expect(afterTool.s1?.at(-1)).toEqual({ kind: 'assistant', id: 'a10', text: 'Next' })
  })

  it('upserts tool calls by callId, preserving order and updating in place', () => {
    const first = upsertToolEntry({}, 's1', toolEvent(), 'unused')
    const second = upsertToolEntry(
      first,
      's1',
      toolEvent({ callId: 'c2', summary: 'df -h' }),
      'unused'
    )
    const updated = upsertToolEntry(
      second,
      's1',
      toolEvent({ summary: 'uptime -p', ok: false, detail: 'denied' }),
      'unused'
    )

    expect(updated.s1).toHaveLength(2)
    expect(updated.s1?.[0]).toMatchObject({
      id: 'c1',
      callId: 'c1',
      summary: 'uptime -p',
      ok: false,
      detail: 'denied'
    })
    expect(updated.s1?.[1]).toMatchObject({ id: 'c2', callId: 'c2', summary: 'df -h' })
    expect(second.s1?.[0]).toMatchObject({ summary: 'uptime', ok: true })
  })

  it('gives tool events without a callId fresh entries instead of matching them', () => {
    const event = toolEvent()
    delete (event as { callId?: string }).callId
    const first = upsertToolEntry({}, 's1', event, 'f1')
    const second = upsertToolEntry(first, 's1', event, 'f2')

    expect(second.s1).toHaveLength(2)
    expect(second.s1?.map((e) => e.id)).toEqual(['f1', 'f2'])
    expect(second.s1?.every((e) => e.kind === 'tool' && e.callId === undefined)).toBe(true)
  })

  it('clears only the target transcript and removes closed-session records', () => {
    const transcripts: Transcripts = { s1: [user], s2: [user] }
    const cleared = clearTranscript(transcripts, 's1')
    expect(cleared).toEqual({ s1: [], s2: [user] })
    expect(transcripts.s1).toEqual([user])

    const removed = removeSession(transcripts, 's1')
    expect(removed).toEqual({ s2: [user] })
    expect(removeSession(removed, 'missing')).toBe(removed)
  })
})
