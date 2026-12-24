// request.spec.ts：401 响应 → auth store 清空、跳转 /login（登录页内 401 不跳转）
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { AxiosError } from 'axios'
import { http, ApiError } from '@/api/request'
import { useAuthStore } from '@/stores/auth'
import { batchApproveApi } from '@/api/approval'

// mock 路由跳转
const pushMock = vi.fn()
vi.mock('@/router', () => ({
  default: {
    currentRoute: { value: { path: '/home' } },
    push: (...args: unknown[]) => pushMock(...args),
  },
}))

describe('axios 拦截器', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    localStorage.clear()
    pushMock.mockReset()
    const { default: routerMock } = await import('@/router')
    ;(routerMock as { currentRoute: { value: { path: string } } }).currentRoute.value.path = '/home'
    delete http.defaults.adapter
  })

  it('401 响应清除本地凭据并跳转 /login', async () => {
    localStorage.setItem('token', 'old-token')
    // 通过自定义 adapter 构造 401 响应，走完整拦截器链
    const err = new AxiosError('Unauthorized', 'ERR_BAD_REQUEST', undefined, undefined, {
      status: 401,
      data: { code: 401, message: '会话凭据无效或已过期' },
      headers: {},
      config: {},
      statusText: 'Unauthorized',
    } as never)
    http.defaults.adapter = async () => { throw err }
    await expect(http.get('/auth/me')).rejects.toBeInstanceOf(ApiError)
    expect(localStorage.getItem('token')).toBeNull()
    expect(pushMock).toHaveBeenCalledWith('/login')
  })

  it('登录页自身的 401 不跳转', async () => {
    // 修改 router mock 的当前路径为 /login
    const { default: routerMock } = await import('@/router')
    ;(routerMock as { currentRoute: { value: { path: string } } }).currentRoute.value.path = '/login'
    const err = new AxiosError('Unauthorized', 'ERR_BAD_REQUEST', undefined, undefined, {
      status: 401,
      data: { code: 401, message: '邮箱或密码错误' },
      headers: {},
      config: {},
      statusText: 'Unauthorized',
    } as never)
    http.defaults.adapter = async () => { throw err }
    await expect(http.post('/auth/login', {})).rejects.toBeInstanceOf(ApiError)
    expect(pushMock).not.toHaveBeenCalled()
  })

  it('恢复 API 使用操作授权，401 不带业务会话也不跳登录', async () => {
    const auth = useAuthStore()
    auth.setSession('existing-token')
    http.defaults.adapter = async (config) => {
      expect(config.headers.get('Authorization')).toBeUndefined()
      throw new AxiosError('Unauthorized', 'ERR_BAD_REQUEST', config, undefined, {
        status: 401, statusText: 'Unauthorized', config, headers: {},
        data: { code: 401, message: '恢复操作授权已失效' },
      })
    }
    await expect(http.get('/setup/restore/status')).rejects.toMatchObject({ status: 401 })
    expect(auth.token).toBe('existing-token')
    expect(pushMock).not.toHaveBeenCalled()
  })

  it('OIDC 回调的交换 401 交给回调页处理，不清凭据也不跳转', async () => {
    const { default: routerMock } = await import('@/router')
    ;(routerMock as { currentRoute: { value: { path: string } } }).currentRoute.value.path = '/login/callback'
    localStorage.setItem('token', 'existing-token')
    const auth = useAuthStore()
    auth.setSession('existing-token')
    const err = new AxiosError('Unauthorized', 'ERR_BAD_REQUEST', undefined, undefined, {
      status: 401,
      data: { code: 401, message: 'OIDC ticket 无效' },
      headers: {},
      config: { url: '/auth/oidc/exchange' },
      statusText: 'Unauthorized',
    } as never)
    http.defaults.adapter = async () => { throw err }
    await expect(http.post('/auth/oidc/exchange')).rejects.toBeInstanceOf(ApiError)
    expect(localStorage.getItem('token')).toBe('existing-token')
    expect(auth.token).toBe('existing-token')
    expect(pushMock).not.toHaveBeenCalled()
  })

  it.each([0, 1])('批量审批接管冲突保留通过 %d 条的回执和重试提示', async (succeeded) => {
    const message = '站点等待后台任务接管，请由管理员确认接管后重试'
    http.defaults.adapter = async () => {
      throw new AxiosError('Conflict', 'ERR_BAD_REQUEST', undefined, undefined, {
        status: 409,
        data: { code: 409, message, data: { state: 'pending_takeover', succeeded, failed: 1 } },
      } as never)
    }
    await expect(batchApproveApi([13, 14])).resolves.toEqual({ succeeded, failed: 1, takeoverMessage: message })
  })
})
