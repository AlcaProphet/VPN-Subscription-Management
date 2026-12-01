import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount, type DOMWrapper, type VueWrapper } from '@vue/test-utils'
import { Select } from 'ant-design-vue'
import { createPinia, setActivePinia } from 'pinia'
import { ApiError } from '@/api/request'
import * as api from '@/api/providerTraffic'
import AppSelect from '@/components/AppSelect.vue'
import ProviderTrafficCard from '@/components/ProviderTrafficCard.vue'
import ProviderTrafficSettings from '@/components/settings/ProviderTrafficSettings.vue'
import ConfirmModal from '@/components/ConfirmModal.vue'
import { Notify } from '@/components/Notify'
import { useSystemStore } from '@/stores/system'

vi.mock('@/components/Notify', () => ({
  Notify: { success: vi.fn(), warning: vi.fn(), error: vi.fn() },
}))

vi.mock('@/api/providerTraffic', async (original) => {
  const actual = await original<typeof api>()
  return {
    ...actual,
    getHomeProviderTraffic: vi.fn(),
    getProviderTrafficSettings: vi.fn(),
    saveProviderTrafficSite: vi.fn(),
    createProviderTrafficHost: vi.fn(),
    saveProviderTrafficHost: vi.fn(),
    deleteProviderTrafficHost: vi.fn(),
    createProviderTrafficAccountWithHost: vi.fn(),
    saveProviderTrafficAccount: vi.fn(),
    deleteProviderTrafficAccount: vi.fn(),
    refreshProviderTrafficHost: vi.fn(),
    getProviderTrafficTask: vi.fn(),
  }
})

enableAutoUnmount(afterEach)
afterEach(() => vi.useRealTimers())

const sampledAt = '2026-11-30T02:15:00Z'
const sample = { remaining: 0, used: 15, total: 15, unit: 'GiB', sampled_at: sampledAt }
const kiwi: api.ProviderTrafficPlatform = {
  id: 'kiwivm', label: 'Bandwagon', instance_label: 'VEID', credential_label: 'API Key',
  credential_scope: 'host', metrics: { remaining: true, used: true, total: true },
}
const vps: api.ProviderTrafficPlatform = {
  id: 'vps', label: 'V.PS', instance_label: 'Service ID', credential_label: 'Refresh Token',
  credential_scope: 'account', metrics: { remaining: true, used: false, total: false },
}
const host: api.ProviderTrafficHost = {
  id: 'kiwi-1', provider: 'kiwivm', revision: 'rev1', name: '台北', enabled: true, instance_id: '123',
  half_remaining: false, credential_configured: true, status: 'ok', result: null, latest_success: sample,
}
const account: api.ProviderTrafficAccount = {
  id: 'acct-a', provider: 'vps', name: '账号 A', revision: 'acct-rev', credential_configured: true,
}
const vpsHost: api.ProviderTrafficHost = {
  ...host, id: 'vps-1', provider: 'vps', name: '东京', instance_id: '555', account_id: account.id,
  latest_success: { remaining: 5, unit: 'GB', sampled_at: sampledAt },
}
const task: api.ProviderTrafficTask = {
  id: 'task1', host_id: host.id, provider: host.provider, revision: host.revision, status: 'queued',
}

function settings(patch: Partial<api.ProviderTrafficSettings> = {}): api.ProviderTrafficSettings {
  return {
    available: true, enabled: false, home_enabled: false, interval_minutes: 15,
    min_interval_minutes: 5, max_interval_minutes: 1440, catalog: [kiwi, vps], hosts: [], accounts: [],
    ...patch,
  }
}

