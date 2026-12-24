// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { act, fireEvent, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { SftpPanel } from '../../src/renderer/src/features/sftp/SftpPanel'
import { emitTransferEvent, installFakeApi, renderWithI18n } from '../support/helpers'
import type { TransferTask } from '../../src/shared/types'

/**
 * SFTP surface (T1.8.3 / S2.1): Wails native file drops upload exactly once
 * via files.onDrop -> sftp.uploadPaths, the DOM drop fallback is suppressed
 * while onDrop exists, subscriptions are cleaned up, and listing/navigation
 * render through the real API calls.
 */

type SftpEntry = {
  name: string
  path: string
  isDirectory: boolean
  size: number
  modifyTime: number
}

function listEntries(): SftpEntry[] {
  return [
    { name: 'docs', path: '/home/user/docs', isDirectory: true, size: 0, modifyTime: 0 },
    {
      name: 'readme.md',
      path: '/home/user/readme.md',
      isDirectory: false,
      size: 2048,
      modifyTime: 0
    }
  ]
}

async function renderExpandedPanel(
  cwd = '/home/user'
): Promise<ReturnType<typeof renderWithI18n> & { fake: ReturnType<typeof installFakeApi> }> {
  const fake = installFakeApi()
  fake.mocks.sftp.cwd.mockResolvedValue(cwd)
  fake.mocks.sftp.list.mockResolvedValue(listEntries())
  const utils = renderWithI18n(<SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />)
  await screen.findByText('docs')
  return { fake, ...utils }
}

function uploadTask(taskId: string, overrides: Partial<TransferTask> = {}): TransferTask {
  return {
    taskId,
    sessionId: 's1',
    sessionTitle: 'Session 1',
    direction: 'upload',
    name: `${taskId}.txt`,
    remotePath: '/home/user',
    transferred: 100,
    total: 100,
    state: 'succeeded',
    createdAt: 1000,
    ...overrides
  }
}

