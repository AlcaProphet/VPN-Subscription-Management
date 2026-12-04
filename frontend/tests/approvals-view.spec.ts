import { flushPromises, mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import ApprovalsView from '@/views/admin/ApprovalsView.vue'
import type { PendingUser } from '@/api/approval'

const mocks = vi.hoisted(() => ({
  list: vi.fn(),
  batch: vi.fn(),
  warning: vi.fn(),
  success: vi.fn(),
  error: vi.fn(),
}))
vi.mock('@/api/approval', () => ({
  listApprovals: mocks.list,
  batchApproveApi: mocks.batch,
  approve: vi.fn(),
  reject: vi.fn(),
}))
vi.mock('@/components/Notify', () => ({
  Notify: { warning: mocks.warning, success: mocks.success, error: mocks.error },
}))

it('批量审批部分通过时提示接管后重试并刷新待审批列表', async () => {
  const pending: PendingUser = {
    id: 13, username: '联动用户', email: '', source: 'selfreg', oidc_claims: '', created_at: '',
  }
  mocks.list.mockResolvedValueOnce({ list: [pending, { ...pending, id: 14, username: '本地用户' }], total: 2 })
    .mockResolvedValueOnce({ list: [pending], total: 1 })
  const takeoverMessage = '站点等待后台任务接管，请由管理员确认接管后重试'
  mocks.batch.mockResolvedValue({ succeeded: 1, failed: 1, takeoverMessage })
  const wrapper = mount(ApprovalsView, {
    global: {
      stubs: {
        ConfirmModal: {
          props: ['open'],
          emits: ['confirm'],
          template: `<button v-if="open" @click="$emit('confirm')">确认批量处理</button>`,
        },
      },
    },
  })
  try {
    await flushPromises()
    for (const checkbox of wrapper.findAll('tbody input[type="checkbox"]')) {
      await checkbox.setValue(true)
    }
    const button = wrapper.findAll('button').find(item => item.text() === '批量通过（2）')
    expect(button).toBeDefined()
    await button!.trigger('click')
    await wrapper.findAll('button').find(item => item.text() === '确认批量处理')!.trigger('click')
    await flushPromises()
    expect(mocks.batch).toHaveBeenCalledWith([13, 14])
    expect(mocks.warning).toHaveBeenCalledWith(`通过 1 条，失败 1 条。${takeoverMessage}`)
    expect(mocks.success).not.toHaveBeenCalled()
    expect(mocks.list).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('联动用户')
    expect(wrapper.text()).not.toContain('本地用户')
  } finally {
    wrapper.unmount()
  }
})
