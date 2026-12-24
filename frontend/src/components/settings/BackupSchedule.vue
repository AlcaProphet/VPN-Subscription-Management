<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { Alert, Button, Form, Input, InputNumber, Radio, Switch } from 'ant-design-vue'
import { ApiError } from '@/api/request'
import { previewBackupSchedule, saveBackupSchedule, type BackupPlan, type BackupSchedule } from '@/api/backup'
import { backupEnvelopeOptions, backupJobLabels, backupTime, encryptedBackupRisk, plainBackupRisk } from './backupDisplay'
import ConfirmModal from '@/components/ConfirmModal.vue'

const props = defineProps<{ schedule: BackupSchedule; visible: boolean }>()
const emit = defineEmits<{ saved: [status: BackupSchedule]; dirtyChange: [dirty: boolean] }>()
const draft = reactive<BackupPlan>({ enabled: false, cron: '', timezone: '', retention_days: 7, envelope: 'age-v1' })
const passwordAction = ref<'keep' | 'replace' | 'clear'>('keep')
const password = ref('')
const passwordConfirmation = ref('')
const error = ref('')
const saved = ref(false)
const saving = ref(false)
const previewing = ref(false)
const previewTimes = ref<string[]>([])
const previewZone = ref('')
const confirmPlain = ref(false)

function planOf(value: BackupSchedule): BackupPlan {
  const { enabled, cron, timezone, retention_days, envelope } = value
  return { enabled, cron, timezone, retention_days, envelope }
}

const dirty = computed(() => JSON.stringify(draft) !== JSON.stringify(planOf(props.schedule)) || passwordAction.value !== 'keep')
watch(dirty, (value) => emit('dirtyChange', value), { flush: 'post' })
watch(() => props.schedule, (current, previous) => {
  if (!previous || (passwordAction.value === 'keep' && JSON.stringify(draft) === JSON.stringify(planOf(previous)))) {
    Object.assign(draft, planOf(current))
  }
}, { immediate: true })

function clearPasswords() {
  password.value = ''
  passwordConfirmation.value = ''
}

watch(passwordAction, clearPasswords)
watch(() => props.visible, (visible) => {
  if (!visible) {
    confirmPlain.value = false
    if (passwordAction.value === 'replace') passwordAction.value = 'keep'
    clearPasswords()
  }
})
watch(() => [draft.cron, draft.timezone], () => { previewTimes.value = [] })
watch(dirty, (value) => { if (value) saved.value = false })

async function preview() {
  if (previewing.value) return
  previewing.value = true
  error.value = ''
  previewTimes.value = []
  const cron = draft.cron.trim()
  const zone = draft.timezone.trim()
  try {
    const result = await previewBackupSchedule(cron, zone)
    if (cron === draft.cron.trim() && zone === draft.timezone.trim()) {
      previewZone.value = zone
      previewTimes.value = result.times
    }
  } catch (err) {
    error.value = err instanceof ApiError ? err.message : '预览失败，请重试'
  } finally { previewing.value = false }
}

function requestSave() {
  if (saving.value || !dirty.value) return
  error.value = ''
  if (passwordAction.value === 'replace' && (!password.value || password.value !== passwordConfirmation.value)) {
    error.value = '请输入新密码并确认两次输入一致'
    return
  }
  if (draft.enabled && draft.envelope === 'age-v1' && (passwordAction.value === 'clear' ||
    (passwordAction.value === 'keep' && !props.schedule.password_configured))) {
    error.value = '启用加密计划需要已配置的备份密码'
    return
  }
  if (draft.enabled && draft.envelope === 'gzip') confirmPlain.value = true
  else void save()
}

async function save() {
  if (saving.value) return
  confirmPlain.value = false
  saving.value = true
  saved.value = false
  const update = { ...draft, cron: draft.cron.trim(), timezone: draft.timezone.trim() }
  const nextPassword = passwordAction.value === 'keep' ? undefined : passwordAction.value === 'clear' ? '' : password.value
  clearPasswords()
  try {
    const result = await saveBackupSchedule({ ...update, password: nextPassword })
    Object.assign(draft, planOf(result))
    passwordAction.value = 'keep'
    emit('saved', result)
    saved.value = true
  } catch (err) {
    error.value = err instanceof ApiError ? err.message : '保存计划失败，请重试'
  } finally { saving.value = false }
}
</script>

