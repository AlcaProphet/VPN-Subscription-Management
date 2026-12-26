// @vitest-environment-options {"url":"https://restore.example.org"}
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import SetupRestore from '@/components/SetupRestore.vue'
import ConfirmModal from '@/components/ConfirmModal.vue'
import { ApiError, http } from '@/api/request'
import * as api from '@/api/setupRestore'

vi.mock('@/api/setupRestore', async (original) => ({
  ...await original<typeof api>(),
  getRestoreAvailability: vi.fn(), getRestoreStatus: vi.fn(), authorizeRestore: vi.fn(),
  uploadRestore: vi.fn(), adjustRestoreAddress: vi.fn(), commitRestore: vi.fn(), cancelRestore: vi.fn(),
}))

enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())

const authorized: api.RestoreStatus = {
  operation_id: 'synthetic-operation', state: 'authorized', upload_limit_bytes: 128, business_ready: true,
}

function localFile(header: number[] | string, size: number) {
  const bytes = typeof header === 'string' ? new TextEncoder().encode(header) : new Uint8Array(header)
  const file = new File([new Uint8Array(size)], 'test.vpnbackup')
  const slice = vi.spyOn(file, 'slice').mockReturnValue({ arrayBuffer: async () => bytes.buffer } as Blob)
  return { file, slice }
}

