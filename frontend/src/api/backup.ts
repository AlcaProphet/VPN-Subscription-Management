import { ApiError, http } from './request'
import { appPath } from '@/utils/appPath'

export type BackupEnvelope = 'age-v1' | 'gzip'
export type BackupMode = 'online' | 'maintenance'
export type BackupJobState = 'queued' | 'draining' | 'snapshotting' | 'packaging' | 'ready' |
  'failed' | 'skipped' | 'interrupted' | 'unavailable' | 'deleted' | 'expired'

export interface BackupJob {
  id: string
  state: BackupJobState
  mode: BackupMode
  envelope: BackupEnvelope
  created_at: string
  scheduled_for?: string
  snapshot_at?: string
  resumed_at?: string
  artifact_id?: string
  error?: string
}

export interface BackupArtifact {
  id: string
  file_name: string
  envelope: BackupEnvelope
  size: number
  snapshot_at: string
  published_at: string
  expires_at?: string
  scheduled_for?: string
}

interface History<T> {
  list: T[] | null
  total: number
  diagnostic?: string
  last_published_at?: string
}

interface BackupDirectory {
  path: string
  available: boolean
}

export interface BackupPlan {
  enabled: boolean
  cron: string
  timezone: string
  retention_days: number
  envelope: BackupEnvelope
}

export interface BackupPlanSettings extends BackupPlan {
  password_configured: boolean
}

export interface BackupSchedule extends BackupPlanSettings {
  state: 'disabled' | 'active' | 'pending_takeover'
  backup_directory: BackupDirectory
  last_run?: BackupJob
  next_run_at?: string
  diagnostic?: string
}

interface CollectionPlan {
  enabled: boolean
  interval_minutes: number
}

export interface TakeoverStatus {
  state: 'active' | 'pending_takeover'
  pool_auto_sync: { id: number; name: string; sync_time_utc: string }[] | null
  provider_traffic: CollectionPlan
  xray: CollectionPlan
  backup_directory: BackupDirectory
  backup_schedule: BackupPlanSettings
}

const path = '/admin/settings/backups'
const takeoverPath = '/admin/settings/recovery/takeover'

export function createBackup(request: { mode: BackupMode; envelope: BackupEnvelope; password?: string }) {
  return http.post<never, BackupJob>(`${path}/jobs`, request)
}

export function getBackupJobs(signal?: AbortSignal) {
  return http.get<never, History<BackupJob>>(`${path}/jobs`, { signal })
}

export function getBackupArtifacts(signal?: AbortSignal) {
  return http.get<never, History<BackupArtifact>>(`${path}/artifacts`, { signal })
}

export function deleteBackup(id: string) {
  return http.delete(`${path}/artifacts/${encodeURIComponent(id)}`)
}

export async function downloadBackupArtifact(id: string, signal?: AbortSignal) {
  const artifact = `${path}/artifacts/${encodeURIComponent(id)}`
  const ticket = await http.post<never, { download_url: string }>(`${artifact}/download-ticket`, undefined, { signal })
  if (signal?.aborted) return
  const destination = appPath(`/api${artifact}/download`)
  if (ticket.download_url !== destination) throw new ApiError(0, '下载入口与当前站点不一致，请刷新后重试')

  // 让浏览器消费附件路径上的 HttpOnly Cookie，下载走原生传输。
  const link = document.createElement('a')
  link.href = destination
  link.download = ''
  document.body.append(link)
  link.click()
  link.remove()
}

export function getBackupSchedule(signal?: AbortSignal) {
  return http.get<never, BackupSchedule>(`${path}/schedule`, { signal })
}

export function saveBackupSchedule(plan: BackupPlan & { password?: string }) {
  return http.put<never, BackupSchedule>(`${path}/schedule`, plan)
}

export function previewBackupSchedule(cron: string, timezone: string) {
  return http.post<never, { times: string[] }>(`${path}/schedule/preview`, { cron, timezone })
}

export function getTakeover() {
  return http.get<never, TakeoverStatus>(takeoverPath)
}

export function activateTakeover() {
  return http.post<never, { state: 'active' }>(takeoverPath, { confirm: true })
}