describe('SftpPanel listing', () => {
  it('does not fetch while collapsed', () => {
    const fake = installFakeApi()
    renderWithI18n(<SftpPanel sessionId="s1" connected expanded={false} onToggle={vi.fn()} />)

    expect(fake.mocks.sftp.cwd).not.toHaveBeenCalled()
    expect(fake.mocks.sftp.list).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: /Files \(SFTP\)/ })).not.toHaveTextContent('/')
  })

  it('loads cwd and entries through the API when expanded', async () => {
    const { fake } = await renderExpandedPanel()

    expect(screen.getByLabelText('Directory')).toHaveValue('/home/user')
    expect(screen.getByText('docs')).toBeInTheDocument()
    expect(screen.getByText('readme.md')).toBeInTheDocument()
    expect(fake.mocks.sftp.cwd).toHaveBeenCalledWith('s1')
    expect(fake.mocks.sftp.list).toHaveBeenCalledWith('s1')
    expect(screen.getByRole('button', { name: /Files \(SFTP\)/ })).not.toHaveTextContent(
      '/home/user'
    )
  })

  it('shows the placeholder when no session is connected', () => {
    installFakeApi()
    renderWithI18n(<SftpPanel sessionId={null} connected={false} expanded onToggle={vi.fn()} />)

    expect(screen.getByText('Connect a session to use SFTP')).toBeInTheDocument()
  })

  it('double-clicking a directory navigates via chdir and reloads the listing', async () => {
    const fake = installFakeApi()
    fake.mocks.sftp.cwd.mockResolvedValue('/home/user/docs')
    fake.mocks.sftp.list.mockResolvedValueOnce(listEntries())
    fake.mocks.sftp.list.mockResolvedValueOnce([
      {
        name: 'report.txt',
        path: '/home/user/docs/report.txt',
        isDirectory: false,
        size: 5,
        modifyTime: 0
      }
    ])
    fake.mocks.sftp.chdir.mockResolvedValue('/home/user/docs')
    renderWithI18n(<SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />)
    await screen.findByText('docs')

    fireEvent.doubleClick(screen.getByText('docs'))

    await waitFor(() => expect(fake.mocks.sftp.chdir).toHaveBeenCalledWith('s1', '/home/user/docs'))
    expect(await screen.findByText('report.txt')).toBeInTheDocument()
    expect(screen.getByLabelText('Directory')).toHaveValue('/home/user/docs')
  })

  it('navigates when an absolute path is submitted from the path field', async () => {
    const fake = installFakeApi()
    fake.mocks.sftp.cwd.mockResolvedValue('/home/user')
    fake.mocks.sftp.list.mockResolvedValueOnce(listEntries())
    fake.mocks.sftp.list.mockResolvedValueOnce([
      {
        name: 'hosts',
        path: '/etc/hosts',
        isDirectory: false,
        size: 12,
        modifyTime: 0
      }
    ])
    fake.mocks.sftp.chdir.mockResolvedValue('/etc')
    renderWithI18n(<SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />)
    await screen.findByText('docs')

    const input = screen.getByLabelText('Directory')
    const user = userEvent.setup()
    await user.clear(input)
    await user.type(input, '/etc')
    await user.keyboard('{Enter}')

    await waitFor(() => expect(fake.mocks.sftp.chdir).toHaveBeenCalledWith('s1', '/etc'))
    expect(await screen.findByText('hosts')).toBeInTheDocument()
    expect(screen.getByLabelText('Directory')).toHaveValue('/etc')
  })

  it('restores the current directory when Escape is pressed in the path field', async () => {
    await renderExpandedPanel()
    const input = screen.getByLabelText('Directory')
    const user = userEvent.setup()
    await user.clear(input)
    await user.type(input, '/tmp')
    await user.keyboard('{Escape}')

    expect(input).toHaveValue('/home/user')
  })

  it('restores the current directory when chdir from the path field fails', async () => {
    const fake = installFakeApi()
    fake.mocks.sftp.cwd.mockResolvedValue('/home/user')
    fake.mocks.sftp.list.mockResolvedValue(listEntries())
    fake.mocks.sftp.chdir.mockRejectedValue(new Error('no such file'))
    renderWithI18n(<SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />)
    await screen.findByText('docs')

    const input = screen.getByLabelText('Directory')
    const user = userEvent.setup()
    await user.clear(input)
    await user.type(input, '/does/not/exist')
    await user.keyboard('{Enter}')

    await waitFor(() => expect(fake.mocks.sftp.chdir).toHaveBeenCalledWith('s1', '/does/not/exist'))
    await waitFor(() => expect(input).toHaveValue('/home/user'))
    expect(await screen.findByText('no such file')).toBeInTheDocument()
    expect(screen.getByText('docs')).toBeInTheDocument()
  })

  it('toggle button reports expand/collapse intent', async () => {
    installFakeApi()
    const onToggle = vi.fn()
    renderWithI18n(
      <SftpPanel sessionId={null} connected={false} expanded={false} onToggle={onToggle} />
    )
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: /Files \(SFTP\)/ }))

    expect(onToggle).toHaveBeenCalledTimes(1)
  })

  it('links the collapse toggle to the region it controls', () => {
    installFakeApi()
    renderWithI18n(
      <SftpPanel sessionId={null} connected={false} expanded={false} onToggle={vi.fn()} />
    )

    const toggle = screen.getByRole('button', { name: /Files \(SFTP\)/ })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    const bodyId = toggle.getAttribute('aria-controls')
    expect(bodyId).toBeTruthy()
    expect(document.getElementById(bodyId as string)).toBeInTheDocument()
  })
})

