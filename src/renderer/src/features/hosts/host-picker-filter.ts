import type { HostConfig } from '../../../../shared/types'

/** Filter hosts by name, host or username; blank queries keep the original list. */
export function filterHostPickerHosts(hosts: HostConfig[], searchTerm: string): HostConfig[] {
  const query = searchTerm.trim().toLowerCase()
  if (!query) return hosts
  return hosts.filter(
    (host) =>
      host.name.toLowerCase().includes(query) ||
      host.host.toLowerCase().includes(query) ||
      host.username.toLowerCase().includes(query)
  )
}
