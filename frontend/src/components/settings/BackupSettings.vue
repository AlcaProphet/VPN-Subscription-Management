<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Alert, Button, Card, Divider, Form, Input, Radio, Tag } from 'ant-design-vue'
import { ApiError } from '@/api/request'
import {
  createBackup, deleteBackup, downloadBackupArtifact, getBackupArtifacts, getBackupJobs, getBackupSchedule,
  type BackupArtifact, type BackupEnvelope, type BackupJob, type BackupMode, type BackupSchedule as ScheduleStatus,
} from '@/api/backup'
import ConfirmModal from '@/components/ConfirmModal.vue'
import BackupSchedule from './BackupSchedule.vue'
import {
  backupEnvelopeLabel, backupEnvelopeOptions, backupJobLabels, backupSize, backupTime,
  encryptedBackupRisk, plainBackupRisk, runningBackupStates,
} from './backupDisplay'

const props = defineProps<{ visible: boolean; takeoverRevision: number }>()
const emit = defineEmits<{ dirtyChange: [dirty: boolean] }>()
const jobs = ref<BackupJob[]>([])
const artifacts = ref<BackupArtifact[]>([])
const schedule = ref<ScheduleStatus>()
const lastPublished = ref('')
const diagnostic = ref('')
const statusError = ref('')
const actionError = ref('')
const downloadNotice = ref('')
const open = ref(false)
const mode = ref<BackupMode>('online')
const envelope = ref<BackupEnvelope>('age-v1')
const password = ref('')
const confirmation = ref('')
const submitting = ref(false)
const submitError = ref('')
const downloading = ref('')
const deleteTarget = ref<BackupArtifact>()
const deleting = ref(false)
const ownJob = ref('')
let autoDownload = ''
let downloads = new AbortController()
let read: AbortController | undefined
let timer: ReturnType<typeof setTimeout> | undefined
let scheduleRevision = 0
let disposed = false

const running = computed(() => jobs.value.some((job) => runningBackupStates.includes(job.state)))
const selectedJob = computed(() => jobs.value.find((job) => job.id === ownJob.value) ??
  jobs.value.find((job) => !job.scheduled_for) ?? jobs.value[0])
const currentJob = computed(() => jobs.value.find((job) => runningBackupStates.includes(job.state)))
const visibleJobs = computed(() => currentJob.value && selectedJob.value?.id !== currentJob.value.id ?
  [currentJob.value, selectedJob.value].filter((job): job is BackupJob => !!job) : selectedJob.value ? [selectedJob.value] : [])

function msg(err: unknown, fallback: string) {
  return err instanceof ApiError ? err.message : fallback
}

function syncSchedule(value: ScheduleStatus) {
  scheduleRevision += 1
  schedule.value = value
}

async function refresh() {
  if (!props.visible || disposed) return
  clearTimeout(timer)
  read?.abort()
  const controller = new AbortController()
  read = controller
  const revision = scheduleRevision
  const requests = await Promise.allSettled([
    getBackupJobs(controller.signal), getBackupArtifacts(controller.signal), getBackupSchedule(controller.signal),
  ])
  if (controller.signal.aborted) return
  const [jobList, artifactList, plan] = requests
  const failed = requests.find((result) => result.status === 'rejected')
  statusError.value = failed ? msg(failed.reason, '读取备份状态失败，请刷新重试') : ''
  if (jobList.status === 'fulfilled') jobs.value = jobList.value.list ?? []
  if (artifactList.status === 'fulfilled') {
    artifacts.value = artifactList.value.list ?? []
    diagnostic.value = artifactList.value.diagnostic ?? ''
    lastPublished.value = artifactList.value.last_published_at ?? ''
  }
  if (plan.status === 'fulfilled' && revision === scheduleRevision) schedule.value = plan.value

  const job = jobs.value.find((item) => item.id === autoDownload)
  if (job?.artifact_id && job.state === 'ready' && !downloading.value) {
    autoDownload = ''
    void download(job.artifact_id)
  } else if (job && !runningBackupStates.includes(job.state) && job.state !== 'ready') {
    autoDownload = ''
  }
  timer = setTimeout(() => { void refresh() }, running.value || autoDownload ? 1200 : 15000)
}

