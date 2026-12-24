import { describe, expect, it } from 'vitest'
import type { HostConfig } from '../../src/shared/types'
import { filterHostPickerHosts } from '../../src/renderer/src/features/hosts/host-picker-filter'

const hosts: HostConfig[] = [
  {
    id: 'h1',
    name: 'Web Server',
    host: 'web.example.com',
    port: 22,
    username: 'ubuntu',
    authMethod: 'password',
    credentialsSaved: true
  },
  {
    id: 'h2',
    name: 'Database Node',
    host: 'db.example.com',
    port: 2200,
    username: 'postgres',
    authMethod: 'privateKey'
  },
  {
    id: 'h3',
    name: 'Office SSH',
    host: '10.0.0.8',
    port: 22,
    username: 'Alice',
    authMethod: 'password'
  }
]

describe('host picker filtering', () => {
  it('keeps the original list for blank queries', () => {
    expect(filterHostPickerHosts(hosts, '')).toBe(hosts)
    expect(filterHostPickerHosts(hosts, '   \t')).toBe(hosts)
  })

  it('matches names, hosts and usernames case-insensitively', () => {
    expect(filterHostPickerHosts(hosts, 'web server').map((host) => host.id)).toEqual(['h1'])
    expect(filterHostPickerHosts(hosts, 'DB.EXAMPLE').map((host) => host.id)).toEqual(['h2'])
    expect(filterHostPickerHosts(hosts, 'alice').map((host) => host.id)).toEqual(['h3'])
  })

  it('trims the query, returns matches in source order and does not mutate hosts', () => {
    const snapshot = hosts.map((host) => ({ ...host }))
    expect(filterHostPickerHosts(hosts, '  EXAMPLE.com  ').map((host) => host.id)).toEqual([
      'h1',
      'h2'
    ])
    expect(filterHostPickerHosts(hosts, 'zzz')).toEqual([])
    expect(hosts).toEqual(snapshot)
  })
})