<template>
  <section class="space-y-4" aria-label="定时备份">
    <h3 class="font-medium">定时备份</h3>
    <div class="space-y-1 text-sm text-text-secondary break-words">
      <div>备份目录：{{ schedule.backup_directory.path }}（{{ schedule.backup_directory.available ? '可用' : '不可用' }}）</div>
      <div v-if="schedule.state === 'pending_takeover'">计划等待管理员接管后台任务</div>
      <div v-else-if="schedule.next_run_at">下次执行：{{ backupTime(schedule.next_run_at, schedule.timezone) }}</div>
      <div v-if="schedule.last_run">
        最近执行：{{ backupTime(schedule.last_run.scheduled_for || schedule.last_run.created_at, schedule.timezone) }}
        · {{ backupJobLabels[schedule.last_run.state] }}<span v-if="schedule.last_run.error"> · {{ schedule.last_run.error }}</span>
      </div>
      <div v-else>暂无执行记录</div>
    </div>
    <Alert v-if="schedule.diagnostic" type="warning" show-icon :message="schedule.diagnostic" />
    <Form layout="vertical" :model="draft" :disabled="saving" @finish="requestSave">
      <Form.Item label="启用定时备份" html-for="backup-schedule-enabled">
        <Switch id="backup-schedule-enabled" v-model:checked="draft.enabled" aria-label="启用定时备份" />
      </Form.Item>
      <div class="grid gap-x-4 sm:grid-cols-2">
        <Form.Item label="五段 Cron" html-for="backup-schedule-cron">
          <Input id="backup-schedule-cron" v-model:value="draft.cron" placeholder="0 3 * * *" />
        </Form.Item>
        <Form.Item label="IANA 时区" html-for="backup-schedule-timezone">
          <Input id="backup-schedule-timezone" v-model:value="draft.timezone" placeholder="Asia/Shanghai" />
        </Form.Item>
      </div>
      <Button :loading="previewing" :disabled="!draft.cron.trim() || !draft.timezone.trim()" @click="preview">预览执行时间</Button>
      <ul v-if="previewTimes.length" class="mt-2 text-sm text-text-secondary">
        <li v-for="time in previewTimes" :key="time">{{ backupTime(time, previewZone) }}</li>
      </ul>
      <Form.Item label="保留天数" html-for="backup-schedule-retention" class="mt-4!">
        <InputNumber id="backup-schedule-retention" v-model:value="draft.retention_days" :min="1" :max="365" :precision="0" />
      </Form.Item>
      <Form.Item label="备份封装">
        <Radio.Group v-model:value="draft.envelope" :options="backupEnvelopeOptions" aria-label="定时备份封装" />
        <Alert class="mt-2!" :type="draft.envelope === 'gzip' ? 'warning' : 'info'" show-icon
               :message="draft.envelope === 'gzip' ? plainBackupRisk : encryptedBackupRisk" />
      </Form.Item>
      <Form.Item :label="schedule.password_configured ? '定时备份密码（已配置）' : '定时备份密码（未配置）'">
        <Radio.Group v-model:value="passwordAction" class="flex! flex-wrap gap-2" aria-label="定时备份密码选项">
          <Radio value="keep">保留当前状态</Radio><Radio value="replace">设置新密码</Radio>
          <Radio value="clear" :disabled="!schedule.password_configured">清除已保存密码</Radio>
        </Radio.Group>
      </Form.Item>
      <template v-if="passwordAction === 'replace'">
        <Form.Item label="新定时备份密码" html-for="backup-schedule-password">
          <Input.Password id="backup-schedule-password" v-model:value="password" autocomplete="new-password" placeholder="至少 8 个字符" />
        </Form.Item>
        <Form.Item label="确认定时备份密码" html-for="backup-schedule-confirmation">
          <Input.Password id="backup-schedule-confirmation" v-model:value="passwordConfirmation" autocomplete="new-password" />
        </Form.Item>
      </template>
      <Alert v-if="error" type="error" show-icon :message="error" class="mb-3!" />
      <Alert v-else-if="saved" type="success" show-icon message="定时备份计划已保存" class="mb-3!" />
      <Button html-type="submit" type="primary" :disabled="!dirty || !draft.retention_days" :loading="saving">保存定时计划</Button>
    </Form>
    <ConfirmModal :open="confirmPlain" title="启用明文定时备份" danger :content="plainBackupRisk"
                  @confirm="save" @update:open="confirmPlain = false" />
  </section>
</template>