describe('SftpPanel file drops (Wails native path)', () => {
  it('uploads native drop paths exactly once and suppresses the DOM drop fallback', async () => {
    const { fake } = await renderExpandedPanel()

    // Native drop: the component subscribed to files.onDrop at mount.
    expect(fake.mocks.files.onDrop).toHaveBeenCalledTimes(1)
    const nativeDrop = fake.mocks.files.onDrop.mock.calls[0][0]
    await act(async () => {
      nativeDrop(['C:\\local\\a.txt'])
    })
    await waitFor(() =>
      expect(fake.mocks.transfer.enqueueUpload).toHaveBeenCalledWith('s1', '/home/user', [
        'C:\\local\\a.txt'
      ])
    )
    expect(fake.mocks.transfer.enqueueUpload).toHaveBeenCalledTimes(1)

    // DOM drop fallback must be suppressed while files.onDrop exists — no
    // second upload even though the drop carries File objects. jsdom has no
    // DataTransfer constructor, so hand a minimal drop payload.
    const dataTransfer = {
      files: [new File(['content'], 'f.txt')],
      types: ['Files'],
      dropEffect: 'none'
    } as unknown as DataTransfer
    fireEvent.drop(document.querySelector('.sftp-panel-body') as HTMLElement, {
      dataTransfer
    })

    await waitFor(() => expect(fake.mocks.transfer.enqueueUpload).toHaveBeenCalledTimes(1))
  })

  it('unsubscribes native drop and transfer subscriptions on unmount', async () => {
    const { fake, unmount } = await renderExpandedPanel()
    const dropOff = fake.mocks.files.onDrop.mock.results[0].value
    const transferOff = fake.mocks.transfer.onTask.mock.results[0].value

    unmount()

    expect(dropOff).toHaveBeenCalledTimes(1)
    expect(transferOff).toHaveBeenCalledTimes(1)
  })

  it('falls back to DOM getPathForFile when native onDrop is unavailable', async () => {
    const { fake } = await renderExpandedPanel()
    delete (fake.api.files as { onDrop?: unknown }).onDrop
    const fakeFile = new File(['content'], 'f.txt')
    fake.mocks.files.getPathForFile.mockReturnValue('C:\\local\\f.txt')

    const dataTransfer = {
      files: [fakeFile],
      types: ['Files'],
      dropEffect: 'none'
    } as unknown as DataTransfer
    fireEvent.drop(document.querySelector('.sftp-panel-body') as HTMLElement, {
      dataTransfer
    })

    await waitFor(() =>
      expect(fake.mocks.transfer.enqueueUpload).toHaveBeenCalledWith('s1', '/home/user', [
        'C:\\local\\f.txt'
      ])
    )
  })

  it('shows error when DOM drop cannot resolve file path and onDrop is unavailable', async () => {
    const { fake } = await renderExpandedPanel()
    delete (fake.api.files as { onDrop?: unknown }).onDrop
    fake.mocks.files.getPathForFile.mockImplementation(() => {
      throw new Error('NOT_IMPLEMENTED')
    })

    const dataTransfer = {
      files: [new File(['content'], 'f.txt')],
      types: ['Files'],
      dropEffect: 'none'
    } as unknown as DataTransfer
    fireEvent.drop(document.querySelector('.sftp-panel-body') as HTMLElement, {
      dataTransfer
    })

    expect(
      await screen.findByText('Only files can be dropped (folders are not supported)')
    ).toBeInTheDocument()
    expect(fake.mocks.transfer.enqueueUpload).not.toHaveBeenCalled()
  })

  it('does not stop propagation on dragover and drop so window listeners receive them', async () => {
    await renderExpandedPanel()
    const target = document.querySelector('.sftp-panel-body') as HTMLElement

    let windowDragOverFired = false
    let windowDropFired = false
    const onWindowDragOver = (): void => {
      windowDragOverFired = true
    }
    const onWindowDrop = (): void => {
      windowDropFired = true
    }

    window.addEventListener('dragover', onWindowDragOver)
    window.addEventListener('drop', onWindowDrop)

    const dataTransfer = {
      files: [],
      types: ['Files'],
      dropEffect: 'none'
    } as unknown as DataTransfer

    fireEvent.dragOver(target, { dataTransfer })
    expect(windowDragOverFired).toBe(true)

    fireEvent.drop(target, { dataTransfer })
    expect(windowDropFired).toBe(true)

    window.removeEventListener('dragover', onWindowDragOver)
    window.removeEventListener('drop', onWindowDrop)
  })

  it('only refreshes directory when an upload task affects the current directory', async () => {
    const { fake } = await renderExpandedPanel()
    const listCallsBefore = fake.mocks.sftp.list.mock.calls.length

    // Different session
    emitTransferEvent(fake, uploadTask('t-other-session', { sessionId: 's-other' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore)

    // Download task (not upload)
    emitTransferEvent(
      fake,
      uploadTask('t-dl', {
        direction: 'download',
        remotePath: '/home/user/file.txt'
      })
    )
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore)

    // Upload to a different directory
    emitTransferEvent(fake, uploadTask('t-other-dir', { remotePath: '/var/log/file.txt' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore)

    // Upload to a sibling directory sharing a prefix
    emitTransferEvent(fake, uploadTask('t-prefix', { remotePath: '/home/user2/file.txt' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore)

    // Upload to a subdirectory is not a change to the displayed directory itself
    emitTransferEvent(fake, uploadTask('t-subdir', { remotePath: '/home/user/docs/file.txt' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore)

    // Upload to the current directory using the full remote file path
    emitTransferEvent(fake, uploadTask('t-match', { remotePath: '/home/user/file.txt' }))
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(listCallsBefore + 1))
  })

  it('keeps refreshing for missing or legacy directory remote paths', async () => {
    const { fake } = await renderExpandedPanel()
    const before = fake.mocks.sftp.list.mock.calls.length

    emitTransferEvent(fake, uploadTask('t-legacy', { remotePath: '/home/user' }))
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1))

    const missing = uploadTask('t-missing') as Partial<TransferTask>
    delete missing.remotePath
    emitTransferEvent(fake, missing as TransferTask)
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2))
  })

  it('matches upload file paths at the filesystem root only for root entries', async () => {
    const { fake } = await renderExpandedPanel('/')
    const before = fake.mocks.sftp.list.mock.calls.length

    emitTransferEvent(fake, uploadTask('t-nested', { remotePath: '/docs/file.txt' }))
    emitTransferEvent(fake, uploadTask('t-other', { remotePath: '/tmp/file.txt' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before)

    emitTransferEvent(fake, uploadTask('t-root', { remotePath: '/file.txt' }))
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1))
  })

  it('matches full upload file paths for a nested current directory', async () => {
    const { fake } = await renderExpandedPanel('/home/user/docs')
    const before = fake.mocks.sftp.list.mock.calls.length

    emitTransferEvent(fake, uploadTask('t-parent', { remotePath: '/home/user/file.txt' }))
    emitTransferEvent(fake, uploadTask('t-prefix', { remotePath: '/home/user/docs2/file.txt' }))
    emitTransferEvent(fake, uploadTask('t-deeper', { remotePath: '/home/user/docs/sub/file.txt' }))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before)

    emitTransferEvent(fake, uploadTask('t-match', { remotePath: '/home/user/docs/file.txt' }))
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1))
  })

  it('coalesces a burst of upload completions into one immediate and one trailing refresh', async () => {
    const { fake } = await renderExpandedPanel()
    const before = fake.mocks.sftp.list.mock.calls.length

    act(() => {
      emitTransferEvent(fake, uploadTask('u1', { remotePath: '/home/user/u1.txt' }))
      emitTransferEvent(fake, uploadTask('u2', { remotePath: '/home/user/u2.txt' }))
      emitTransferEvent(fake, uploadTask('u3', { remotePath: '/home/user/u3.txt' }))
    })

    // Three completions must not queue three redundant listings.
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2))
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2)
  })

  it('coalesces completions overlapping the trailing refresh without concurrent listings', async () => {
    const { fake } = await renderExpandedPanel()
    const before = fake.mocks.sftp.list.mock.calls.length
    const releases: Array<() => void> = []
    let activeLists = 0
    let maxActiveLists = 0
    fake.mocks.sftp.list.mockImplementation(async () => {
      activeLists += 1
      maxActiveLists = Math.max(maxActiveLists, activeLists)
      try {
        await new Promise<void>((resolve) => releases.push(resolve))
        return listEntries()
      } finally {
        activeLists -= 1
      }
    })

    // Leading refresh in flight.
    act(() => {
      emitTransferEvent(fake, uploadTask('u1', { remotePath: '/home/user/u1.txt' }))
    })
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1))
    expect(releases).toHaveLength(1)

    // Burst during leading refresh coalesces into one trailing pass.
    act(() => {
      emitTransferEvent(fake, uploadTask('u2', { remotePath: '/home/user/u2.txt' }))
      emitTransferEvent(fake, uploadTask('u3', { remotePath: '/home/user/u3.txt' }))
    })
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1)

    releases.shift()?.()
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2))
    expect(releases).toHaveLength(1)

    // More completions during the trailing refresh queue another single pass.
    act(() => {
      emitTransferEvent(fake, uploadTask('u4', { remotePath: '/home/user/u4.txt' }))
      emitTransferEvent(fake, uploadTask('u5', { remotePath: '/home/user/u5.txt' }))
    })
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2)

    releases.shift()?.()
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 3))
    expect(releases).toHaveLength(1)
    releases.shift()?.()
    await waitFor(() => expect(activeLists).toBe(0))

    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 3)
    expect(maxActiveLists).toBe(1)
  })

  it('ignores late upload refresh callbacks after the session changes', async () => {
    const { fake, rerender } = await renderExpandedPanel()
    const before = fake.mocks.sftp.list.mock.calls.length
    const pending: Array<{ sessionId: string; release: () => void }> = []
    fake.mocks.sftp.list.mockImplementation(async (sessionId) => {
      await new Promise<void>((resolve) => pending.push({ sessionId, release: resolve }))
      return listEntries()
    })

    act(() => {
      emitTransferEvent(fake, uploadTask('u1', { remotePath: '/home/user/u1.txt' }))
      emitTransferEvent(fake, uploadTask('u2', { remotePath: '/home/user/u2.txt' }))
    })
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 1))

    rerender(<SftpPanel sessionId="s2" connected expanded onToggle={vi.fn()} />)
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 2))
    const s2Initial = pending.findIndex((entry) => entry.sessionId === 's2')
    expect(s2Initial).toBeGreaterThanOrEqual(0)
    pending.splice(s2Initial, 1)[0]?.release()
    await screen.findByText('docs')

    const emitToCurrentSubscription = (payload: TransferTask): void => {
      const calls = fake.mocks.transfer.onTask.mock.calls
      const cb = calls[calls.length - 1]?.[0] as ((task: TransferTask) => void) | undefined
      if (!cb) throw new Error('no active transfer subscription')
      cb(payload)
    }

    // Start an active refresh cycle on the new session.
    act(() => {
      emitToCurrentSubscription(
        uploadTask('s2-u1', { sessionId: 's2', remotePath: '/home/user/s2-u1.txt' })
      )
    })
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 3))

    // Completing the stale s1 refresh must not alter the s2 cycle or queue a
    // trailing refresh for s1.
    const staleS1 = pending.findIndex((entry) => entry.sessionId === 's1')
    expect(staleS1).toBeGreaterThanOrEqual(0)
    act(() => {
      pending.splice(staleS1, 1)[0]?.release()
    })
    await act(async () => {
      await Promise.resolve()
      await Promise.resolve()
    })
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 3)

    // The s2 cycle is still active, so this completion coalesces to trailing.
    act(() => {
      emitToCurrentSubscription(
        uploadTask('s2-u2', { sessionId: 's2', remotePath: '/home/user/s2-u2.txt' })
      )
    })
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 3)

    const s2Leading = pending.findIndex((entry) => entry.sessionId === 's2')
    act(() => {
      pending.splice(s2Leading, 1)[0]?.release()
    })
    await waitFor(() => expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 4))
    expect(pending).toHaveLength(1)
    const s2Trailing = pending.findIndex((entry) => entry.sessionId === 's2')
    expect(s2Trailing).toBeGreaterThanOrEqual(0)
    act(() => {
      pending.splice(s2Trailing, 1)[0]?.release()
    })
    await act(async () => {
      await Promise.resolve()
      await Promise.resolve()
    })
    expect(fake.mocks.sftp.list.mock.calls.length).toBe(before + 4)
    expect(pending).toHaveLength(0)
  })
})

