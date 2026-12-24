import type { BackupEnvelope, BackupJobState } from '@/api/backup'

export const backupJobLabels: Record<BackupJobState, string> = {
  queued: '已排队', draining: '正在等待在途操作', snapshotting: '正在创建快照', packaging: '正在生成备份文件',
  ready: '可以下载', failed: '备份失败', skipped: '已跳过', interrupted: '作业中断',
  unavailable: '产物不可用', deleted: '产物已删除', expired: '产物已过期',
}

export const runningBackupStates: BackupJobState[] = ['queued', 'draining', 'snapshotting', 'packaging']

export const backupEnvelopeOptions = [
  { label: '密码加密', value: 'age-v1' }, { label: '明文', value: 'gzip' },
]

export const plainBackupRisk = '明文文件包含用户资料、下载 Token 和系统密钥。持有者可恢复已配置的定时备份密码，并可能解开使用同一密码的其他备份。'
export const encryptedBackupRisk = '能解密整站备份的人也能恢复其中已配置的定时备份密码，并可能解开使用同一密码的其他备份。'

export function backupEnvelopeLabel(envelope: BackupEnvelope) {
  return envelope === 'age-v1' ? '密码加密' : '明文'
}

export function backupTime(value: string, timeZone?: string) {
  const date = new Date(value)
  try { return date.toLocaleString('zh-CN', { timeZone, timeZoneName: 'short' }) }
  catch { return date.toLocaleString('zh-CN', { timeZone: 'UTC', timeZoneName: 'short' }) }
}

export function backupSize(bytes: number) {
  if (bytes < 1024) return `${bytes} B`
  const index = Math.min(3, Math.floor(Math.log(bytes) / Math.log(1024)))
  return `${(bytes / 1024 ** index).toFixed(1)} ${['B', 'KiB', 'MiB', 'GiB'][index]}`
}
