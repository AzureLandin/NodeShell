import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'
import { inspectTs, type GoReport } from './ipc-contract-helpers'

/**
 * Cross-language IPC contract: Go is parsed with go/parser/go/ast and
 * reflect.StructTag (tests/contracts/ipc-go.go); TypeScript uses the real
 * compiler AST in ipc-contract-helpers.ts.
 */

const repoRoot = fileURLToPath(new URL('../../', import.meta.url))
const adapterPath = 'src/renderer/src/api/adapter.ts'
const sharedPath = 'src/shared/types.ts'
const errorPath = 'src/shared/ipc-error.ts'

function read(path: string): string {
  return readFileSync(resolve(repoRoot, path), 'utf8')
}

function readGoReport(): GoReport {
  const output = execFileSync('go', ['run', 'tests/contracts/ipc-go.go'], {
    cwd: repoRoot,
    encoding: 'utf8'
  })
  return JSON.parse(output) as GoReport
}

function sortedUnique(values: Iterable<string>): string[] {
  return [...new Set(values)].sort()
}

const go = readGoReport()
const shared = inspectTs(sharedPath, read(sharedPath))
const adapter = inspectTs(adapterPath, read(adapterPath))

describe('Wails binding names and arity', () => {
  const methods = new Map(go.methods.map((method) => [method.name, method]))

  it('finds exported *App methods and literal adapter bridge calls', () => {
    expect(methods.size).toBeGreaterThan(0)
    expect(adapter.bindings.length).toBeGreaterThan(0)
    expect(adapter.dynamicBindingCalls).toEqual([])
  })

  it('only calls binding methods that exist on *App', () => {
    const unknown = adapter.bindings
      .filter((call) => !methods.has(call.name))
      .map(
        (call) =>
          `${adapterPath}:${call.line} calls ${call.name}, but internal/app has no exported *App method`
      )
    expect(unknown).toEqual([])
  })

  it('passes the same number of arguments as the Go method parameters', () => {
    const mismatches = adapter.bindings.flatMap((call) => {
      const method = methods.get(call.name)
      if (!method || method.arity === call.arity) return []
      return [
        `${adapterPath}:${call.line} ${call.name} passes ${call.arity} argument(s); ${method.file}:${method.line} declares ${method.arity} parameter(s)`
      ]
    })
    expect(mismatches).toEqual([])
  })

  it('wires every exported *App method through the adapter (no orphan Wails bindings)', () => {
    const called = new Set(adapter.bindings.map((call) => call.name))
    const unwired = [...methods.values()]
      .filter((method) => !called.has(method.name))
      .map(
        (method) =>
          `${method.file}:${method.line} exported *App method ${method.name} is never called by adapter.ts`
      )
    expect(unwired).toEqual([])
  })
})

describe('IPC error codes', () => {
  const appErrorConsts = go.consts.filter(
    (constant) => constant.file === 'internal/apperror/apperror.go' && /^[A-Z]/.test(constant.name)
  )
  const goNames = appErrorConsts.map((constant) => constant.name).sort()
  const tsUnion = sortedUnique(shared.stringUnions.get('SshErrorCode') ?? [])
  const whitelist = sortedUnique(inspectTs(errorPath, read(errorPath)).sshCodes)

  it('matches Go apperror constants to the TypeScript SshErrorCode union', () => {
    expect(sortedUnique(appErrorConsts.map((constant) => constant.value))).toEqual(tsUnion)
  })

  it('keeps the TypeScript SshErrorCode union and SSH_CODES runtime whitelist in sync', () => {
    expect(whitelist).toEqual(tsUnion)
  })

  it('keeps Go knownCode() whitelisting every apperror constant', () => {
    expect(sortedUnique(go.knownCodes)).toEqual(goNames)
  })
})

