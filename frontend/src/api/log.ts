// api/log.ts：日志接口（Build3 Step 5）——访问日志查询/清空 + 实时日志流 SSE（R28-07I fetch/ReadableStream）
import { http } from './request'
import { appPath } from '@/utils/appPath'

export interface AccessLog {
  id: number
  user_id: number
  username: string
  user_email: string
  ip: string
  download_type: string
  platform: string
  platform_name: string
  resource_slug: string
  resource_name: string
  status: 'success' | 'fail'
  fail_reason: string
  created_at: string
}

export interface LogEntry {
  time: string
  level: string
  message: string
  attrs: string
}

// 分页列表保留 {list,total} 包裹（调用方取 list/total，R02-01）
export const queryAccessLogs = (q: { from: string; to: string; page: number; size: number }) =>
  http.get<any, { list: AccessLog[]; total: number }>('/admin/logs/access', { params: q })
export const clearAccessLogs = () => http.post('/admin/logs/access/clear')
// openLogStream 用 fetch 携带现有 Bearer 会话凭据连接管理员 SSE 路由；不再换取/传递查询 Token。
export async function openLogStream(signal?: AbortSignal): Promise<Response> {
  const token = localStorage.getItem('token')
  return fetch(appPath('/api/admin/logs/stream'), {
    method: 'GET',
    headers: token ? { Authorization: `Bearer ${token}` } : {},
    cache: 'no-store',
    signal,
  })
}

// --- 邮件发送日志（R32-02）---
export type MailActivityStatus = 'queued' | 'sending' | 'accepted' | 'failed'
export type MailResultStatus = 'accepted' | 'failed'
export type MailActivityKind =
  | 'welcome_local'
  | 'welcome_oidc'
  | 'approval_approved'
  | 'approval_rejected'
  | 'password_reset'
  | 'smtp_test'

export interface MailActiveRecord {
  id: number
  created_at: string
  started_at: string | null
  finished_at: string | null
  kind: MailActivityKind
  source: string
  user_id: number | null
  recipient_masked: string
  status: MailActivityStatus
  failure_stage: string | null
  queue_duration_ms: number | null
  send_duration_ms: number | null
}

export interface MailResultRecord {
  id: number
  kind: MailActivityKind
  source: string
  user_id: number | null
  recipient_masked: string
  result: MailResultStatus
  failure_stage: string | null
  recorded_at: string
}

export const queryMailLogs = (q: {
  page: number
  size: number
  kind?: MailActivityKind | ''
  status?: MailResultStatus | ''
}) => http.get<any, { list: MailResultRecord[]; total: number }>('/admin/logs/mail', { params: q })
export const queryActiveMail = () =>
  http.get<any, { list: MailActiveRecord[]; queued: number; sending: number }>('/admin/logs/mail/active')
export const clearMailLogs = () => http.post('/admin/logs/mail/clear')
