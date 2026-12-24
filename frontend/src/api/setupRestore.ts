import { http } from './request'

export type RestorePhase = 'authorized' | 'receiving' | 'validating' | 'needs_address' | 'needs_oidc' |
  'ready_to_commit' | 'switching' | 'succeeded' | 'rolled_back' | 'canceled' | 'expired'

export interface RestoreStatus {
  operation_id: string
  state: RestorePhase
  upload_limit_bytes: number
  business_ready: boolean
  error?: string
  addresses?: { frontend_url: string; login_base_url: string; callback_url: string }
}

export interface RestoreAddressChange {
  frontend_url: string
  callback_mode: 'keep' | 'derive' | 'explicit'
  callback_url: string
}

export const restoreSetupRoute = { path: '/setup', query: { restore: '1' } }
const path = '/setup/restore'

export function getRestoreAvailability(signal?: AbortSignal) {
  return http.get<never, { available: boolean }>(`${path}/availability`, { signal })
}

export function getRestoreStatus(signal?: AbortSignal) {
  return http.get<never, RestoreStatus>(`${path}/status`, { signal })
}

export function authorizeRestore(code: string) {
  return http.post(`${path}/authorize`, { code })
}

export function uploadRestore(file: File, password: string, signal: AbortSignal, progress: (loaded: number) => void) {
  const headers: Record<string, string> = { 'Content-Type': 'application/octet-stream' }
  if (password) {
    const bytes = new TextEncoder().encode(password)
    const binary = Array.from(bytes, (byte) => String.fromCharCode(byte)).join('')
    headers['X-Restore-Password'] = btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  }
  // 文件直接交给 XHR，保留上传进度与中止能力，由服务器限制传输时间。
  return http.post(`${path}/upload`, file, {
    headers, signal, adapter: 'xhr', timeout: 0, onUploadProgress: ({ loaded }) => progress(loaded),
  })
}

export function adjustRestoreAddress(change: RestoreAddressChange) {
  return http.put(`${path}/address`, change)
}

export function startRestoreOidc() {
  return http.post<never, { authorization_url: string }>(`${path}/oidc/start`)
}

export function commitRestore() {
  return http.post<never, { state: 'switching' }>(`${path}/commit`)
}

export function cancelRestore() {
  return http.post(`${path}/cancel`)
}

export async function detectBackupEnvelope(file: File): Promise<'age-v1' | 'gzip' | null> {
  const ageHeader = 'age-encryption.org/v1\n'
  const bytes = new Uint8Array(await file.slice(0, ageHeader.length).arrayBuffer())
  if (bytes[0] === 0x1f && bytes[1] === 0x8b) return 'gzip'
  if (new TextDecoder().decode(bytes) === ageHeader) return 'age-v1'
  return null
}
