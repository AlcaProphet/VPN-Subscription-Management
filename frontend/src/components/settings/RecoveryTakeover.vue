<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { Alert, Button, Card } from 'ant-design-vue'
import { ApiError } from '@/api/request'
import { activateTakeover, getTakeover, type TakeoverStatus } from '@/api/backup'
import ConfirmModal from '@/components/ConfirmModal.vue'
import { backupEnvelopeLabel } from './backupDisplay'

const emit = defineEmits<{ activated: [] }>()
const status = ref<TakeoverStatus>()
const error = ref('')
const loading = ref(false)
const confirming = ref(false)
const activating = ref(false)
const activated = ref(false)

async function load() {
  if (loading.value || activating.value) return
  loading.value = true
  error.value = ''
  try { status.value = await getTakeover() }
  catch (err) { error.value = err instanceof ApiError ? err.message : '无法读取后台任务接管状态' }
  finally { loading.value = false }
}

async function activate() {
  if (activating.value || status.value?.state !== 'pending_takeover') return
  activating.value = true
  confirming.value = false
  error.value = ''
  try {
    const result = await activateTakeover()
    status.value = { ...status.value, state: result.state }
    activated.value = true
    emit('activated')
  } catch (err) {
    error.value = err instanceof ApiError ? err.message : '接管结果未确认，请刷新状态后重试'
  } finally { activating.value = false }
}

onMounted(() => { void load() })
</script>

<template>
  <Card v-if="status?.state === 'pending_takeover' || error || activated" title="后台任务接管" size="small" class="mb-4!">
    <div class="space-y-3">
      <Alert v-if="activated" type="success" show-icon message="已启用后台任务" />
      <Alert v-if="error" type="error" show-icon :message="error" />
      <template v-if="status?.state === 'pending_takeover'">
        <Alert type="warning" show-icon message="后台任务等待接管" description="确认旧站已停用相关任务或已下线，再启用此站的后台任务。" />
        <div class="space-y-1 text-sm break-words">
          <div>素材池自动同步：{{ status.pool_auto_sync?.length ? '' : '已停用' }}</div>
          <ul v-if="status.pool_auto_sync?.length" class="ml-4 list-disc">
            <li v-for="pool in status.pool_auto_sync" :key="pool.id">{{ pool.name }} · {{ pool.sync_time_utc }} UTC</li>
          </ul>
          <div>云服务商流量采集：{{ status.provider_traffic.enabled ? `每 ${status.provider_traffic.interval_minutes} 分钟` : '已停用' }}</div>
          <div>Xray 采集：{{ status.xray.enabled ? `每 ${status.xray.interval_minutes} 分钟` : '已停用' }}</div>
          <div>
            定时备份：{{ status.backup_schedule.enabled ? `${status.backup_schedule.cron}（${status.backup_schedule.timezone}），保留 ${status.backup_schedule.retention_days} 天，${backupEnvelopeLabel(status.backup_schedule.envelope)}` : '已停用' }}
          </div>
          <div>备份目录：{{ status.backup_directory.path }}（{{ status.backup_directory.available ? '可用' : '不可用' }}）</div>
        </div>
        <Button type="primary" :loading="activating" @click="confirming = true">启用后台任务</Button>
      </template>
      <Button v-if="error" :loading="loading" :disabled="activating" @click="load">刷新接管状态</Button>
    </div>
    <ConfirmModal :open="confirming" title="启用后台任务" :loading="activating"
                  content="我已停用旧站的相关任务或已下线旧站。确认后，此站将按备份中的设置运行后台任务。"
                  @confirm="activate" @update:open="confirming = false" />
  </Card>
</template>
