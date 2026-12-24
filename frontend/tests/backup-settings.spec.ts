import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { ApiError, http } from '@/api/request'
import * as api from '@/api/backup'
import BackupSettings from '@/components/settings/BackupSettings.vue'
import RecoveryTakeover from '@/components/settings/RecoveryTakeover.vue'
import ConfirmModal from '@/components/ConfirmModal.vue'

vi.mock('@/api/backup', async (original) => ({
  ...await original<typeof api>(),
  getBackupJobs: vi.fn(), getBackupArtifacts: vi.fn(), getBackupSchedule: vi.fn(), createBackup: vi.fn(),
  downloadBackupArtifact: vi.fn(), deleteBackup: vi.fn(), saveBackupSchedule: vi.fn(), previewBackupSchedule: vi.fn(),
  getTakeover: vi.fn(), activateTakeover: vi.fn(),
}))

enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())

const timestamp = '2026-12-24T03:00:00Z'
const plan: api.BackupSchedule = {
  enabled: false, cron: '0 3 * * *', timezone: 'UTC', retention_days: 7, envelope: 'age-v1',
  password_configured: true, state: 'disabled', backup_directory: { path: '/data/.backups', available: true },
}
const job: api.BackupJob = { id: 'job', state: 'ready', artifact_id: 'artifact', mode: 'online', envelope: 'age-v1', created_at: timestamp }
const artifact: api.BackupArtifact = {
  id: 'artifact', file_name: 'test.vpnbackup', envelope: 'age-v1', size: 1024, snapshot_at: timestamp, published_at: timestamp,
}