function homeRow(patch: Partial<api.ProviderTrafficHomeRow> = {}): api.ProviderTrafficHomeRow {
  return {
    host_id: host.id, name: host.name, provider: kiwi.id, provider_label: kiwi.label,
    half_remaining: false, status: 'ok', paused: false, latest_success: sample, ...patch,
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((done) => { resolve = done })
  return { promise, resolve }
}

function button(scope: { findAll: (selector: string) => DOMWrapper<Element>[] }, text: string) {
  const found = scope.findAll('button').find((item) => item.text().replace(/\s/g, '') === text)
  if (!found) throw new Error(`找不到按钮 ${text}`)
  return found
}

function select(wrapper: VueWrapper, id: string) {
  const control = wrapper.findAllComponents(AppSelect).find(({ vm }) => vm.$attrs.id === id)
  if (!control) throw new Error(`找不到选择器 ${id}`)
  return control.getComponent(Select)
}

async function openSettings(data = settings()) {
  vi.mocked(api.getProviderTrafficSettings).mockResolvedValue(data)
  const wrapper = mount(ProviderTrafficSettings)
  await flushPromises()
  return wrapper
}

async function tick(milliseconds: number) {
  await vi.advanceTimersByTimeAsync(milliseconds)
  await flushPromises()
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.resetAllMocks()
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  vi.mocked(api.getHomeProviderTraffic).mockResolvedValue({ usage: [] })
})

describe('成员首页云服务商流量', () => {
  it('按服务端顺序分组，保留同组多台主机、零值、原时间、单位及折半说明', async () => {
    vi.mocked(api.getHomeProviderTraffic).mockResolvedValue({ usage: [
      homeRow({ host_id: vpsHost.id, name: vpsHost.name, provider: vps.id, provider_label: vps.label, latest_success: vpsHost.latest_success }),
      homeRow({ half_remaining: true }),
      homeRow({ host_id: 'kiwi-2', name: '台北二', status: 'waiting', latest_success: null }),
    ] })
    const wrapper = mount(ProviderTrafficCard)
    await flushPromises()
    expect(wrapper.findAll('h3').map((item) => item.text())).toEqual(['V.PS', 'Bandwagon'])
    expect(wrapper.get('section[aria-label="Bandwagon"]').text()).toContain('台北二')
    expect(wrapper.text()).toContain('等待采集')
    expect(wrapper.text()).toContain('估算可用余量（50%）')
    expect(wrapper.text()).toContain('0.00 GiB')
    expect(wrapper.text()).toContain('已用 15.00 GiB')
    expect(wrapper.text()).toContain('总量 15.00 GiB')
    expect(wrapper.get('section[aria-label="V.PS"]').text()).toContain('5.00 GB')
    expect(wrapper.get('section[aria-label="V.PS"]').text()).not.toContain('已用')
    expect(wrapper.get('time').attributes('datetime')).toBe(sampledAt)
  })

  it('首次失败没有数值，刷新失败与暂停保留上次成功；关闭展示立即隐藏', async () => {
    vi.mocked(api.getHomeProviderTraffic)
      .mockResolvedValueOnce({ usage: [homeRow({ status: 'error', latest_success: null })] })
      .mockResolvedValueOnce({ usage: [homeRow({ status: 'error' })] })
      .mockResolvedValueOnce({ usage: [homeRow({ status: 'error', paused: true })] })
      .mockResolvedValue({ usage: [] })
    const wrapper = mount(ProviderTrafficCard)
    await flushPromises()
    expect(wrapper.text()).toContain('采集失败')
    expect(wrapper.find('time').exists()).toBe(false)
    await tick(60_000)
    expect(wrapper.text()).toContain('更新失败')
    expect(wrapper.text()).toContain('上次成功')
    expect(wrapper.get('time').attributes('datetime')).toBe(sampledAt)
    await tick(60_000)
    expect(wrapper.text()).toContain('采集已暂停')
    expect(wrapper.text()).toContain('0.00 GiB')
    expect(wrapper.get('time').attributes('datetime')).toBe(sampledAt)
    await tick(60_000)
    expect(wrapper.find('#provider-traffic-home').exists()).toBe(false)
    wrapper.unmount()
    await tick(60_000)
    expect(api.getHomeProviderTraffic).toHaveBeenCalledTimes(4)
  })

  it('首页读取失败可以恢复，迟到的旧读不覆盖更新结果', async () => {
    const old = deferred<api.ProviderTrafficHome>()
    vi.mocked(api.getHomeProviderTraffic)
      .mockRejectedValueOnce(new Error('network'))
      .mockReturnValueOnce(old.promise)
      .mockResolvedValue({ usage: [homeRow({ name: '最新主机' })] })
    const wrapper = mount(ProviderTrafficCard)
    await flushPromises()
    expect(wrapper.text()).toContain('服务器余量读取失败')
    await tick(120_000)
    old.resolve({ usage: [homeRow({ name: '旧主机' })] })
    await flushPromises()
    expect(wrapper.text()).toContain('最新主机')
    expect(wrapper.text()).not.toContain('旧主机')
  })
})

