// api/approval.ts：审批中心接口（Build3 Step 2）
import { ApiError, http } from './request'

export interface PendingUser {
  id: number
  username: string
  email: string
  source: 'oidc' | 'selfreg'
  oidc_claims: string
  created_at: string // UTC
}

// 分页列表保留 {list,total} 包裹（调用方取 list/total，R02-01）
export const listApprovals = (q: { page: number; size: number }) =>
  http.get<any, { list: PendingUser[]; total: number }>('/admin/approvals', { params: q })
export const approve = (id: number) => http.post(`/admin/approvals/${id}/approve`)
export const reject = (id: number) => http.post(`/admin/approvals/${id}/reject`)
interface BatchApprovalResult {
  succeeded: number
  failed: number
  takeoverMessage?: string
}

export async function batchApproveApi(ids: number[]): Promise<BatchApprovalResult> {
  try {
    return await http.post<unknown, BatchApprovalResult>('/admin/approvals/batch_approve', { ids })
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) {
      const result = (err.details as { data?: Partial<BatchApprovalResult> & { state?: string } } | undefined)?.data
      if (result?.state === 'pending_takeover' && typeof result.succeeded === 'number' && typeof result.failed === 'number') {
        return { succeeded: result.succeeded, failed: result.failed, takeoverMessage: err.message }
      }
    }
    throw err
  }
}