describe('SftpPanel context menu', () => {
  function row(name: string): HTMLElement {
    const el = screen.getByText(name).closest('li')
    if (!el) throw new Error(`row for "${name}" not found`)
    return el
  }

  it('opens file actions on right-click and has no inline action buttons', async () => {
    const { fake } = await renderExpandedPanel()
    fake.mocks.transfer.chooseDownloadTarget.mockResolvedValue('task-1')

    expect(screen.queryByRole('button', { name: 'Download' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Rename' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Delete' })).not.toBeInTheDocument()

    fireEvent.contextMenu(row('readme.md'))
    expect(screen.getByRole('menuitem', { name: 'Edit' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Download' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Rename' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeInTheDocument()

    fireEvent.click(screen.getByRole('menuitem', { name: 'Download' }))
    await waitFor(() =>
      expect(fake.mocks.transfer.chooseDownloadTarget).toHaveBeenCalledWith(
        's1',
        '/home/user/readme.md',
        'readme.md'
      )
    )
  })

  it('hides Edit and never reads binary files from the context menu', async () => {
    const fake = installFakeApi()
    fake.mocks.sftp.cwd.mockResolvedValue('/home/user')
    fake.mocks.sftp.list.mockResolvedValue([
      {
        name: 'photo.png',
        path: '/home/user/photo.png',
        isDirectory: false,
        size: 4096,
        modifyTime: 0
      }
    ])
    renderWithI18n(<SftpPanel sessionId="s1" connected expanded onToggle={vi.fn()} />)
    await screen.findByText('photo.png')

    fireEvent.contextMenu(row('photo.png'))
    expect(screen.queryByRole('menuitem', { name: 'Edit' })).not.toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Download' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('menuitem', { name: 'Download' }))

    await waitFor(() =>
      expect(fake.mocks.transfer.chooseDownloadTarget).toHaveBeenCalledWith(
        's1',
        '/home/user/photo.png',
        'photo.png'
      )
    )
    expect(fake.mocks.sftp.readText).not.toHaveBeenCalled()
  })

  it('omits Edit and Download for directories', async () => {
    await renderExpandedPanel()

    fireEvent.contextMenu(row('docs'))
    expect(screen.queryByRole('menuitem', { name: 'Edit' })).not.toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: 'Download' })).not.toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Rename' })).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeInTheDocument()
  })

  it('closes on an outside click without stealing the clicked control focus', async () => {
    await renderExpandedPanel()

    fireEvent.contextMenu(row('readme.md'))
    expect(screen.getByRole('menu')).toBeInTheDocument()
    expect(document.body.querySelector('[data-testid="sftp-context-menu"]')).not.toBeNull()
    expect(document.querySelector('.sftp-panel [data-testid="sftp-context-menu"]')).toBeNull()

    const path = screen.getByLabelText('Directory')
    await userEvent.click(path)
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
    expect(path).toHaveFocus()
  })

  it('returns focus to the file row after Escape', async () => {
    await renderExpandedPanel()
    const entry = row('readme.md')
    fireEvent.contextMenu(entry)
    await screen.findByRole('menu')
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
    await waitFor(() => expect(entry.querySelector('button')).toHaveFocus())
  })

  it('uses the latest right-clicked entry when selecting an action', async () => {
    const { fake } = await renderExpandedPanel()
    const prompt = vi.spyOn(window, 'prompt').mockReturnValue('renamed')
    fireEvent.contextMenu(row('readme.md'))
    fireEvent.contextMenu(row('docs'))
    expect(screen.getAllByRole('menu')).toHaveLength(1)
    expect(screen.queryByRole('menuitem', { name: 'Download' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('menuitem', { name: 'Rename' }))
    await waitFor(() =>
      expect(fake.mocks.sftp.rename).toHaveBeenCalledWith(
        's1',
        '/home/user/docs',
        '/home/user/renamed'
      )
    )
    prompt.mockRestore()
  })

  it('closes stale menus on session changes, collapse and disconnect', async () => {
    const { rerender } = await renderExpandedPanel()
    fireEvent.contextMenu(row('readme.md'))
    rerender(<SftpPanel sessionId="s2" connected expanded onToggle={vi.fn()} />)
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
    await screen.findByText('readme.md')
    fireEvent.contextMenu(row('readme.md'))
    rerender(<SftpPanel sessionId="s2" connected expanded={false} onToggle={vi.fn()} />)
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
    rerender(<SftpPanel sessionId="s2" connected expanded onToggle={vi.fn()} />)
    await screen.findByText('readme.md')
    fireEvent.contextMenu(row('readme.md'))
    rerender(<SftpPanel sessionId="s2" connected={false} expanded onToggle={vi.fn()} />)
    await waitFor(() => expect(screen.queryByRole('menu')).not.toBeInTheDocument())
  })
})