describe('管理端云服务商流量', () => {
  it('按服务端目录渲染平台与字段，保存停用后另行启用并自动显示首次结果', async () => {
    const platform = { ...kiwi, label: '测试平台', instance_label: '实例编号' }
    const initial = settings({ enabled: true, catalog: [platform] })
    const stopped = { ...host, enabled: false, status: 'waiting' as const, latest_success: null }
    const pending = { ...stopped, revision: 'rev2', enabled: true }
    const wrapper = await openSettings(initial)
    vi.mocked(api.createProviderTrafficHost).mockResolvedValue({ ...initial, hosts: [stopped] })
    vi.mocked(api.saveProviderTrafficHost).mockResolvedValue({ ...initial, hosts: [pending] })
    expect(wrapper.get('[aria-labelledby="provider-traffic-hosts-title"]').text()).toContain('未启动，待添加')
    expect(wrapper.find('section[aria-label="测试平台"]').exists()).toBe(false)
    await button(wrapper, '添加主机').trigger('click')
    const add = wrapper.get('.provider-traffic-add')
    expect(select(wrapper, 'provider-traffic-platform').text()).toContain('测试平台')
    expect(button(add, '保存').attributes('type')).toBe('submit')
    await add.get('input[aria-label="显示名称"]').setValue(host.name)
    await add.get('input[aria-label="实例编号"]').setValue('0123')
    await add.trigger('submit')
    expect(add.text()).toContain('正十进制整数')
    await add.get('input[aria-label="实例编号"]').setValue(host.instance_id)
    await add.trigger('submit')
    expect(add.text()).toContain('请输入 API Key')
    await add.get('input[aria-label="API Key"]').setValue('synthetic-key')
    await add.trigger('submit')
    await flushPromises()
    expect(api.createProviderTrafficHost).toHaveBeenCalledExactlyOnceWith('kiwivm', {
      name: host.name, instance_id: host.instance_id, half_remaining: false, credential: 'synthetic-key',
    })
    const row = wrapper.get('.provider-traffic-row')
    expect(wrapper.get('section[aria-label="测试平台"]').find('.provider-traffic-row').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('未启动，待添加')
    expect(row.text()).toContain('已停用')
    expect(button(row, '立即采集').attributes('disabled')).toBeDefined()
    expect((row.get('input[aria-label="API Key"]').element as HTMLInputElement).value).toBe('')
    await row.get('button[aria-label="启用主机采集"]').trigger('click')
    await button(row, '保存主机').trigger('click')
    await flushPromises()
    expect(api.saveProviderTrafficHost).toHaveBeenCalledExactlyOnceWith('kiwivm', host.id, {
      name: host.name, instance_id: host.instance_id, half_remaining: false, enabled: true, revision: host.revision,
    })
    expect(row.text()).toContain('等待采集')
    vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({ ...initial, hosts: [{ ...host, revision: 'rev2' }] })
    await tick(1_500)
    expect(row.text()).toContain('0.00 GiB')
    expect(api.refreshProviderTrafficHost).not.toHaveBeenCalled()
  })

  it('可从同一入口新建 V.PS 账号与首台主机，或为第二台选择已有账号', async () => {
    const state = settings({ hosts: [vpsHost], accounts: [account] })
    const wrapper = await openSettings(settings())
    vi.mocked(api.createProviderTrafficAccountWithHost).mockResolvedValue(state)
    vi.mocked(api.createProviderTrafficHost).mockResolvedValue(state)
    await button(wrapper, '添加主机').trigger('click')
    const add = wrapper.get('.provider-traffic-add')
    const platform = select(wrapper, 'provider-traffic-platform')
    platform.vm.$emit('update:value', 'vps')
    platform.vm.$emit('change', 'vps')
    await flushPromises()
    await add.get('input[aria-label="显示名称"]').setValue('东京')
    await add.get('input[aria-label="Service ID"]').setValue('555')
    await add.get('input[aria-label="账号名称"]').setValue(account.name)
    await add.get('input[aria-label="Refresh Token"]').setValue('synthetic-refresh')
    await add.trigger('submit')
    await flushPromises()
    expect(api.createProviderTrafficAccountWithHost).toHaveBeenCalledExactlyOnceWith({
      name: account.name, credential: 'synthetic-refresh', host: { name: '东京', instance_id: '555', half_remaining: false },
    })
    expect(wrapper.get('[aria-labelledby="provider-traffic-accounts-vps"]').text()).toContain('关联主机：东京')
    expect(wrapper.find('section[aria-label="Bandwagon"]').exists()).toBe(false)
    expect(select(wrapper, `provider-traffic-bound-account-${vpsHost.id}`).text()).toContain(account.name)
    expect(button(wrapper, '删除账号').attributes('disabled')).toBeDefined()

    await button(wrapper, '添加主机').trigger('click')
    const second = wrapper.get('.provider-traffic-add')
    await second.get('input[aria-label="显示名称"]').setValue('大阪')
    const secondPlatform = select(wrapper, 'provider-traffic-platform')
    secondPlatform.vm.$emit('update:value', 'vps')
    secondPlatform.vm.$emit('change', 'vps')
    await flushPromises()
    await second.get('input[aria-label="Service ID"]').setValue('556')
    await second.get('button[aria-label="新主机余量折半"]').trigger('click')
    select(wrapper, 'provider-traffic-add-account').vm.$emit('update:value', account.id)
    await second.trigger('submit')
    await flushPromises()
    expect(api.createProviderTrafficHost).toHaveBeenCalledExactlyOnceWith('vps', {
      name: '大阪', instance_id: '556', half_remaining: true, account_id: account.id,
    })
  })

  it('独立保存采集和首页开关，校验整分钟范围，保留其他草稿', async () => {
    const wrapper = await openSettings(settings({ hosts: [host] }))
    const row = wrapper.get('.provider-traffic-row')
    await row.get('input[aria-label="显示名称"]').setValue('未保存名称')
    await wrapper.get('button[aria-label="成员首页展示"]').trigger('click')
    const minutes = wrapper.get('input[aria-label="采集周期（分钟）"]')
    await minutes.setValue('4.5')
    await button(wrapper, '保存采集设置').trigger('click')
    expect(wrapper.text()).toContain('须为 5–1440 分钟的整数')
    expect(api.saveProviderTrafficSite).not.toHaveBeenCalled()
    await minutes.setValue('1440')
    vi.mocked(api.saveProviderTrafficSite).mockResolvedValue(settings({ hosts: [host], home_enabled: true, interval_minutes: 1440 }))
    await button(wrapper, '保存采集设置').trigger('click')
    await flushPromises()
    expect(api.saveProviderTrafficSite).toHaveBeenCalledExactlyOnceWith({ enabled: false, home_enabled: true, interval_minutes: 1440 })
    expect((row.get('input[aria-label="显示名称"]').element as HTMLInputElement).value).toBe('未保存名称')
    const changes = wrapper.emitted('dirty-change')
    expect(changes?.[changes.length - 1]).toEqual([true])
  })

  it('手动任务失败后，主机诊断随同一修订的后续失败和成功更新，其他草稿保留', async () => {
    const initial = settings({ enabled: true, hosts: [host, vpsHost], accounts: [account] })
    const wrapper = await openSettings(initial)
    const [row, other] = wrapper.findAll('.provider-traffic-row')
    const submit = deferred<api.ProviderTrafficTask>()
    vi.mocked(api.refreshProviderTrafficHost).mockReturnValue(submit.promise)
    const hint = '核对合成凭据'
    const rejection = { status: 'error' as const, message: '服务商拒绝凭据', hint }
    const failedHost = { ...host, status: 'error' as const, attempted_at: sampledAt, result: rejection }
    vi.mocked(api.getProviderTrafficTask)
      .mockResolvedValueOnce(task)
      .mockResolvedValueOnce({ ...task, status: 'running' })
      .mockImplementationOnce(async () => {
        vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({
          ...initial, hosts: [failedHost, vpsHost],
        })
        return { ...task, status: 'failed', result: rejection }
      })

    await button(row, '立即采集').trigger('click')
    expect(button(row, '立即采集').attributes('disabled')).toBeDefined()
    expect(api.refreshProviderTrafficHost).toHaveBeenCalledExactlyOnceWith(host.provider, host.id, host.revision)
    submit.resolve(task)
    await flushPromises()
    await tick(0)
    expect(row.text()).toContain('采集已排队')
    await tick(1_500)
    expect(row.text()).toContain('采集中')
    const minutes = wrapper.get('input[aria-label="采集周期（分钟）"]')
    const name = other.get('input[aria-label="显示名称"]')
    const accountCredential = wrapper.get('input[aria-label="新 Refresh Token"]')
    await minutes.setValue('47')
    await name.setValue('未保存主机')
    await accountCredential.setValue('synthetic-draft')
    await tick(1_500)
    expect(row.text()).toContain('更新失败')
    expect(row.text()).toContain('上次成功')
    expect(row.text()).toContain(hint)
    expect(row.text()).toContain('最近尝试')
    expect(row.get('time').attributes('datetime')).toBe(sampledAt)

    const latestHint = '请核对部署出网'
    const newerFailure = { ...failedHost, result: { status: 'error' as const, message: '服务商暂不可用', hint: latestHint } }
    vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({ ...initial, hosts: [newerFailure, vpsHost] })
    await tick(1_500)
    expect(row.text()).toContain(latestHint)
    expect(row.text()).not.toContain(hint)
    expect(row.get('time').attributes('datetime')).toBe(sampledAt)

    const newest = { ...sample, remaining: 4, sampled_at: '2026-12-01T02:15:00Z' }
    vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({
      ...initial, hosts: [{ ...host, latest_success: newest, attempted_at: newest.sampled_at }, vpsHost],
    })
    await tick(15_000)
    expect(row.text()).toContain('4.00 GiB')
    expect(row.text()).not.toContain('更新失败')
    expect(row.text()).not.toContain(hint)
    expect(row.text()).not.toContain(latestHint)
    expect(row.get('time').attributes('datetime')).toBe(newest.sampled_at)
    expect(Notify.error).toHaveBeenCalledExactlyOnceWith('「台北」手动采集：服务商拒绝凭据')
    expect([minutes, name, accountCredential].map((item) => (item.element as HTMLInputElement).value))
      .toEqual(['47', '未保存主机', 'synthetic-draft'])
    expect(api.getProviderTrafficTask).toHaveBeenCalledTimes(3)
    wrapper.unmount()
    await tick(16_000)
    expect(api.getProviderTrafficTask).toHaveBeenCalledTimes(3)
  })

  it.each([
    ['failed', 'error', '「台北」手动采集：服务器流量采集失败'],
    ['discarded', 'warning', '「台北」本次采集结果已丢弃'],
    ['missing', 'warning', '「台北」的采集任务已失效'],
  ] as const)('任务终态 %s 未产生新快照时只提示一次，并结束行内重试提示', async (status, severity, message) => {
    const wrapper = await openSettings(settings({ enabled: true, hosts: [host] }))
    const row = wrapper.get('.provider-traffic-row')
    vi.mocked(api.refreshProviderTrafficHost).mockResolvedValue(task)
    const readTask = vi.mocked(api.getProviderTrafficTask).mockRejectedValueOnce(new ApiError(503, '服务暂不可用'))
    if (status === 'missing') readTask.mockRejectedValueOnce(new ApiError(404, '未找到该采集任务'))
    else readTask.mockResolvedValueOnce({
      ...task, status, ...(status === 'failed' ? { result: { status: 'error' as const, message: '服务器流量采集失败' } } : {}),
    })

    await button(row, '立即采集').trigger('click')
    await flushPromises()
    await tick(0)
    expect(row.text()).toContain('采集任务状态读取失败，正在重试')
    await tick(1_500)
    expect(Notify[severity]).toHaveBeenCalledExactlyOnceWith(message)
    expect(row.text()).not.toContain('正在重试')
    expect(row.text()).not.toContain('采集失败')
    expect(row.text()).not.toContain('结果已丢弃')
    expect(row.text()).not.toContain('任务已失效')
    expect(row.get('time').attributes('datetime')).toBe(sampledAt)
    expect(button(row, '立即采集').attributes('disabled')).toBeUndefined()
    await tick(16_500)
    expect(Notify[severity]).toHaveBeenCalledTimes(1)
    expect(readTask).toHaveBeenCalledTimes(2)
  })

  it('换绑与重载后按 API 顺序显示账号，草稿和未配置选项按 ID 处理', async () => {
    const other = { ...account, id: 'acct-z', name: '账号 Z' }
    const pending = { ...account, id: 'acct-pending', name: '旧账号', credential_configured: false }
    const pendingHost = { ...vpsHost, id: 'vps-old', name: '旧主机', account_id: pending.id }
    const initial = settings({ accounts: [account, pending, other], hosts: [vpsHost, pendingHost] })
    const wrapper = await openSettings(initial)
    const cards = (view: VueWrapper) => view.findAll('.provider-traffic-account')
    const options = (view: VueWrapper, id: string) =>
      select(view, `provider-traffic-bound-account-${id}`).props('options')
    const draft = (row: DOMWrapper<Element>) => row.get<HTMLInputElement>('input[aria-label="账号名称"]')
    const otherCard = cards(wrapper)[2]!
    await draft(otherCard).setValue('未保存的 Z')
    const updated = {
      ...initial,
      accounts: [other, pending, { ...account, revision: 'account-updated' }],
      hosts: [{ ...vpsHost, account_id: other.id, revision: 'host-rebound' }, pendingHost],
    }
    vi.mocked(api.saveProviderTrafficHost).mockResolvedValue(updated)
    select(wrapper, `provider-traffic-bound-account-${vpsHost.id}`).vm.$emit('update:value', other.id)
    await flushPromises()
    await button(wrapper.findAll('.provider-traffic-row')[0]!, '保存主机').trigger('click')
    await flushPromises()
    expect(api.saveProviderTrafficHost).toHaveBeenCalledWith('vps', vpsHost.id, expect.objectContaining({ account_id: other.id }))
    expect(cards(wrapper).map((row) => draft(row).element.value)).toEqual(['未保存的 Z', pending.name, account.name])
    expect(cards(wrapper)[0]!.text()).toContain('关联主机：东京')
    expect(options(wrapper, vpsHost.id)).toMatchObject([{ value: other.id }, { value: account.id }])
    expect(options(wrapper, pendingHost.id)).toMatchObject([
      { value: other.id }, { value: pending.id, label: '待配置账号', disabled: true }, { value: account.id },
    ])

    wrapper.unmount()
    const reopened = await openSettings(updated)
    expect(cards(reopened).map((row) => draft(row).element.value)).toEqual([other.name, pending.name, account.name])
    expect(options(reopened, vpsHost.id)).toMatchObject([{ value: other.id }, { value: account.id }])
  })

  it('换证只清除已提交账号草稿，主机修订冲突保留原稿；删除需确认且使用当前修订', async () => {
    const initial = settings({ hosts: [vpsHost], accounts: [account] })
    const wrapper = await openSettings(initial)
    const row = wrapper.get('.provider-traffic-row')
    const accountRow = wrapper.get('.provider-traffic-account')
    const updatedHost = { ...vpsHost, revision: 'vps-new' }
    const updatedAccount = { ...account, revision: 'account-new' }
    await row.get('input[aria-label="显示名称"]').setValue('未保存主机')
    await accountRow.get('input[aria-label="新 Refresh Token"]').setValue('synthetic-new')
    vi.mocked(api.saveProviderTrafficAccount).mockResolvedValue({ ...initial, hosts: [updatedHost], accounts: [updatedAccount] })
    await button(accountRow, '保存账号').trigger('click')
    await flushPromises()
    expect(api.saveProviderTrafficAccount).toHaveBeenCalledExactlyOnceWith(account.id, {
      name: account.name, revision: account.revision, credential: 'synthetic-new',
    })
    expect((accountRow.get('input[aria-label="新 Refresh Token"]').element as HTMLInputElement).value).toBe('')
    expect(row.text()).toContain('绑定已在其他操作中更改')
    expect((row.get('input[aria-label="显示名称"]').element as HTMLInputElement).value).toBe('未保存主机')
    expect(button(row, '保存主机').attributes('disabled')).toBeDefined()
    await button(row, '采用最新绑定').trigger('click')

    vi.mocked(api.deleteProviderTrafficHost).mockResolvedValue({ ...initial, hosts: [], accounts: [updatedAccount] })
    await button(row, '解除绑定').trigger('click')
    expect(api.deleteProviderTrafficHost).not.toHaveBeenCalled()
    wrapper.getComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(api.deleteProviderTrafficHost).toHaveBeenCalledExactlyOnceWith('vps', vpsHost.id, updatedHost.revision)
    expect(wrapper.find('.provider-traffic-row').exists()).toBe(false)
    expect(wrapper.text()).toContain('未启动，待添加')
    expect(accountRow.text()).toContain('关联主机：无')
    vi.mocked(api.deleteProviderTrafficAccount).mockResolvedValue(settings())
    await button(accountRow, '删除账号').trigger('click')
    wrapper.getComponent(ConfirmModal).vm.$emit('confirm')
    await flushPromises()
    expect(api.deleteProviderTrafficAccount).toHaveBeenCalledExactlyOnceWith(account.id, updatedAccount.revision)
  })

  it('任务成功后展示已提交的新快照，站内提交冲突保留最近成功结果', async () => {
    const initial = settings({ enabled: true, hosts: [host] })
    const wrapper = await openSettings(initial)
    const row = wrapper.get('.provider-traffic-row')
    vi.mocked(api.refreshProviderTrafficHost)
      .mockRejectedValueOnce(new ApiError(409, '绑定修订冲突'))
      .mockResolvedValueOnce(task)
    await button(row, '立即采集').trigger('click')
    await flushPromises()
    expect(row.text()).toContain('绑定修订冲突')
    expect(row.text()).toContain('0.00 GiB')
    expect(api.getProviderTrafficTask).not.toHaveBeenCalled()

    const newest = { ...sample, remaining: 4, sampled_at: '2026-12-01T02:15:00Z' }
    vi.mocked(api.getProviderTrafficTask).mockImplementationOnce(async () => {
      vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({ ...initial, hosts: [{ ...host, latest_success: newest }] })
      return { ...task, status: 'succeeded', latest_success: newest }
    })
    await button(row, '立即采集').trigger('click')
    await flushPromises()
    await tick(0)
    expect(row.text()).toContain('4.00 GiB')
    expect(row.get('time').attributes('datetime')).toBe(newest.sampled_at)
    expect(button(row, '立即采集').attributes('disabled')).toBeUndefined()
  })

  it('离开设置页时取消在途状态读取，迟到响应不再触发读取', async () => {
    const wrapper = await openSettings(settings({ enabled: true, hosts: [host] }))
    vi.mocked(api.refreshProviderTrafficHost).mockResolvedValue(task)
    const read = deferred<api.ProviderTrafficTask>()
    vi.mocked(api.getProviderTrafficTask).mockReturnValueOnce(read.promise)
    await button(wrapper, '立即采集').trigger('click')
    await flushPromises()
    await tick(0)
    const signal = vi.mocked(api.getProviderTrafficTask).mock.calls[0][1]
    wrapper.unmount()
    expect(signal.aborted).toBe(true)
    read.resolve({ ...task, status: 'succeeded' })
    await tick(30_000)
    expect(api.getProviderTrafficSettings).toHaveBeenCalledTimes(1)
  })

  it('配置变化时丢弃迟到的任务受理，绑定冲突不重放写入', async () => {
    const initial = settings({ enabled: true, hosts: [host] })
    const wrapper = await openSettings(initial)
    const row = wrapper.get('.provider-traffic-row')
    const submit = deferred<api.ProviderTrafficTask>()
    vi.mocked(api.refreshProviderTrafficHost).mockReturnValue(submit.promise)
    await button(row, '立即采集').trigger('click')

    await row.get('input[aria-label="VEID"]').setValue('125')
    await button(row, '保存主机').trigger('click')
    expect(row.text()).toContain('更换实例时请输入新的 API Key')
    await row.get('input[aria-label="API Key"]').setValue('synthetic-key')
    const changed = { ...host, revision: 'rev2', instance_id: '125', latest_success: { ...sample, remaining: 99 } }
    vi.mocked(api.saveProviderTrafficHost).mockResolvedValueOnce({ ...initial, hosts: [changed] })
    await button(row, '保存主机').trigger('click')
    await flushPromises()
    submit.resolve(task)
    await flushPromises()
    expect(row.text()).toContain('99.00 GiB')
    expect(api.getProviderTrafficTask).not.toHaveBeenCalled()

    await row.get('input[aria-label="显示名称"]').setValue('旧修订草稿')
    vi.mocked(api.saveProviderTrafficHost).mockRejectedValueOnce(new ApiError(409, '绑定修订冲突'))
    vi.mocked(api.getProviderTrafficSettings).mockResolvedValue({ ...initial, hosts: [{ ...changed, revision: 'rev3' }] })
    await button(row, '保存主机').trigger('click')
    await flushPromises()
    expect(row.text()).toContain('绑定修订冲突')
    await tick(1_500)
    expect(row.text()).toContain('绑定已在其他操作中更改')
    expect(api.saveProviderTrafficHost).toHaveBeenCalledTimes(2)
  })

  it('高级模式停止读取，切回基础模式重新检查权限和绑定', async () => {
    const wrapper = await openSettings(settings({ enabled: true, hosts: [host] }))
    const system = useSystemStore()
    system.status = { configured: true, app_mode: 'dev', advanced_mode: true, emergency: false }
    await tick(20_000)
    expect(wrapper.text()).toContain('仅在基础模式下可用')
    expect(wrapper.find('input').exists()).toBe(false)
    expect(api.getProviderTrafficSettings).toHaveBeenCalledTimes(1)
    const resumed = deferred<api.ProviderTrafficSettings>()
    vi.mocked(api.getProviderTrafficSettings).mockReturnValueOnce(resumed.promise)
    system.status.advanced_mode = false
    await flushPromises()
    await tick(0)
    expect(api.getProviderTrafficSettings).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('加载中')
    expect(wrapper.find('input').exists()).toBe(false)
    resumed.resolve(settings())
    await flushPromises()
    expect(wrapper.find('.provider-traffic-row').exists()).toBe(false)
  })
})