function closeExport() {
  open.value = false
  password.value = ''
  confirmation.value = ''
  submitError.value = ''
}

function openExport() {
  if (submitting.value || running.value) return
  mode.value = 'online'
  envelope.value = 'age-v1'
  actionError.value = ''
  open.value = true
}

watch(envelope, () => {
  password.value = ''
  confirmation.value = ''
})

async function submit() {
  if (submitting.value || running.value || !open.value) return
  if (envelope.value === 'age-v1' && (!password.value || confirmation.value !== password.value)) {
    submitError.value = '请输入备份密码并确认两次输入一致'
    return
  }
  submitting.value = true
  submitError.value = ''
  const request = { mode: mode.value, envelope: envelope.value, password: envelope.value === 'age-v1' ? password.value : undefined }
  password.value = ''
  confirmation.value = ''
  try {
    const job = await createBackup(request)
    jobs.value = [job, ...jobs.value.filter((item) => item.id !== job.id)]
    ownJob.value = job.id
    if (props.visible && !disposed) autoDownload = job.id
    closeExport()
  } catch (err) {
    if (err instanceof ApiError && err.status === 409) {
      closeExport()
      actionError.value = err.message
    } else {
      const text = msg(err, '创建备份失败，请刷新任务状态后重试')
      if (open.value) submitError.value = text
      else actionError.value = text
    }
  } finally {
    submitting.value = false
    void refresh()
  }
}

async function download(id: string) {
  if (downloading.value) return
  downloading.value = id
  actionError.value = ''
  downloadNotice.value = ''
  const { signal } = downloads
  try {
    await downloadBackupArtifact(id, signal)
    if (!signal.aborted) downloadNotice.value = '已交给浏览器下载。若浏览器拦截或传输中断，可从原备份再次下载。'
  } catch (err) {
    if (!signal.aborted) actionError.value = msg(err, '下载交接失败，请从原备份重试')
  } finally { downloading.value = '' }
}

async function remove() {
  if (!deleteTarget.value || deleting.value) return
  deleting.value = true
  actionError.value = ''
  try {
    await deleteBackup(deleteTarget.value.id)
    deleteTarget.value = undefined
  } catch (err) {
    deleteTarget.value = undefined
    actionError.value = msg(err, '删除备份失败，请重试')
  } finally {
    deleting.value = false
    void refresh()
  }
}

function suspend() {
  clearTimeout(timer)
  read?.abort()
  downloads.abort()
  downloads = new AbortController()
  autoDownload = ''
  deleteTarget.value = undefined
  closeExport()
}

watch(() => props.visible, (visible) => { if (visible) void refresh(); else suspend() }, { immediate: true })
watch(() => props.takeoverRevision, () => { void refresh() })
onBeforeUnmount(() => {
  disposed = true
  suspend()
})
</script>

