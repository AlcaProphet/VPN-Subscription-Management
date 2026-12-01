import { afterEach, describe, expect, it } from 'vitest'
import type { InternalAxiosRequestConfig } from 'axios'
import { http } from '@/api/request'
import {
  createProviderTrafficAccountWithHost, createProviderTrafficHost,
  deleteProviderTrafficAccount, deleteProviderTrafficHost,
  getHomeProviderTraffic, getProviderTrafficSettings, getProviderTrafficTask, refreshProviderTrafficHost,
  saveProviderTrafficAccount, saveProviderTrafficHost, saveProviderTrafficSite,
  type ProviderTrafficTask,
} from '@/api/providerTraffic'

const adapter = http.defaults.adapter
afterEach(() => {
  http.defaults.adapter = adapter
  localStorage.clear()
})

function installAdapter(payload: unknown, status = 200) {
  const calls: InternalAxiosRequestConfig[] = []
  http.defaults.adapter = async (config) => {
    calls.push(config)
    return { data: { code: 0, data: payload }, status, statusText: 'OK', headers: {}, config }
  }
  return calls
}

const admin = '/admin/settings/provider-traffic'
const v2 = admin + '/v2'
const host = { name: '合成主机', instance_id: '123', half_remaining: false }
const revision = 'current-revision'

describe('云服务商流量 HTTP 合同', () => {
  it('沿用站内管理与首页 GET，读取正式首页投影', async () => {
    const data = { list: [], total: 0, usage: [{ host_id: 'host1', paused: true }] }
    const calls = installAdapter(data)
    expect((await getHomeProviderTraffic()).usage).toEqual(data.usage)
    await getProviderTrafficSettings()
    expect(calls.map(({ method, url }) => [method, url])).toEqual([
      ['get', '/home/provider-traffic'], ['get', admin],
    ])
  })

  it('新版设置、主机和账号写入只使用 v2 路径和对应请求体', async () => {
    const calls = installAdapter({})
    const site = { enabled: true, home_enabled: false, interval_minutes: 47 }
    const account = { name: '合成账号', credential: 'synthetic-token' }
    const hostUpdate = { ...host, enabled: true, revision }
    await saveProviderTrafficSite(site)
    await createProviderTrafficHost('kiwivm', { ...host, credential: 'synthetic-key' })
    await createProviderTrafficHost('vps', { ...host, account_id: 'account1' })
    await saveProviderTrafficHost('kiwivm', 'host1', hostUpdate)
    await deleteProviderTrafficHost('kiwivm', 'host1', revision)
    await createProviderTrafficAccountWithHost({ ...account, host })
    await saveProviderTrafficAccount('account1', { name: '新名称', revision })
    await deleteProviderTrafficAccount('account1', revision)
    expect(calls.map(({ method, url, data }) => [method, url, JSON.parse(data)])).toEqual([
      ['put', v2, site],
      ['post', v2 + '/hosts/kiwivm', { ...host, credential: 'synthetic-key' }],
      ['post', v2 + '/hosts/vps', { ...host, account_id: 'account1' }],
      ['put', v2 + '/hosts/kiwivm/host1', hostUpdate],
      ['delete', v2 + '/hosts/kiwivm/host1', { revision }],
      ['post', v2 + '/accounts/vps', { ...account, host }],
      ['put', v2 + '/accounts/vps/account1', { name: '新名称', revision }],
      ['delete', v2 + '/accounts/vps/account1', { revision }],
    ])
  })

  it('异步受理沿用默认站内超时，读取以原任务修订关联，平台失败保留登录会话', async () => {
    const task: ProviderTrafficTask = { id: 'task1', host_id: 'host1', provider: 'vps', revision, status: 'queued' }
    const accepted = installAdapter(task, 202)
    expect(await refreshProviderTrafficHost('vps', 'host1', revision)).toEqual(task)
    const path = v2 + '/hosts/vps/host1/refresh'
    expect(accepted[0]).toMatchObject({ method: 'post', url: path, timeout: 15_000, data: JSON.stringify({ revision }) })

    const failed: ProviderTrafficTask = { ...task, status: 'failed', result: { status: 'error', message: '上游拒绝凭据' } }
    const reads = installAdapter(failed)
    localStorage.setItem('token', 'local-session')
    const { signal } = new AbortController()
    expect(await getProviderTrafficTask(task, signal)).toEqual(failed)
    expect(reads[0]).toMatchObject({ method: 'get', url: path + '/task1', params: { revision }, signal })
    expect(localStorage.getItem('token')).toBe('local-session')
  })
})
