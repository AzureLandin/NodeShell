import { describe, expect, it } from 'vitest'
import type { AgentConfigStatus } from '../../src/shared/types'
import {
  decodePick,
  encodePick,
  modelGroups,
  pickFromStatus,
  usableProviders
} from '../../src/renderer/src/features/agent/agent-model'

const status: AgentConfigStatus = {
  configured: true,
  providers: [
    { id: 'p1', name: 'OpenAI', baseUrl: 'x', models: ['gpt-4o', 'gpt-4o-mini'], hasKey: true },
    { id: 'p2', name: 'Empty', baseUrl: 'x', models: [], hasKey: true },
    { id: 'p3', name: 'No key', baseUrl: 'x', models: ['claude'], hasKey: false },
    { id: 'p4', name: 'Anthropic', baseUrl: 'x', models: ['claude', 'haiku'], hasKey: true }
  ],
  defaultProviderId: 'p1',
  defaultModel: 'gpt-4o-mini'
}

describe('agent model selection', () => {
  it('round-trips provider/model picks and rejects malformed values', () => {
    const pick = { providerId: 'p1', model: 'gpt-4o' }
    expect(encodePick(pick)).toBe('p1::gpt-4o')
    expect(decodePick(encodePick(pick))).toEqual(pick)
    expect(decodePick('p1::model::with::separators')).toEqual({
      providerId: 'p1',
      model: 'model::with::separators'
    })
    for (const value of ['', 'p1', '::model', 'p1::']) {
      expect(decodePick(value)).toBeNull()
    }
  })

  it('lists only keyed providers with models, in order', () => {
    expect(usableProviders(status).map((p) => p.id)).toEqual(['p1', 'p4'])
  })

  it('keeps a still-valid pick before falling back to the default or first usable model', () => {
    expect(pickFromStatus(status, { providerId: 'p4', model: 'haiku' })).toEqual({
      providerId: 'p4',
      model: 'haiku'
    })
    expect(pickFromStatus(status, { providerId: 'p3', model: 'claude' })).toEqual({
      providerId: 'p1',
      model: 'gpt-4o-mini'
    })
    expect(pickFromStatus({ ...status, defaultProviderId: 'p3', defaultModel: 'claude' })).toEqual({
      providerId: 'p1',
      model: 'gpt-4o'
    })
    expect(pickFromStatus({ ...status, defaultProviderId: 'p1', defaultModel: 'retired' })).toEqual(
      { providerId: 'p1', model: 'gpt-4o' }
    )
    expect(
      pickFromStatus({ ...status, providers: status.providers.filter((p) => !p.hasKey) })
    ).toBeNull()
  })

  it('builds picker groups from usable providers only', () => {
    expect(modelGroups(status)).toEqual([
      {
        label: 'OpenAI',
        options: [
          { value: 'p1::gpt-4o', label: 'gpt-4o' },
          { value: 'p1::gpt-4o-mini', label: 'gpt-4o-mini' }
        ]
      },
      {
        label: 'Anthropic',
        options: [
          { value: 'p4::claude', label: 'claude' },
          { value: 'p4::haiku', label: 'haiku' }
        ]
      }
    ])
  })
})