<template>
  <Card id="site-backups" title="整站备份" size="small">
    <div class="space-y-4 min-w-0">
      <div class="flex flex-wrap gap-2">
        <Button type="primary" :loading="submitting" :disabled="running" @click="openExport">导出整站备份</Button>
        <Button @click="refresh">刷新备份状态</Button>
      </div>
      <Alert v-if="statusError || actionError" type="error" show-icon :message="actionError || statusError" />
      <Alert v-if="downloadNotice" type="info" show-icon :message="downloadNotice" />
      <div v-for="job in visibleJobs" :key="job.id" class="rounded border border-subtle p-3 space-y-1 text-sm">
        <div>
          <Tag>{{ job.scheduled_for ? '定时备份' : '手动备份' }}</Tag>
          <span role="status">{{ backupJobLabels[job.state] }}</span>
        </div>
        <div v-if="job.snapshot_at">快照时间：{{ backupTime(job.snapshot_at) }}</div>
        <div v-if="job.resumed_at && job.mode === 'maintenance'">业务已恢复：{{ backupTime(job.resumed_at) }}</div>
        <p v-if="job.error" class="text-text-secondary break-words">{{ job.error }}</p>
        <Button v-if="job.state === 'ready' && job.artifact_id" size="small" :loading="downloading === job.artifact_id"
                :disabled="!!downloading" @click="download(job.artifact_id)">下载备份</Button>
      </div>

      <Divider />
      <BackupSchedule v-if="schedule" :schedule="schedule" :visible="visible" @saved="syncSchedule" @dirty-change="emit('dirtyChange', $event)" />

      <Divider />
      <section class="space-y-2" aria-label="备份历史">
        <h3 class="font-medium">备份历史</h3>
        <p v-if="lastPublished" class="text-sm text-text-secondary">最近成功发布：{{ backupTime(lastPublished) }}</p>
        <Alert v-if="diagnostic" type="warning" show-icon :message="diagnostic" />
        <p v-if="artifacts.length === 0 && !statusError" class="text-sm text-text-secondary">暂无可下载备份</p>
        <ul v-else class="space-y-2">
          <li v-for="item in artifacts" :key="item.id" class="rounded border border-subtle p-3 flex flex-wrap items-center justify-between gap-2">
            <div class="min-w-0 text-sm">
              <div class="font-medium break-all">{{ item.file_name }}</div>
              <div class="text-text-secondary">{{ item.scheduled_for ? '定时' : '手动' }} · {{ backupEnvelopeLabel(item.envelope) }} · {{ backupSize(item.size) }}</div>
              <div class="text-text-secondary">快照时间：{{ backupTime(item.snapshot_at) }}</div>
              <div v-if="item.expires_at" class="text-text-secondary">到期时间：{{ backupTime(item.expires_at) }}</div>
            </div>
            <div class="flex flex-wrap gap-2">
              <Button :loading="downloading === item.id" :disabled="!!downloading" @click="download(item.id)">下载备份</Button>
              <Button danger :disabled="deleting" @click="deleteTarget = item">删除</Button>
            </div>
          </li>
        </ul>
      </section>
    </div>

    <ConfirmModal :open="open" title="导出整站备份" :loading="submitting" :danger="envelope === 'gzip'"
                  @confirm="submit" @update:open="closeExport">
      <Form layout="vertical" :model="{}" :disabled="submitting">
        <Form.Item label="快照方式">
          <Radio.Group v-model:value="mode" aria-label="快照方式">
            <Radio value="online">在线快照</Radio><Radio value="maintenance">维护快照</Radio>
          </Radio.Group>
          <Alert v-if="mode === 'maintenance'" type="warning" show-icon class="mt-2!" message="维护快照会暂停业务读写、静态内容、订阅下载及后台写入任务，直到快照固定。" />
        </Form.Item>
        <Form.Item label="备份封装">
          <Radio.Group v-model:value="envelope" :options="backupEnvelopeOptions" aria-label="手动备份封装" />
          <Alert class="mt-2!" :type="envelope === 'gzip' ? 'warning' : 'info'" show-icon
                 :message="envelope === 'gzip' ? plainBackupRisk : encryptedBackupRisk" />
        </Form.Item>
        <template v-if="envelope === 'age-v1'">
          <Form.Item label="备份密码" html-for="site-backup-password">
            <Input.Password id="site-backup-password" v-model:value="password" autocomplete="new-password" placeholder="至少 8 个字符" />
          </Form.Item>
          <Form.Item label="确认备份密码" html-for="site-backup-confirmation">
            <Input.Password id="site-backup-confirmation" v-model:value="confirmation" autocomplete="new-password" />
          </Form.Item>
        </template>
      </Form>
      <Alert v-if="submitError" type="error" show-icon :message="submitError" />
    </ConfirmModal>
    <ConfirmModal :open="!!deleteTarget" title="删除备份" danger :loading="deleting"
                  :content="deleteTarget ? `删除私有备份 ${deleteTarget.file_name}` : undefined"
                  @confirm="remove" @update:open="deleteTarget = undefined" />
  </Card>
</template>
