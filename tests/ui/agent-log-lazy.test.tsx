// @vitest-environment jsdom
import type { RefObject } from 'react'
import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import { createRef, memo } from 'react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { deferred } from '../support/deferred'
import { renderWithI18n } from '../support/helpers'
import type { AgentEntry } from '../../src/renderer/src/features/agent/agent-transcript'

type MarkdownMockControl =
  | { kind: 'pending'; gate: Promise<void> }
  | { kind: 'reject'; error: Error }
  | { kind: 'custom'; module: Record<string, unknown> }

const lazyState = vi.hoisted(() => ({
  loads: 0,
  controls: [] as MarkdownMockControl[]
}))

async function loadAgentLog(): Promise<
  typeof import('../../src/renderer/src/features/agent/AgentLog')
> {
  return import('../../src/renderer/src/features/agent/AgentLog')
}

function logProps(entries: AgentEntry[]): {
  entries: AgentEntry[]
  running: boolean
  usable: boolean
  listRef: RefObject<HTMLDivElement | null>
} {
  return { entries, running: false, usable: true, listRef: createRef<HTMLDivElement | null>() }
}

describe('AgentLog lazy markdown', () => {
  beforeEach(() => {
    vi.resetModules()
    lazyState.loads = 0
    lazyState.controls = []
    vi.doMock('../../src/renderer/src/features/agent/AgentMarkdown', async (importOriginal) => {
      lazyState.loads += 1
      const control = lazyState.controls.shift()
      if (control?.kind === 'pending') await control.gate
      if (control?.kind === 'reject') throw control.error
      if (control?.kind === 'custom') return control.module
      return importOriginal()
    })
  })

  it('does not load markdown until the first assistant reply and renders escaped text while deferred', async () => {
    const gate = deferred<void>()
    lazyState.controls.push({ kind: 'pending', gate: gate.promise })
    const { AgentLog } = await loadAgentLog()
    const user: AgentEntry = { kind: 'user', id: 'u1', text: 'use **plain** text' }
    const tool: AgentEntry = { kind: 'tool', id: 't1', name: 'bash', summary: 'df -h', ok: true }
    const view = renderWithI18n(<AgentLog {...logProps([user, tool])} />)

    expect(screen.getByText('use **plain** text')).toBeInTheDocument()
    expect(screen.getByText('df -h')).toBeInTheDocument()
    await act(async () => undefined)
    expect(lazyState.loads).toBe(0)

    const reply: AgentEntry = {
      kind: 'assistant',
      id: 'a1',
      text: 'Hello **world** <script>window.__pwned = 1</script>'
    }
    view.rerender(<AgentLog {...logProps([user, tool, reply])} />)
    await waitFor(() => expect(lazyState.loads).toBe(1))

    expect(
      screen.getByText('Hello **world** <script>window.__pwned = 1</script>')
    ).toBeInTheDocument()
    expect(screen.queryByText('world')).not.toBeInTheDocument()
    expect(document.querySelector('script')).toBeNull()
    expect(screen.getByText('use **plain** text')).toBeInTheDocument()
    expect(screen.getByText('df -h')).toBeInTheDocument()

    await act(async () => gate.resolve())
    expect(await screen.findByText('world')).toBeInTheDocument()
    expect(screen.getByText('world').closest('strong')).toBeInTheDocument()
    expect(screen.getByText('use **plain** text')).toBeInTheDocument()
    expect(document.querySelector('script')).toBeNull()
    expect((window as Window & { __pwned?: number }).__pwned).toBeUndefined()
    expect(lazyState.loads).toBe(1)
  })

  it('falls back to escaped plain text on chunk failure and recovers on a later reply', async () => {
    lazyState.controls.push({
      kind: 'reject',
      error: new Error('Failed to fetch dynamically imported module')
    })

    const { AgentLog } = await loadAgentLog()
    const failedReply: AgentEntry = {
      kind: 'assistant',
      id: 'a1',
      text: 'Still **readable** <img src="x" onerror="window.__pwned = 1">'
    }
    const sibling = createRef<HTMLButtonElement | null>()
    const view = renderWithI18n(
      <>
        <button type="button" ref={sibling}>
          sibling
        </button>
        <AgentLog {...logProps([failedReply])} />
      </>
    )
    await waitFor(() => expect(lazyState.loads).toBe(1))

    expect(
      screen.getByText('Still **readable** <img src="x" onerror="window.__pwned = 1">')
    ).toBeInTheDocument()
    expect(document.querySelector('img')).toBeNull()
    expect(screen.queryByText('readable')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'sibling' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'sibling' }))
    expect(sibling.current).toBe(screen.getByRole('button', { name: 'sibling' }))

    const laterReply: AgentEntry = { kind: 'assistant', id: 'a2', text: 'Second **answer**' }
    view.rerender(
      <>
        <button type="button" ref={sibling}>
          sibling
        </button>
        <AgentLog {...logProps([failedReply, laterReply])} />
      </>
    )
    expect(await screen.findByText('answer')).toBeInTheDocument()
    expect(screen.getByText('answer').closest('strong')).toBeInTheDocument()
    expect(await screen.findByText('readable')).toBeInTheDocument()
    expect(screen.getByText('readable').closest('strong')).toBeInTheDocument()
    expect(document.querySelector('img')).toBeNull()
    expect((window as Window & { __pwned?: number }).__pwned).toBeUndefined()
    expect(lazyState.loads).toBe(2)
  })

  it('keeps completed replies stable and does not re-render them for unrelated deltas', async () => {
    const renders: string[] = []
    const MockMarkdown = memo(function MockMarkdown({ text }: { text: string }): React.JSX.Element {
      renders.push(text)
      return <div data-testid="mock-markdown">{text}</div>
    })
    lazyState.controls.push({ kind: 'custom', module: { AgentMarkdown: MockMarkdown } })

    const { AgentLog } = await loadAgentLog()
    const first: AgentEntry = { kind: 'assistant', id: 'a1', text: 'first reply' }
    const view = renderWithI18n(<AgentLog {...logProps([first])} />)
    expect(await screen.findByTestId('mock-markdown')).toHaveTextContent('first reply')
    expect(renders).toEqual(['first reply'])

    const second: AgentEntry = { kind: 'assistant', id: 'a2', text: 'streamed' }
    view.rerender(<AgentLog {...logProps([first, second])} />)
    expect(await screen.findByText('streamed')).toBeInTheDocument()
    expect(renders.filter((text) => text === 'first reply')).toHaveLength(1)
    expect(renders.filter((text) => text === 'streamed')).toHaveLength(1)

    view.rerender(<AgentLog {...logProps([first, { ...second, text: 'streamed more' }])} />)
    expect(await screen.findByText('streamed more')).toBeInTheDocument()
    expect(renders.filter((text) => text === 'first reply')).toHaveLength(1)
    expect(renders.filter((text) => text === 'streamed')).toHaveLength(1)
    expect(renders.filter((text) => text === 'streamed more')).toHaveLength(1)
    expect(lazyState.loads).toBe(1)
  })
})
