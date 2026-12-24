// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import { SftpPanel } from '../../src/renderer/src/features/sftp/SftpPanel'
import { deferred } from '../support/deferred'
import { installFakeApi, renderWithI18n } from '../support/helpers'

const lazyState = vi.hoisted(() => ({
  loads: 0,
  gate: null as Promise<void> | null
}))

vi.mock('../../src/renderer/src/features/sftp/SftpTextEditorModal', async () => {
  lazyState.loads += 1
  if (lazyState.gate) await lazyState.gate
  return {
    SftpTextEditorModal: () => <div data-testid="lazy-sftp-editor">editor</div>
  }
})

describe('SftpPanel lazy editor boundary', () => {
  it('loads the editor only on edit and keeps the panel and focused sibling intact while pending', async () => {
    const gate = deferred<void>()
    lazyState.gate = gate.promise
    const fake = installFakeApi()
    fake.mocks.sftp.cwd.mockResolvedValue('/home/user')
    fake.mocks.sftp.list.mockResolvedValue([
      {
        name: 'readme.md',
        path: '/home/user/readme.md',
        isDirectory: false,
        size: 10,
        modifyTime: 0
      }
    ])
    renderWithI18n(
      <>
        <button type="button">terminal</button>
        <SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />
      </>
    )

    const terminal = screen.getByRole('button', { name: 'terminal' })
    expect(await screen.findByText('readme.md')).toBeInTheDocument()
    expect(lazyState.loads).toBe(0)
    terminal.focus()

    fireEvent.doubleClick(screen.getByText('readme.md'))

    await waitFor(() => expect(lazyState.loads).toBe(1))
    expect(screen.getByText('readme.md')).toBeInTheDocument()
    expect(terminal).toHaveFocus()
    expect(screen.queryByTestId('lazy-sftp-editor')).not.toBeInTheDocument()

    await act(async () => gate.resolve())
    expect(await screen.findByTestId('lazy-sftp-editor')).toBeInTheDocument()
  })
})