describe('管理端整站备份', () => {
  beforeEach(() => {
    for (const value of Object.values(api)) if (vi.isMockFunction(value)) value.mockReset()
    vi.mocked(api.getBackupJobs).mockResolvedValue({ list: [], total: 0 })
    vi.mocked(api.getBackupArtifacts).mockResolvedValue({ list: [], total: 0 })
    vi.mocked(api.getBackupSchedule).mockResolvedValue(plan)
  })

  it('默认在线加密，备份就绪后自动换票，失败后仍按原产物重试', async () => {
    const view = mount(BackupSettings, { props: { visible: true, takeoverRevision: 0 }, attachTo: document.body })
    await flushPromises()
    await view.findAll('button').find((b) => b.text() === '导出整站备份')!.trigger('click')
    await flushPromises()
    const modal = view.findAllComponents(ConfirmModal).find((item) => item.props('title') === '导出整站备份')!
    const password = new DOMWrapper(document.querySelector<HTMLInputElement>('#site-backup-password')!)
    const confirmation = new DOMWrapper(document.querySelector<HTMLInputElement>('#site-backup-confirmation')!)
    await password.setValue('synthetic-password')
    await confirmation.setValue('mismatch')
    modal.vm.$emit('confirm')
    await flushPromises()
    expect(api.createBackup).not.toHaveBeenCalled()
    await confirmation.setValue('synthetic-password')
    vi.mocked(api.createBackup).mockResolvedValue({ ...job, state: 'queued' })
    vi.mocked(api.getBackupJobs).mockResolvedValue({ list: [job], total: 1 })
    vi.mocked(api.getBackupArtifacts).mockResolvedValue({ list: [artifact], total: 1 })
    vi.mocked(api.downloadBackupArtifact).mockRejectedValueOnce(new ApiError(403, '下载交接须使用同源 HTTPS 入口'))
    modal.vm.$emit('confirm')
    modal.vm.$emit('confirm')
    await flushPromises()
    expect(api.createBackup).toHaveBeenCalledExactlyOnceWith({ mode: 'online', envelope: 'age-v1', password: 'synthetic-password' })
    expect(api.downloadBackupArtifact).toHaveBeenCalledExactlyOnceWith('artifact', expect.any(AbortSignal))
    expect(view.text()).toContain('下载交接须使用同源 HTTPS 入口')
    await view.findAll('button').find((b) => b.text() === '下载备份')!.trigger('click')
    await flushPromises()
    expect(api.downloadBackupArtifact).toHaveBeenLastCalledWith('artifact', expect.any(AbortSignal))
    expect(view.text()).toContain('已交给浏览器下载')
    expect(api.createBackup).toHaveBeenCalledTimes(1)
  })

  it('离页返回由服务器重读任务，展示维护结束且不重复发起下载', async () => {
    const view = mount(BackupSettings, { props: { visible: false, takeoverRevision: 0 } })
    expect(api.getBackupJobs).not.toHaveBeenCalled()
    vi.mocked(api.getBackupJobs).mockResolvedValue({ list: [{ ...job, mode: 'maintenance', state: 'packaging', resumed_at: timestamp }], total: 1 })
    await view.setProps({ visible: true })
    await flushPromises()
    expect(view.text()).toContain('正在生成备份文件')
    expect(view.text()).toContain('业务已恢复')
    await view.setProps({ visible: false })
    vi.mocked(api.getBackupJobs).mockResolvedValue({ list: [job], total: 1 })
    await view.setProps({ visible: true })
    await flushPromises()
    expect(view.text()).toContain('可以下载')
    expect(api.downloadBackupArtifact).not.toHaveBeenCalled()
  })

  it('编辑计划走服务端预览，保留密码且刷新不会盖掉草稿', async () => {
    const view = mount(BackupSettings, { props: { visible: true, takeoverRevision: 0 } })
    await flushPromises()
    vi.mocked(api.previewBackupSchedule).mockResolvedValue({ times: [timestamp] })
    await view.get('#backup-schedule-cron').setValue('15 3 * * *')
    await view.get('#backup-schedule-timezone').setValue('Asia/Shanghai')
    await view.findAll('button').find((b) => b.text() === '预览执行时间')!.trigger('click')
    await flushPromises()
    expect(api.previewBackupSchedule).toHaveBeenCalledWith('15 3 * * *', 'Asia/Shanghai')
    await view.findAll('button').find((b) => b.text() === '刷新备份状态')!.trigger('click')
    await flushPromises()
    expect(view.get<HTMLInputElement>('#backup-schedule-cron').element.value).toBe('15 3 * * *')
    vi.mocked(api.saveBackupSchedule).mockResolvedValue({ ...plan, cron: '15 3 * * *', timezone: 'Asia/Shanghai' })
    await view.get('[aria-label="定时备份"] form').trigger('submit')
    await flushPromises()
    expect(api.saveBackupSchedule).toHaveBeenCalledWith(expect.objectContaining({ cron: '15 3 * * *', password: undefined }))
    expect(view.text()).toContain('定时备份计划已保存')
  })

  it('原生下载只请求交接并使用返回的当前站点附件路径', async () => {
    const path = '/api/admin/settings/backups/artifacts/artifact/download'
    const post = vi.spyOn(http, 'post').mockResolvedValue({ download_url: path })
    let href = ''
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      href = this.getAttribute('href') ?? ''
    })
    const actual = await vi.importActual<typeof api>('@/api/backup')
    await actual.downloadBackupArtifact('artifact')
    expect(post).toHaveBeenCalledWith('/admin/settings/backups/artifacts/artifact/download-ticket', undefined, { signal: undefined })
    expect(href).toBe(path)
    post.mockResolvedValueOnce({ download_url: '//other.example/backup' })
    await expect(actual.downloadBackupArtifact('artifact')).rejects.toBeInstanceOf(ApiError)
    expect(click).toHaveBeenCalledTimes(1)
  })

  it('后台任务接管需确认，失败后可用同一操作重试', async () => {
    vi.mocked(api.getTakeover).mockResolvedValue({
      state: 'pending_takeover', pool_auto_sync: [{ id: 1, name: '合成素材池', sync_time_utc: '02:00' }],
      provider_traffic: { enabled: true, interval_minutes: 15 }, xray: { enabled: false, interval_minutes: 60 },
      backup_directory: { path: '/data/.backups', available: true }, backup_schedule: { ...plan, enabled: true },
    })
    vi.mocked(api.activateTakeover).mockRejectedValueOnce(new ApiError(0, '连接中断')).mockResolvedValue({ state: 'active' })
    const view = mount(RecoveryTakeover)
    await flushPromises()
    expect(view.text()).toContain('合成素材池')
    expect(view.text()).toContain('/data/.backups（可用）')
    await view.get('button').trigger('click')
    expect(api.activateTakeover).not.toHaveBeenCalled()
    view.findComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(view.text()).toContain('连接中断')
    await view.findAll('button').find((b) => b.text() === '启用后台任务')!.trigger('click')
    view.findComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(view.text()).toContain('已启用后台任务')
    expect(view.emitted('activated')).toHaveLength(1)
  })
})
