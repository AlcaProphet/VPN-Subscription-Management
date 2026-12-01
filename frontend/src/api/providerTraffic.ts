import { http } from './request'

export type ProviderTrafficStatus = 'waiting' | 'ok' | 'error'

export interface ProviderTrafficSample {
  remaining: number
  used?: number
  total?: number
  unit: string
  sampled_at: string
}

export interface ProviderTrafficPlatform {
  id: string
  label: string
  instance_label: string
  credential_label: string
  credential_scope: 'host' | 'account'
  metrics: { remaining: boolean; used: boolean; total: boolean }
}

export interface ProviderTrafficSite {
  enabled: boolean
  home_enabled: boolean
  interval_minutes: number
}

export interface ProviderTrafficSettings extends ProviderTrafficSite {
  available: boolean
  min_interval_minutes: number
  max_interval_minutes: number
  catalog: ProviderTrafficPlatform[]
  hosts: ProviderTrafficHost[]
  accounts: ProviderTrafficAccount[]
}

interface ProviderTrafficResult {
  status: ProviderTrafficStatus
  message?: string
  hint?: string
}

export interface ProviderTrafficHost {
  id: string
  provider: string
  revision: string
  name: string
  enabled: boolean
  instance_id: string
  half_remaining: boolean
  credential_configured: boolean
  account_id?: string
  status: ProviderTrafficStatus
  attempted_at?: string
  error_category?: string
  result: ProviderTrafficResult | null
  latest_success: ProviderTrafficSample | null
}

export interface ProviderTrafficAccount {
  id: string
  provider: string
  name: string
  revision: string
  credential_configured: boolean
}

export interface ProviderTrafficHomeRow {
  host_id: string
  name: string
  provider: string
  provider_label: string
  half_remaining: boolean
  status: ProviderTrafficStatus
  paused: boolean
  latest_success: ProviderTrafficSample | null
}

export interface ProviderTrafficHome {
  usage: ProviderTrafficHomeRow[]
}

export interface ProviderTrafficHostFields {
  name: string
  instance_id: string
  half_remaining: boolean
}

interface HostBinding extends ProviderTrafficHostFields {
  credential?: string
  account_id?: string
}

interface AccountFields {
  name: string
  credential: string
}

export interface ProviderTrafficTask {
  id: string
  host_id: string
  provider: string
  revision: string
  status: 'queued' | 'running' | 'succeeded' | 'failed' | 'discarded'
  result?: ProviderTrafficResult
  latest_success?: ProviderTrafficSample
}

const settingsPath = '/admin/settings/provider-traffic'
const writePath = `${settingsPath}/v2`
const hostPath = (provider: string, id: string) =>
  `${writePath}/hosts/${encodeURIComponent(provider)}/${encodeURIComponent(id)}`
const accountPath = `${writePath}/accounts/vps`

export const PROVIDER_TRAFFIC_POLL_INTERVAL_MS = 60_000

export const getHomeProviderTraffic = () =>
  http.get<unknown, ProviderTrafficHome>('/home/provider-traffic')

export const getProviderTrafficSettings = (signal?: AbortSignal) =>
  http.get<unknown, ProviderTrafficSettings>(settingsPath, { signal })

export const saveProviderTrafficSite = (payload: ProviderTrafficSite) =>
  http.put<unknown, ProviderTrafficSettings>(writePath, payload)

export const createProviderTrafficHost = (provider: string, payload: HostBinding) =>
  http.post<unknown, ProviderTrafficSettings>(`${writePath}/hosts/${encodeURIComponent(provider)}`, payload)

export const saveProviderTrafficHost = (provider: string, id: string, payload: HostBinding & { enabled: boolean; revision: string }) =>
  http.put<unknown, ProviderTrafficSettings>(hostPath(provider, id), payload)

export const deleteProviderTrafficHost = (provider: string, id: string, revision: string) =>
  http.delete<unknown, ProviderTrafficSettings>(hostPath(provider, id), { data: { revision } })

export const createProviderTrafficAccountWithHost = (payload: AccountFields & { host: ProviderTrafficHostFields }) =>
  http.post<unknown, ProviderTrafficSettings>(accountPath, payload)

export const saveProviderTrafficAccount = (id: string, payload: { name: string; revision: string; credential?: string }) =>
  http.put<unknown, ProviderTrafficSettings>(`${accountPath}/${encodeURIComponent(id)}`, payload)

export const deleteProviderTrafficAccount = (id: string, revision: string) =>
  http.delete<unknown, ProviderTrafficSettings>(`${accountPath}/${encodeURIComponent(id)}`, { data: { revision } })

export const refreshProviderTrafficHost = (provider: string, id: string, revision: string) =>
  http.post<unknown, ProviderTrafficTask>(`${hostPath(provider, id)}/refresh`, { revision })

export const getProviderTrafficTask = (task: ProviderTrafficTask, signal: AbortSignal) =>
  http.get<unknown, ProviderTrafficTask>(
    `${hostPath(task.provider, task.host_id)}/refresh/${encodeURIComponent(task.id)}`,
    { params: { revision: task.revision }, signal },
  )
