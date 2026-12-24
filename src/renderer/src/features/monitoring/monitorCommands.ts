import type { ElectronApi } from '../../../../shared/types'

interface MonitorCommandCallbacks {
  onSuccess?: () => void
  onError?: () => void
}

export type MonitorCommand =
  | ({ sessionId: string; title: string } & MonitorCommandCallbacks)
  | ({ sessionId: null } & MonitorCommandCallbacks)

export interface MonitorCommands {
  submit(command: MonitorCommand): void
}

const schedulers = new WeakMap<ElectronApi['monitor'], MonitorCommands>()

function commandKey(command: MonitorCommand): string {
  return command.sessionId === null ? '\0clear' : `${command.sessionId}\0${command.title}`
}

function createCommands(monitor: ElectronApi['monitor']): MonitorCommands {
  let inFlight = false
  let pending: MonitorCommand | null = null
  let lastConfirmed: string | null = null

  const drain = (): void => {
    if (inFlight) return
    const command = pending
    if (!command) return
    pending = null

    const key = commandKey(command)
    if (lastConfirmed === key) return

    inFlight = true
    let request: Promise<void>
    try {
      request = Promise.resolve(
        command.sessionId === null
          ? monitor.setActive(null)
          : monitor.setActive(command.sessionId, command.title)
      )
    } catch (error) {
      request = Promise.reject(error)
    }

    void request.then(
      () => {
        inFlight = false
        lastConfirmed = key
        command.onSuccess?.()
        drain()
      },
      () => {
        inFlight = false
        lastConfirmed = null
        command.onError?.()
        drain()
      }
    )
  }

  return {
    submit(command) {
      pending = command
      drain()
    }
  }
}

/** One latest-wins setActive queue shared by every panel using this api object. */
export function monitorCommandsFor(monitor: ElectronApi['monitor']): MonitorCommands {
  let commands = schedulers.get(monitor)
  if (!commands) {
    commands = createCommands(monitor)
    schedulers.set(monitor, commands)
  }
  return commands
}
