import type { AgentConfigStatus, AgentProviderStatus } from '../../../../shared/types'
import type { SelectGroup } from '../../ui/select'

export type ModelPick = { providerId: string; model: string }

export function encodePick(pick: ModelPick): string {
  return `${pick.providerId}::${pick.model}`
}

export function decodePick(value: string): ModelPick | null {
  const i = value.indexOf('::')
  if (i <= 0) return null
  const providerId = value.slice(0, i)
  const model = value.slice(i + 2)
  if (!providerId || !model) return null
  return { providerId, model }
}

export function usableProviders(status: AgentConfigStatus): AgentProviderStatus[] {
  return status.providers.filter((p) => p.hasKey && p.models.length > 0)
}

export function pickFromStatus(status: AgentConfigStatus, current?: ModelPick): ModelPick | null {
  const usable = usableProviders(status)
  const stillValid = (pick: ModelPick): boolean => {
    const p = usable.find((x) => x.id === pick.providerId)
    return Boolean(p?.models.includes(pick.model))
  }
  if (current && stillValid(current)) return current
  const fallback: ModelPick = {
    providerId: status.defaultProviderId,
    model: status.defaultModel
  }
  if (stillValid(fallback)) return fallback
  const first = usable[0]
  if (!first) return null
  return { providerId: first.id, model: first.models[0] }
}

export function modelGroups(status: AgentConfigStatus): SelectGroup[] {
  return usableProviders(status).map((p) => ({
    label: p.name,
    options: p.models.map((m) => ({
      value: encodePick({ providerId: p.id, model: m }),
      label: m
    }))
  }))
}