describe('Wails event names', () => {
  const goEvents = sortedUnique(
    go.consts.filter((constant) => constant.name.startsWith('Event')).map((c) => c.value)
  )
  const tsEvents = sortedUnique(shared.ipc.values())

  it('matches Go Event* constants to IPC values in shared/types.ts', () => {
    expect(goEvents.length).toBeGreaterThan(0)
    const goSet = new Set(goEvents)
    const tsSet = new Set(tsEvents)
    expect({
      missingInTypes: goEvents.filter((event) => !tsSet.has(event)),
      missingInGo: tsEvents.filter((event) => !goSet.has(event))
    }).toEqual({ missingInTypes: [], missingInGo: [] })
  })

  it('subscribes the adapter to every shared IPC event', () => {
    const subscribed = adapter.eventSubscriptions.map((subscription) => {
      return (
        shared.ipc.get(subscription.key) ??
        `${adapterPath}:${subscription.line} references unknown IPC.${subscription.key}`
      )
    })
    expect(sortedUnique(subscribed)).toEqual(tsEvents)
  })
})

const dtoPairs: [tsName: string, goName: string][] = [
  ['AppError', 'sessions.AppError'],
  ['SessionDataEvent', 'sessions.DataEvent'],
  ['SessionClosedEvent', 'sessions.ClosedEvent'],
  ['SessionErrorEvent', 'sessions.ErrorEvent'],
  ['SftpTransferProgressEvent', 'sftpservice.ProgressEvent'],
  ['TransferTask', 'sftpservice.TransferTaskDTO'],
  ['MonitorUpdateEvent', 'monitor.UpdateEvent'],
  ['MonitorSnapshot', 'monitor.Snapshot'],
  ['AgentDeltaEvent', 'agent.DeltaEvent'],
  ['AgentToolEvent', 'agent.ToolEvent'],
  ['AgentDoneEvent', 'agent.DoneEvent'],
  ['AgentErrorEvent', 'agent.ErrorEvent'],
  ['PermissionAskEvent', 'permission.Request'],
  ['PermissionClosedEvent', 'permission.ClosedEvent'],
  ['TunnelListener', 'tunnel.Listener'],
  ['Tunnel', 'tunnel.Tunnel'],
  ['AgentProviderStatus', 'agentconfig.ProviderStatus'],
  ['AgentConfigStatus', 'agentconfig.Status'],
  ['AgentProviderInput', 'agentconfig.ProviderInput'],
  ['HostConfig', 'hosts.HostConfig'],
  ['AppSettings', 'settings.AppSettings'],
  ['McpRegistrationTargetStatus', 'mcpregistration.TargetStatus'],
  ['McpRegistrationResult', 'mcpregistration.Result'],
  ['McpManualConfig', 'mcpregistration.ManualConfig']
]

describe('IPC DTO fields', () => {
  const structs = new Map<string, GoReport['structs'][number]>()
  const duplicates: string[] = []
  for (const struct of go.structs) {
    const key = `${struct.packageName}.${struct.name}`
    if (structs.has(key)) duplicates.push(key)
    structs.set(key, struct)
  }

  it('has unambiguous Go struct names for lookup', () => {
    expect(duplicates).toEqual([])
  })

  for (const [tsName, goName] of dtoPairs) {
    it(`${tsName} matches Go ${goName}`, () => {
      const tsInterface = shared.interfaces.get(tsName)
      const goStruct = structs.get(goName)
      if (!tsInterface) throw new Error(`missing TypeScript interface ${tsName} in shared/types.ts`)
      if (!goStruct) throw new Error(`missing Go struct ${goName} under internal/`)

      const tsFields = new Set(tsInterface.keys())
      const goFields = new Map(goStruct.fields.map((field) => [field.jsonName, field]))
      expect({
        missingInTypes: [...goFields.keys()].filter((field) => !tsFields.has(field)).sort(),
        missingInGo: [...tsFields].filter((field) => !goFields.has(field)).sort()
      }).toEqual({ missingInTypes: [], missingInGo: [] })

      const optionalMismatches = [...goFields.values()]
        .filter((field) => field.optional && !tsInterface.get(field.jsonName))
        .map(
          (field) =>
            `${goStruct.file}: Go field ${field.goName} is json omitempty ("${field.jsonName}"), so ${tsName}.${field.jsonName} must be optional`
        )
      expect(optionalMismatches).toEqual([])
    })
  }
})
