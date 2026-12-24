// @vitest-environment jsdom
import type { ReactNode } from 'react'
import { I18nextProvider } from 'react-i18next'
import { act, renderHook, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import { useConnectionFlow } from '../../src/renderer/src/features/sessions'
import { useConfirmationQueue } from '../../src/renderer/src/app/use-confirmation-queue'
import { NotificationProvider } from '../../src/renderer/src/ui/notifications'
import type { HostConfig } from '../../src/shared/types'
import { deferred } from '../support/deferred'
import { createTestI18n, emitSessionEvent, installFakeApi } from '../support/helpers'

const host: HostConfig = {
  id: 'h1',
  name: 'Server',
  host: 'example.com',
  port: 22,
  username: 'azure',
  authMethod: 'privateKey',
  credentialsPrompted: false
}

function wrapper({ children }: { children: ReactNode }): React.JSX.Element {
  return (
    <I18nextProvider i18n={createTestI18n()}>
      <NotificationProvider>{children}</NotificationProvider>
    </I18nextProvider>
  )
}

describe('connection coordinator lifetime', () => {
  it('does not retry a host-key confirmation cancelled by application disposal', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect.mockRejectedValueOnce(
      new Error('NODESHELL_ERR:HOST_KEY_UNKNOWN:Unknown SHA256:example')
    )
    const refreshHosts = vi.fn(async () => [host])
    const view = renderHook(
      () => {
        const confirmation = useConfirmationQueue()
        const flow = useConnectionFlow({
          hosts: [host],
          refreshHosts,
          askConfirm: confirmation.ask,
          onConnectStart: vi.fn()
        })
        return { flow, confirmation }
      },
      { wrapper }
    )
    act(() => view.result.current.flow.connect(host))
    await waitFor(() => expect(view.result.current.confirmation.current).not.toBeNull())
    expect(view.result.current.flow.state.phase).toBe('confirming')
    view.unmount()
    await act(async () => undefined)
    expect(fake.mocks.sessions.connect).toHaveBeenCalledTimes(1)
    expect(refreshHosts).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.markPrompted).not.toHaveBeenCalled()
  })

  it('does not start credential work when a connect returns after disposal', async () => {
    const fake = installFakeApi()
    let resolve!: (value: { sessionId: string }) => void
    fake.mocks.sessions.connect.mockReturnValueOnce(
      new Promise((yes) => {
        resolve = yes
      })
    )
    const refreshHosts = vi.fn(async () => [host])
    const askConfirm = vi.fn(async () => true)
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )
    act(() => view.result.current.connect(host))
    const connect = view.result.current.connect
    view.unmount()
    await act(async () => resolve({ sessionId: 'late-session' }))
    connect(host)
    expect(fake.mocks.sessions.connect).toHaveBeenCalledTimes(1)
    expect(refreshHosts).not.toHaveBeenCalled()
    expect(askConfirm).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.save).not.toHaveBeenCalled()
  })

  it('accepts only one command while connecting and releases the coordinator after failure', async () => {
    const fake = installFakeApi()
    let reject!: (error: Error) => void
    fake.mocks.sessions.connect
      .mockReturnValueOnce(
        new Promise((_resolve, no) => {
          reject = no
        })
      )
      .mockRejectedValueOnce(new Error('NODESHELL_ERR:CANCELLED:Cancelled'))
    const onConnectStart = vi.fn()
    const { result } = renderHook(
      () =>
        useConnectionFlow({
          hosts: [host],
          refreshHosts: vi.fn(async () => [host]),
          askConfirm: vi.fn(async () => false),
          onConnectStart
        }),
      { wrapper }
    )
    act(() => {
      result.current.connect(host)
      result.current.connect(host)
    })
    expect(fake.mocks.sessions.connect).toHaveBeenCalledTimes(1)
    await act(async () => reject(new Error('NODESHELL_ERR:CANCELLED:Cancelled')))
    expect(result.current.state.phase).toBe('idle')
    await act(async () => result.current.connect(host))
    expect(fake.mocks.sessions.connect).toHaveBeenCalledTimes(2)
    expect(onConnectStart).toHaveBeenCalledTimes(2)
  })

  it('ignores deferred credential metadata after its exact session closes while another host session remains', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockResolvedValueOnce({ sessionId: 's2' })
    const secondMetadata = deferred<HostConfig[] | undefined>()
    let refreshCalls = 0
    const refreshHosts = vi.fn((): Promise<HostConfig[] | undefined> => {
      refreshCalls += 1
      if (refreshCalls === 1) return Promise.resolve([{ ...host, credentialsPrompted: true }])
      if (refreshCalls === 2) return secondMetadata.promise
      return Promise.resolve([host])
    })
    const askConfirm = vi.fn(async () => true)
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(refreshHosts).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(refreshHosts).toHaveBeenCalledTimes(2))
    await waitFor(() =>
      expect(view.result.current.session.sessions.map((item) => item.sessionId)).toEqual([
        's1',
        's2'
      ])
    )

    await act(async () => {
      await view.result.current.session.disconnect('s2')
    })
    expect(view.result.current.session.sessions.map((item) => item.sessionId)).toEqual(['s1'])

    await act(async () => {
      secondMetadata.resolve([{ ...host, credentialsPrompted: false }])
    })
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))
    expect(askConfirm).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.isAvailable).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.save).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.markPrompted).not.toHaveBeenCalled()
  })

  it('skips credential work when the session closes while metadata is pending and lets a later session prompt', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockResolvedValueOnce({ sessionId: 's2' })
    fake.mocks.credentials.isAvailable.mockResolvedValue(true)
    fake.mocks.credentials.save.mockResolvedValue(undefined)
    const pendingMetadata = deferred<HostConfig[] | undefined>()
    let refreshCalls = 0
    const refreshHosts = vi.fn((): Promise<HostConfig[] | undefined> => {
      refreshCalls += 1
      if (refreshCalls === 1) return pendingMetadata.promise
      return Promise.resolve([host])
    })
    const askConfirm = vi.fn(async () => true)
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(refreshHosts).toHaveBeenCalledTimes(1))
    expect(
      view.result.current.session.sessions.map((item) => [item.sessionId, item.status])
    ).toEqual([['s1', 'connected']])

    act(() => emitSessionEvent(fake, 'closed', { sessionId: 's1' }))
    expect(
      view.result.current.session.sessions.map((item) => [item.sessionId, item.status])
    ).toEqual([['s1', 'disconnected']])

    await act(async () => {
      pendingMetadata.resolve([{ ...host, credentialsPrompted: false }])
    })
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))
    expect(askConfirm).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.isAvailable).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.save).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.markPrompted).not.toHaveBeenCalled()

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(askConfirm).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(fake.mocks.credentials.save).toHaveBeenCalledWith('h1', {}))
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))
    expect(fake.mocks.credentials.markPrompted).not.toHaveBeenCalled()
  })

  it('saves credentials when the same-host connect and metadata resolve immediately', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockResolvedValueOnce({ sessionId: 's2' })
    fake.mocks.credentials.isAvailable.mockResolvedValue(true)
    fake.mocks.credentials.save.mockResolvedValue(undefined)
    const refreshHosts = vi
      .fn(async () => [host])
      .mockResolvedValueOnce([{ ...host, credentialsPrompted: true }])
    const askConfirm = vi.fn(async () => true)
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))
    act(() => view.result.current.connect(host))

    await waitFor(() => expect(fake.mocks.credentials.save).toHaveBeenCalledWith('h1', {}))
    expect(askConfirm).toHaveBeenCalledTimes(1)
    expect(fake.mocks.credentials.isAvailable).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))
  })

  it('clears the prompted guard when its session closes during credential confirmation', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockResolvedValueOnce({ sessionId: 's2' })
    fake.mocks.credentials.markPrompted.mockResolvedValue(undefined)
    const confirmation = deferred<boolean>()
    const askConfirm = vi.fn().mockReturnValueOnce(confirmation.promise).mockResolvedValue(false)
    const refreshHosts = vi.fn(async () => [host])
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(askConfirm).toHaveBeenCalledTimes(1))
    await act(async () => {
      await view.result.current.session.disconnect('s1')
    })
    await act(async () => {
      confirmation.resolve(true)
    })
    expect(fake.mocks.credentials.isAvailable).not.toHaveBeenCalled()
    expect(fake.mocks.credentials.save).not.toHaveBeenCalled()
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(askConfirm).toHaveBeenCalledTimes(2))
    await waitFor(() =>
      expect(fake.mocks.credentials.markPrompted).toHaveBeenCalledWith('h1', false)
    )
  })

  it('stops credential writes when its session closes while availability is pending', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockResolvedValueOnce({ sessionId: 's2' })
    const availability = deferred<boolean>()
    fake.mocks.credentials.isAvailable.mockReturnValueOnce(availability.promise)
    const askConfirm = vi.fn(async () => true)
    const refreshHosts = vi.fn(async () => [host])
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(fake.mocks.credentials.isAvailable).toHaveBeenCalledTimes(1))
    await act(async () => {
      await view.result.current.session.disconnect('s1')
    })
    await act(async () => {
      availability.resolve(true)
    })
    expect(fake.mocks.credentials.save).not.toHaveBeenCalled()
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))

    act(() => view.result.current.connect(host))
    await waitFor(() => expect(askConfirm).toHaveBeenCalledTimes(2))
  })

  it('retries a reconnect after host-key confirmation with acceptHostKey', async () => {
    const fake = installFakeApi()
    fake.mocks.sessions.connect
      .mockResolvedValueOnce({ sessionId: 's1' })
      .mockRejectedValueOnce(new Error('NODESHELL_ERR:HOST_KEY_UNKNOWN:Unknown SHA256:example'))
      .mockResolvedValueOnce({ sessionId: 's2' })
    const askConfirm = vi.fn(async () => true)
    const refreshHosts = vi.fn(async () => [{ ...host, credentialsPrompted: true }])
    const view = renderHook(
      () => useConnectionFlow({ hosts: [host], refreshHosts, askConfirm, onConnectStart: vi.fn() }),
      { wrapper }
    )

    act(() => view.result.current.connect(host))
    await waitFor(() =>
      expect(view.result.current.session.sessions.map((item) => item.sessionId)).toEqual(['s1'])
    )
    await waitFor(() => expect(view.result.current.state.phase).toBe('idle'))

    const target = view.result.current.session.sessions[0]!
    act(() => view.result.current.reconnect(target))
    await waitFor(() => expect(fake.mocks.sessions.connect).toHaveBeenCalledTimes(3))
    expect(fake.mocks.sessions.connect).toHaveBeenNthCalledWith(3, 'h1', { acceptHostKey: true })
    await waitFor(() =>
      expect(view.result.current.session.sessions.map((item) => item.sessionId)).toEqual(['s2'])
    )
    expect(fake.mocks.sessions.disconnect).toHaveBeenCalledWith('s1')
  })
})