describe('Setup 整站恢复', () => {
  beforeEach(() => {
    for (const value of Object.values(api)) if (vi.isMockFunction(value)) value.mockReset()
    vi.mocked(api.getRestoreStatus).mockResolvedValue(authorized)
    vi.mocked(api.getRestoreAvailability).mockResolvedValue({ available: true })
  })

  it('未授权只展示窗口信息，兑换后显示服务端限额并清除操作码', async () => {
    vi.mocked(api.getRestoreStatus).mockRejectedValueOnce(new ApiError(401, '操作授权无效'))
    const view = mount(SetupRestore, { props: { canReturn: true } })
    await flushPromises()
    expect(view.text()).toContain('恢复窗口已开启')
    expect(view.find('#restore-file').exists()).toBe(false)
    const code = 'a'.repeat(43)
    await view.find('#restore-code').setValue(code)
    await view.find('form').trigger('submit')
    await flushPromises()
    expect(api.authorizeRestore).toHaveBeenCalledWith(code)
    expect(view.find('#restore-code').exists()).toBe(false)
    expect(view.text()).toContain('128 字节')
    expect(localStorage.getItem(code)).toBeNull()
  })

  it('窗口已关闭仍可输入重新授权操作码查询终态', async () => {
    vi.mocked(api.getRestoreStatus).mockRejectedValueOnce(new ApiError(401, '操作授权无效'))
    vi.mocked(api.getRestoreAvailability).mockResolvedValue({ available: false })
    const view = mount(SetupRestore, { props: { canReturn: false } })
    await flushPromises()
    expect(view.find('#restore-code').exists()).toBe(false)
    await view.findAll('button').find((button) => button.text() === '重新授权已有操作')!.trigger('click')
    expect(view.find('#restore-code').exists()).toBe(true)
  })

  it('拒绝超限文件，只读文件头，明文隐藏密码字段', async () => {
    const view = mount(SetupRestore, { props: { canReturn: true } })
    await flushPromises()
    const picker = view.find('#restore-file')
    const oversized = localFile([0x1f, 0x8b], 129)
    const plain = localFile([0x1f, 0x8b], 100)
    Object.defineProperty(picker.element, 'files', { value: [oversized.file], configurable: true })
    await picker.trigger('change')
    expect(oversized.slice).not.toHaveBeenCalled()
    expect(view.text()).toContain('文件超过当前目标的上传上限')
    Object.defineProperty(picker.element, 'files', { value: [plain.file] })
    await picker.trigger('change')
    await flushPromises()
    expect(plain.slice).toHaveBeenCalledWith(0, 22)
    expect(view.find('#restore-file-password').exists()).toBe(false)
    const upload = view.findAll('button').find((button) => button.text() === '上传并预检')!
    await upload.trigger('click')
    await flushPromises()
    expect(api.uploadRestore).toHaveBeenCalledWith(plain.file, '', expect.any(AbortSignal), expect.any(Function))
  })

  it('加密包上传发送一次密码，并按操作状态显示预检结果', async () => {
    const age = localFile('age-encryption.org/v1\n', 100)
    const view = mount(SetupRestore, { props: { canReturn: true } })
    await flushPromises()
    vi.mocked(api.getRestoreStatus).mockResolvedValue({ ...authorized, state: 'needs_address' })
    const picker = view.find('#restore-file')
    Object.defineProperty(picker.element, 'files', { value: [age.file] })
    await picker.trigger('change')
    await flushPromises()
    await view.find('#restore-file-password').setValue('synthetic-password')
    await view.findAll('button').find((button) => button.text() === '上传并预检')!.trigger('click')
    await flushPromises()
    expect(api.uploadRestore).toHaveBeenCalledWith(age.file, 'synthetic-password', expect.any(AbortSignal), expect.any(Function))
    expect(view.find('#restore-file-password').exists()).toBe(false)
    expect(view.text()).toContain('需要修正站点地址')
  })

  it('直接传文件给大文件请求，密码使用无填充 base64url 请求头', async () => {
    const post = vi.spyOn(http, 'post').mockResolvedValue(null)
    const plain = localFile([0x1f, 0x8b], 100)
    const signal = new AbortController().signal
    await vi.importActual<typeof api>('@/api/setupRestore').then((api) => api.uploadRestore(plain.file, '中文', signal, vi.fn()))
    expect(post).toHaveBeenCalledWith('/setup/restore/upload', plain.file, expect.objectContaining({
      timeout: 0, adapter: 'xhr', signal,
      headers: { 'Content-Type': 'application/octet-stream', 'X-Restore-Password': '5Lit5paH' },
    }))
    expect(plain.slice).not.toHaveBeenCalled()
  })

  it('取消后清除旧包提示，同一浏览器可用新窗口操作码继续恢复', async () => {
    const oldArchiveError = '旧版整站备份需先通过对应版本恢复，再生成新版备份'
    vi.mocked(api.getRestoreStatus)
      .mockResolvedValueOnce({ ...authorized, error: oldArchiveError })
      .mockResolvedValue({ ...authorized, state: 'canceled', upload_limit_bytes: 0, error: oldArchiveError })
    vi.mocked(api.getRestoreAvailability).mockResolvedValueOnce({ available: false })
    const view = mount(SetupRestore, { props: { canReturn: true } })
    await flushPromises()
    expect(view.text()).toContain(oldArchiveError)
    await view.findAll('button').find((button) => button.text() === '取消恢复')!.trigger('click')
    view.findComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(api.cancelRestore).toHaveBeenCalledOnce()
    expect(view.text()).toContain('恢复已取消')
    expect(view.text()).not.toContain(oldArchiveError)
    expect(view.find('#restore-code').exists()).toBe(false)
    await view.findAll('button').find((button) => button.text() === '刷新恢复状态')!.trigger('click')
    await flushPromises()
    expect(view.text()).toContain('恢复已取消')
    const newCode = 'b'.repeat(43)
    await view.find('#restore-code').setValue(newCode)
    vi.mocked(api.getRestoreStatus).mockResolvedValue({ ...authorized, operation_id: 'new-operation' })
    await view.find('form').trigger('submit')
    await flushPromises()
    expect(api.authorizeRestore).toHaveBeenCalledWith(newCode)
    expect(view.text()).toContain('已授权，等待上传')
    expect(view.text()).not.toContain('恢复已取消')
  })

  it('提交响应丢失后只查询原操作，持久成功且业务就绪才开放登录', async () => {
    vi.mocked(api.getRestoreStatus)
      .mockResolvedValueOnce({ ...authorized, state: 'ready_to_commit' })
      .mockResolvedValueOnce({ ...authorized, state: 'switching', business_ready: false })
      .mockResolvedValueOnce({ ...authorized, state: 'succeeded', business_ready: false })
      .mockResolvedValue({ ...authorized, state: 'succeeded' })
    vi.mocked(api.commitRestore).mockRejectedValue(new ApiError(0, '网络异常'))
    const view = mount(SetupRestore, { props: { canReturn: true } })
    await flushPromises()
    await view.findAll('button').find((button) => button.text() === '提交恢复')!.trigger('click')
    view.findComponent(ConfirmModal).vm.$emit('confirm')
    view.findComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(api.commitRestore).toHaveBeenCalledTimes(1)
    expect(view.text()).toContain('正在切换业务数据')
    await view.findAll('button').find((button) => button.text() === '刷新恢复状态')!.trigger('click')
    await flushPromises()
    expect(view.text()).not.toContain('恢复完成')
    await view.findAll('button').find((button) => button.text() === '刷新恢复状态')!.trigger('click')
    await flushPromises()
    expect(view.text()).toContain('恢复完成')
    await view.findAll('button').find((button) => button.text() === '前往登录')!.trigger('click')
    expect(view.emitted('login')).toHaveLength(1)
  })
})
