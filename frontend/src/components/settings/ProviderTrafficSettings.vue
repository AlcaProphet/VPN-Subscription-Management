<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { Alert, Button, Card, Input, InputNumber, Switch, Tag } from 'ant-design-vue'
import dayjs from 'dayjs'
import AppSelect from '@/components/AppSelect.vue'
import ConfirmModal from '@/components/ConfirmModal.vue'
import ProviderTrafficSample from '@/components/ProviderTrafficSample.vue'
import { Notify } from '@/components/Notify'
import { ApiError } from '@/api/request'
import { useSystemStore } from '@/stores/system'
import {
  createProviderTrafficAccountWithHost, createProviderTrafficHost,
  deleteProviderTrafficAccount, deleteProviderTrafficHost,
  getProviderTrafficSettings, getProviderTrafficTask, refreshProviderTrafficHost,
  saveProviderTrafficAccount, saveProviderTrafficHost, saveProviderTrafficSite,
  type ProviderTrafficAccount, type ProviderTrafficHost, type ProviderTrafficPlatform,
  type ProviderTrafficSettings, type ProviderTrafficSite, type ProviderTrafficTask,
} from '@/api/providerTraffic'

const emit = defineEmits<{ 'dirty-change': [dirty: boolean] }>()
const system = useSystemStore()
const settings = ref<ProviderTrafficSettings>()
const site = reactive({ enabled: false, home_enabled: false, interval_minutes: null as number | null })
const loadError = ref('')
const siteError = ref('')
const writing = ref('')
const responseAvailable = ref<boolean>()
const checkingAvailability = ref(false)
const available = computed(() => responseAvailable.value && !checkingAvailability.value && system.status?.advanced_mode !== true)
const canWrite = computed(() => available.value && !writing.value)
const siteDirty = computed(() => {
  const saved = settings.value
  return !!saved && (site.enabled !== saved.enabled || site.home_enabled !== saved.home_enabled
    || site.interval_minutes !== saved.interval_minutes)
})

interface EditRow<T, D> {
  saved: T | null
  revision: string
  draft: D
  error: string
}

type HostDraft = ReturnType<typeof hostDraft>
type HostRow = EditRow<ProviderTrafficHost, HostDraft> & {
  provider: string
  submitting: boolean
  task?: ProviderTrafficTask
  taskReadFailed: boolean
}
type AccountRow = EditRow<ProviderTrafficAccount, ReturnType<typeof accountDraft>> & { provider: string }

function hostDraft(saved?: ProviderTrafficHost) {
  return {
    name: saved?.name ?? '', instance_id: saved?.instance_id ?? '', enabled: saved?.enabled ?? false,
    half_remaining: saved?.half_remaining ?? false, account_id: saved?.account_id ?? '', credential: '',
  }
}

function accountDraft(saved?: ProviderTrafficAccount) {
  return { name: saved?.name ?? '', credential: '' }
}

const hosts = reactive<Record<string, HostRow>>({})
const accounts = reactive<Record<string, AccountRow>>({})
const add = ref<{
  provider: string
  draft: HostDraft
  accountSource: 'existing' | 'new'
  accountName: string
  error: string
}>()
const confirmation = ref<{ kind: 'host' | 'account'; id: string; revision: string; name: string }>()
const catalog = computed(() => settings.value?.catalog ?? [])
const hostPlatforms = computed(() => catalog.value.map((platform) => ({
  platform,
  rows: Object.entries(hosts).filter(([, row]) => row.provider === platform.id),
})).filter(({ rows }) => rows.length))
const accountRows = computed(() => [
  ...(settings.value?.accounts ?? []).map(({ id }) => [id, accounts[id]] as const),
  ...Object.entries(accounts).filter(([, row]) => !row.saved),
])
const accountPlatforms = computed(() => catalog.value.filter(({ credential_scope }) => credential_scope === 'account').map((platform) => ({
  platform,
  rows: accountRows.value.filter(([, row]) => row.provider === platform.id),
})).filter(({ rows }) => rows.length))
const platformOptions = computed(() => catalog.value.map(({ id, label }) => ({ value: id, label })))
const addingPlatform = computed(() => catalog.value.find((platform) => platform.id === add.value?.provider))
const hasConflict = (row: HostRow | AccountRow) => row.revision !== row.saved?.revision

function hostDirty(row: HostRow) {
  const saved = row.saved
  return !saved || row.draft.name !== saved.name || row.draft.instance_id !== saved.instance_id
    || row.draft.enabled !== saved.enabled || row.draft.half_remaining !== saved.half_remaining
    || row.draft.account_id !== (saved.account_id ?? '') || row.draft.credential !== ''
}

function accountDirty(row: AccountRow) {
  return !row.saved || row.draft.name !== row.saved.name || row.draft.credential !== ''
}

watch(() => siteDirty.value || !!add.value || Object.values(hosts).some(hostDirty)
  || Object.values(accounts).some(accountDirty), (dirty) => emit('dirty-change', dirty))

function useLatestHost(id: string, row: HostRow) {
  if (!row.saved) {
    delete hosts[id]
    return
  }
  row.revision = row.saved.revision
  row.draft = hostDraft(row.saved)
  row.error = ''
}

function useLatestAccount(id: string, row: AccountRow) {
  if (!row.saved) {
    delete accounts[id]
    return
  }
  row.revision = row.saved.revision
  row.draft = accountDraft(row.saved)
  row.error = ''
}

function boundHosts(id: string) {
  return Object.values(hosts).flatMap(({ saved }) => saved?.account_id === id ? [saved] : [])
}

function platformAccounts(provider: string) {
  return (settings.value?.accounts ?? []).filter((account) => account.provider === provider)
}

function configuredAccounts(provider: string) {
  return platformAccounts(provider).filter((account) => account.credential_configured)
}

function accountOptions(provider: string, currentId?: string) {
  const options = platformAccounts(provider)
    .filter(({ id, credential_configured }) => credential_configured || id === currentId)
    .map(({ id, name, credential_configured }) => ({
      value: id, label: credential_configured ? name : '待配置账号', disabled: !credential_configured,
    }))
  if (currentId !== undefined && !options.some(({ value }) => value === currentId)) {
    options.unshift({ value: currentId, label: '待配置账号', disabled: true })
  }
  return options
}

function applySettings(data: ProviderTrafficSettings, submitted = '') {
  checkingAvailability.value = false
  responseAvailable.value = data.available
  if (!data.available) {
    confirmation.value = undefined
    return
  }
  const previous = settings.value
  if (submitted === 'site' || !previous || site.enabled === previous.enabled) site.enabled = data.enabled
  if (submitted === 'site' || !previous || site.home_enabled === previous.home_enabled) site.home_enabled = data.home_enabled
  if (submitted === 'site' || !previous || site.interval_minutes === previous.interval_minutes) site.interval_minutes = data.interval_minutes

  const hostIds = new Set(data.hosts.map(({ id }) => id))
  for (const item of data.hosts) {
    const row = hosts[item.id]
    if (!row) {
      hosts[item.id] = {
        saved: item, provider: item.provider, revision: item.revision, draft: hostDraft(item),
        error: '', submitting: false, taskReadFailed: false,
      }
      continue
    }
    const reset = submitted === 'host-' + item.id || !hostDirty(row)
    if (row.saved?.revision !== item.revision || !data.enabled || !item.enabled) {
      row.task = undefined
      row.taskReadFailed = false
    }
    row.saved = item
    if (reset && (submitted === 'host-' + item.id || row.revision !== item.revision)) useLatestHost(item.id, row)
  }
  for (const [id, row] of Object.entries(hosts)) {
    if (hostIds.has(id)) continue
    if (submitted === 'host-' + id || !hostDirty(row)) delete hosts[id]
    else {
      row.saved = null
      row.task = undefined
      row.taskReadFailed = false
    }
  }

  const accountIds = new Set(data.accounts.map(({ id }) => id))
  for (const item of data.accounts) {
    const row = accounts[item.id]
    if (!row) {
      accounts[item.id] = { saved: item, provider: item.provider, revision: item.revision, draft: accountDraft(item), error: '' }
      continue
    }
    const reset = submitted === 'account-' + item.id || !accountDirty(row)
    row.saved = item
    if (reset && (submitted === 'account-' + item.id || row.revision !== item.revision)) useLatestAccount(item.id, row)
  }
  for (const [id, row] of Object.entries(accounts)) {
    if (accountIds.has(id)) continue
    if (submitted === 'account-' + id || !accountDirty(row)) delete accounts[id]
    else row.saved = null
  }
  settings.value = data
}

const FAST_POLL_MS = 1_500
const IDLE_POLL_MS = 15_000
let active = false
let timer: number | undefined
let reading: AbortController | undefined

function stopReading() {
  window.clearTimeout(timer)
  reading?.abort()
  reading = undefined
}

function scheduleRead(delay: number) {
  window.clearTimeout(timer)
  if (active && !writing.value && system.status?.advanced_mode !== true) {
    timer = window.setTimeout(() => void readSettings(), delay)
  }
}

async function updateTask(row: HostRow, task: ProviderTrafficTask, signal: AbortSignal) {
  const host = row.saved
  if (!host) return
  try {
    const result = await getProviderTrafficTask(task, signal)
    if (signal.aborted || row.task !== task || row.saved?.revision !== result.revision
      || result.id !== task.id || result.host_id !== task.host_id || result.provider !== task.provider) return

    row.taskReadFailed = false
    if (result.status === 'queued' || result.status === 'running') {
      row.task = result
      return
    }
    // 终态后的同轮设置读取使用已提交的快照，避免旧任务覆盖更新的采集结果。
    row.task = undefined
    if (result.status === 'failed') Notify.error(`「${host.name}」手动采集：${result.result?.message || '采集失败'}`)
    if (result.status === 'discarded') Notify.warning(`「${host.name}」本次采集结果已丢弃`)
  } catch (err) {
    if (signal.aborted || row.task !== task) return
    if (err instanceof ApiError && err.status === 404) {
      row.task = undefined
      row.taskReadFailed = false
      Notify.warning(`「${host.name}」的采集任务已失效`)
    } else {
      row.taskReadFailed = true
    }
  }
}

async function readSettings() {
  if (!active || writing.value || reading || system.status?.advanced_mode === true) return
  const controller = new AbortController()
  reading = controller
  loadError.value = ''
  const { signal } = controller
  const tasks = Object.values(hosts).flatMap((row) => row.task ? [updateTask(row, row.task, signal)] : [])
  try {
    await Promise.all(tasks)
    if (signal.aborted) return
    const data = await getProviderTrafficSettings(signal)
    if (!signal.aborted) applySettings(data)
  } catch {
    if (!signal.aborted && (responseAvailable.value === undefined || checkingAvailability.value)) {
      loadError.value = '服务器剩余流量设置读取失败'
    }
  } finally {
    if (reading === controller) {
      reading = undefined
      const pending = Object.values(hosts).some(({ task, saved }) =>
        !!task || (settings.value?.enabled && saved?.enabled && saved.credential_configured && saved.status === 'waiting'))
      if (!loadError.value) scheduleRead(pending || tasks.length ? FAST_POLL_MS : IDLE_POLL_MS)
    }
  }
}

onMounted(() => {
  active = true
  if (system.status?.advanced_mode !== true) void readSettings()
})
onBeforeUnmount(() => {
  active = false
  stopReading()
})
watch(() => system.status?.advanced_mode, (advanced, previous) => {
  if (advanced) {
    stopReading()
    confirmation.value = undefined
    for (const row of Object.values(hosts)) {
      row.task = undefined
      row.taskReadFailed = false
    }
  } else if (previous === true) {
    checkingAvailability.value = true
    scheduleRead(0)
  }
})

function errorText(err: unknown) {
  return err instanceof Error && err.message ? err.message : '操作失败，请重试'
}

async function write(key: string, save: () => Promise<ProviderTrafficSettings>, onError: (message: string) => void) {
  if (!canWrite.value) return
  stopReading()
  writing.value = key
  try {
    const data = await save()
    if (!active) return
    applySettings(data, key)
    if (key === 'add') add.value = undefined
    Notify.success(key === 'add' ? '主机已保存' : '服务器流量设置已更新')
  } catch (err) {
    if (active) onError(errorText(err))
  } finally {
    writing.value = ''
    confirmation.value = undefined
    scheduleRead(FAST_POLL_MS)
  }
}

function saveSite() {
  const current = settings.value
  if (!current || !siteDirty.value) return
  const minutes = site.interval_minutes
  if (minutes === null || !Number.isInteger(minutes)
    || minutes < current.min_interval_minutes || minutes > current.max_interval_minutes) {
    siteError.value = `采集周期须为 ${current.min_interval_minutes}–${current.max_interval_minutes} 分钟的整数`
    return
  }
  siteError.value = ''
  const payload: ProviderTrafficSite = { ...site, interval_minutes: minutes }
  void write('site', () => saveProviderTrafficSite(payload), (message) => { siteError.value = message })
}

function startAdd() {
  const platform = catalog.value[0]
  if (!canWrite.value || !platform) return
  add.value = { provider: platform.id, draft: hostDraft(), accountSource: 'new', accountName: '', error: '' }
  selectPlatform()
}

function selectPlatform() {
  const form = add.value
  if (!form) return
  form.draft.credential = ''
  form.draft.account_id = ''
  form.accountName = ''
  form.error = ''
  form.accountSource = configuredAccounts(form.provider).length ? 'existing' : 'new'
}

function nameValid(name: string) {
  return !!name && Array.from(name).length <= 64
}

function hostFields(draft: HostDraft, platform: ProviderTrafficPlatform) {
  const name = draft.name.trim()
  const instance_id = draft.instance_id.trim()
  if (!nameValid(name)) throw new Error('显示名称须为 1–64 个字符')
  if (!/^[1-9][0-9]*$/.test(instance_id)) throw new Error(`${platform.instance_label} 须为正十进制整数`)
  return { name, instance_id, half_remaining: draft.half_remaining }
}

function submitAdd() {
  const form = add.value
  const platform = addingPlatform.value
  if (!form || !platform) return
  form.error = ''
  try {
    const fields = hostFields(form.draft, platform)
    const credential = form.draft.credential.trim()
    const account_id = form.draft.account_id
    const setError = (message: string) => { form.error = message }
    if (platform.credential_scope === 'host') {
      if (!credential) throw new Error(`请输入 ${platform.credential_label}`)
      void write('add', () => createProviderTrafficHost(platform.id, { ...fields, credential }), setError)
    } else if (form.accountSource === 'existing') {
      if (!configuredAccounts(platform.id).some(({ id }) => id === account_id)) throw new Error('请选择已配置凭据的账号')
      void write('add', () => createProviderTrafficHost(platform.id, { ...fields, account_id }), setError)
    } else {
      const name = form.accountName.trim()
      if (!nameValid(name)) throw new Error('账号名称须为 1–64 个字符')
      if (!credential) throw new Error(`请输入 ${platform.credential_label}`)
      void write('add', () => createProviderTrafficAccountWithHost({ name, credential, host: fields }), setError)
    }
  } catch (err) {
    form.error = errorText(err)
  }
}

function saveHost(row: HostRow, platform: ProviderTrafficPlatform) {
  const saved = row.saved
  if (!saved || hasConflict(row) || !hostDirty(row)) return
  row.error = ''
  try {
    const fields = hostFields(row.draft, platform)
    const credential = row.draft.credential.trim()
    const account_id = row.draft.account_id
    if (platform.credential_scope === 'host' && fields.instance_id !== saved.instance_id && !credential) {
      throw new Error(`更换实例时请输入新的 ${platform.credential_label}`)
    }
    if (platform.credential_scope === 'account' && (!saved.account_id || account_id !== saved.account_id
      || fields.instance_id !== saved.instance_id) && !configuredAccounts(platform.id).some(({ id }) => id === account_id)) {
      throw new Error('请选择已配置凭据的账号')
    }
    const payload = { ...fields, enabled: row.draft.enabled, revision: row.revision }
    void write('host-' + saved.id, () => saveProviderTrafficHost(platform.id, saved.id, {
      ...payload,
      ...(credential ? { credential } : {}),
      ...(account_id && account_id !== saved.account_id ? { account_id } : {}),
    }), (message) => { row.error = message })
  } catch (err) {
    row.error = errorText(err)
  }
}

function saveAccount(row: AccountRow) {
  if (!row.saved || hasConflict(row) || !accountDirty(row)) return
  const { id } = row.saved
  const name = row.draft.name.trim()
  if (!nameValid(name)) {
    row.error = '账号名称须为 1–64 个字符'
    return
  }
  row.error = ''
  const credential = row.draft.credential.trim()
  void write('account-' + id, () => saveProviderTrafficAccount(id, {
    name, revision: row.revision, ...(credential ? { credential } : {}),
  }), (message) => { row.error = message })
}

function confirmDelete() {
  const target = confirmation.value
  if (!target || !canWrite.value) return
  const { id, kind, revision } = target
  const row = kind === 'host' ? hosts[id] : accounts[id]
  if (!row || row.saved?.revision !== revision || (kind === 'account' && boundHosts(id).length)) {
    confirmation.value = undefined
    if (row) row.error = '设置已变化，请重新确认'
    return
  }
  row.error = ''
  void write(kind + '-' + id, () => kind === 'host'
    ? deleteProviderTrafficHost(row.provider, id, revision)
    : deleteProviderTrafficAccount(id, revision), (message) => { row.error = message })
}

function canRefresh(row: HostRow) {
  return canWrite.value && settings.value?.enabled && row.saved?.enabled
    && !row.submitting && !row.task && !hostDirty(row) && !hasConflict(row)
}

async function refresh(row: HostRow) {
  const saved = row.saved
  if (!saved || !canRefresh(row)) return
  const current = () => active && available.value && settings.value?.enabled && row.saved?.enabled
    && row.saved.revision === saved.revision && hosts[saved.id] === row
  row.error = ''
  row.taskReadFailed = false
  row.submitting = true
  try {
    const task = await refreshProviderTrafficHost(saved.provider, saved.id, saved.revision)
    if (current() && task.host_id === saved.id && task.provider === saved.provider && task.revision === saved.revision) {
      row.task = task
      scheduleRead(0)
    }
  } catch (err) {
    if (current()) row.error = errorText(err)
  } finally {
    row.submitting = false
  }
}
</script>

<template>
  <Card id="provider-traffic" title="服务器剩余流量" size="small">
    <Alert v-if="system.status?.advanced_mode === true || (!checkingAvailability && responseAvailable === false)"
           type="info" show-icon message="仅在基础模式下可用" />
    <div v-else-if="loadError" class="flex flex-col items-start gap-2">
      <Alert type="error" show-icon :message="loadError" />
      <Button size="small" @click="readSettings">重试</Button>
    </div>
    <div v-else-if="!settings || checkingAvailability" class="text-sm text-text-tertiary">加载中…</div>
    <div v-else class="flex max-w-2xl flex-col gap-4">
      <section class="provider-traffic-total grid justify-items-start gap-2" aria-labelledby="provider-traffic-site-title">
        <h3 id="provider-traffic-site-title" class="font-medium">采集与展示</h3>
        <label class="flex items-center gap-2 text-sm">
          <Switch v-model:checked="site.enabled" aria-label="启用自动采集" :disabled="!!writing" />
          启用自动采集
        </label>
        <label class="flex items-center gap-2 text-sm">
          <Switch v-model:checked="site.home_enabled" aria-label="成员首页展示" :disabled="!!writing" />
          成员首页展示
        </label>
        <label class="flex flex-wrap items-center gap-2 text-sm">
          采集周期（分钟）
          <InputNumber :value="site.interval_minutes ?? undefined" aria-label="采集周期（分钟）"
                       :placeholder="`${settings.min_interval_minutes}–${settings.max_interval_minutes}`" :disabled="!!writing"
                       @update:value="site.interval_minutes = typeof $event === 'number' ? $event : null" />
        </label>
        <Button type="primary" size="small" :loading="writing === 'site'" :disabled="!canWrite || !siteDirty" @click="saveSite">
          保存采集设置
        </Button>
        <Alert v-if="siteError" type="error" show-icon :message="siteError" />
      </section>

      <section class="grid min-w-0 gap-3 border-t border-border-subtle pt-3" aria-labelledby="provider-traffic-hosts-title">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <h3 id="provider-traffic-hosts-title" class="font-medium">主机绑定</h3>
          <Button v-if="!add" :disabled="!canWrite || !catalog.length" @click="startAdd">添加主机</Button>
        </div>
        <p v-if="!add && !hostPlatforms.length" class="rounded-lg bg-surface-subtle px-3 py-4 text-center text-sm text-text-secondary">
          未启动，待添加
        </p>
        <form v-if="add && addingPlatform" class="provider-traffic-add grid min-w-0 gap-3 rounded-lg border border-border-subtle bg-surface-subtle p-3"
              aria-label="添加主机" @submit.prevent="submitAdd">
          <div class="grid min-w-0 gap-1 text-sm">
            <label for="provider-traffic-platform">平台</label>
            <AppSelect id="provider-traffic-platform" v-model:value="add.provider" :options="platformOptions"
                       class="w-full min-w-0" :disabled="!!writing" @change="selectPlatform" />
          </div>
          <label class="grid min-w-0 gap-1 text-sm">
            显示名称
            <Input v-model:value="add.draft.name" aria-label="显示名称" :disabled="!!writing" />
          </label>
          <label class="grid min-w-0 gap-1 text-sm">
            {{ addingPlatform.instance_label }}
            <Input v-model:value="add.draft.instance_id" :aria-label="addingPlatform.instance_label" inputmode="numeric" :disabled="!!writing" />
          </label>
          <template v-if="addingPlatform.credential_scope === 'account'">
            <div class="grid min-w-0 gap-1 text-sm">
              <label for="provider-traffic-account-source">账号来源</label>
              <AppSelect id="provider-traffic-account-source" v-model:value="add.accountSource" class="w-full min-w-0"
                         :disabled="!!writing" :options="[
                           { value: 'new', label: '新建账号' },
                           { value: 'existing', label: '选择已有账号', disabled: !configuredAccounts(add.provider).length },
                         ]" @change="add.draft.credential = ''; add.error = ''" />
            </div>
            <div v-if="add.accountSource === 'existing'" class="grid min-w-0 gap-1 text-sm">
              <label for="provider-traffic-add-account">账号</label>
              <AppSelect id="provider-traffic-add-account" :value="add.draft.account_id || undefined"
                         :options="accountOptions(add.provider)" placeholder="选择账号" class="w-full min-w-0"
                         :disabled="!!writing" @update:value="add.draft.account_id = $event" />
            </div>
            <label v-else class="grid min-w-0 gap-1 text-sm">
              账号名称
              <Input v-model:value="add.accountName" aria-label="账号名称" :disabled="!!writing" />
            </label>
          </template>
          <label v-if="addingPlatform.credential_scope === 'host' || add.accountSource === 'new'" class="grid min-w-0 gap-1 text-sm">
            {{ addingPlatform.credential_label }}
            <Input.Password v-model:value="add.draft.credential" :aria-label="addingPlatform.credential_label"
                            autocomplete="new-password" :disabled="!!writing" />
          </label>
          <label class="flex items-center gap-2 text-sm">
            <Switch v-model:checked="add.draft.half_remaining" aria-label="新主机余量折半" :disabled="!!writing" />
            余量折半
          </label>
          <Alert v-if="add.error" type="error" show-icon :message="add.error" />
          <div class="flex flex-wrap items-center gap-2">
            <Button type="primary" html-type="submit" :loading="writing === 'add'" :disabled="!canWrite">保存</Button>
            <Button :disabled="!!writing" @click="add = undefined">取消</Button>
          </div>
        </form>

        <section v-for="{ platform, rows } in hostPlatforms" :key="platform.id" class="grid min-w-0 gap-2" :aria-label="platform.label">
          <h4 class="font-medium">{{ platform.label }}</h4>
          <div v-for="[id, row] in rows" :key="id"
               class="provider-traffic-row grid min-w-0 gap-2 rounded-lg border border-border-subtle p-3">
            <div class="flex flex-wrap gap-2 text-sm">
              <span class="break-all font-medium">{{ row.saved?.name ?? row.draft.name }}</span>
              <Tag v-if="row.saved">{{ row.saved.enabled ? '已启用' : '已停用' }}</Tag>
              <Tag v-if="row.saved">{{ row.saved.credential_configured ? '凭据已保存' : '凭据未配置' }}</Tag>
            </div>
            <label class="grid min-w-0 gap-1 text-sm">
              显示名称
              <Input v-model:value="row.draft.name" aria-label="显示名称" :disabled="!!writing" />
            </label>
            <label class="grid min-w-0 gap-1 text-sm">
              {{ platform.instance_label }}
              <Input v-model:value="row.draft.instance_id" :aria-label="platform.instance_label" inputmode="numeric" :disabled="!!writing" />
            </label>
            <Input.Password v-if="platform.credential_scope === 'host'" v-model:value="row.draft.credential"
                            :aria-label="platform.credential_label" :placeholder="`${platform.credential_label}（留空保留原凭据）`"
                            autocomplete="new-password" :disabled="!!writing" />
            <div v-else class="grid min-w-0 gap-1 text-sm">
              <label :for="`provider-traffic-bound-account-${id}`">绑定账号</label>
              <AppSelect :id="`provider-traffic-bound-account-${id}`" v-model:value="row.draft.account_id"
                         :options="accountOptions(platform.id, row.draft.account_id)" class="w-full min-w-0" :disabled="!!writing" />
            </div>
            <div class="flex flex-wrap gap-3 text-sm">
              <label class="flex items-center gap-2">
                <Switch v-model:checked="row.draft.enabled" aria-label="启用主机采集" :disabled="!!writing" />启用主机采集
              </label>
              <label class="flex items-center gap-2">
                <Switch v-model:checked="row.draft.half_remaining" aria-label="余量折半" :disabled="!!writing" />余量折半
              </label>
            </div>

            <div v-if="hasConflict(row)" class="grid justify-items-start gap-2">
              <Alert type="warning" show-icon message="绑定已在其他操作中更改。采用最新设置会清除本主机草稿。" />
              <Button size="small" :disabled="!!writing" @click="useLatestHost(id, row)">采用最新绑定</Button>
            </div>
            <div class="flex flex-wrap gap-2">
              <Button type="primary" size="small" :loading="writing === 'host-' + id"
                      :disabled="!canWrite || hasConflict(row) || !hostDirty(row)" @click="saveHost(row, platform)">保存主机</Button>
              <Button size="small" :loading="row.submitting" :disabled="!canRefresh(row)" @click="refresh(row)">立即采集</Button>
              <Button v-if="row.saved" size="small" danger :disabled="!canWrite"
                      @click="confirmation = { kind: 'host', id, name: row.saved.name, revision: row.saved.revision }">解除绑定</Button>
            </div>
            <div v-if="row.saved" class="grid gap-1 rounded bg-surface-subtle p-2 text-sm" aria-live="polite">
              <span v-if="!row.saved.enabled">主机已停用</span>
              <span v-else-if="!settings.enabled">采集已暂停</span>
              <span v-else-if="row.task">{{ row.task.status === 'queued' ? '采集已排队' : '采集中' }}</span>
              <span v-else-if="row.saved.status === 'waiting'">等待采集</span>
              <span v-else-if="row.saved.status === 'error'" class="text-danger">
                {{ row.saved.latest_success ? '更新失败' : '采集失败' }}<template v-if="row.saved.result?.message"> · {{ row.saved.result.message }}</template>
              </span>
              <ProviderTrafficSample v-if="row.saved.latest_success" :sample="row.saved.latest_success"
                                     :half="row.saved.half_remaining" :previous="row.saved.status === 'error' || !settings.enabled || !row.saved.enabled" />
              <span v-if="row.saved.attempted_at" class="text-xs text-text-secondary">
                最近尝试 {{ dayjs(row.saved.attempted_at).format('YYYY-MM-DD HH:mm:ss') }}
              </span>
              <span v-if="row.saved.result?.hint" class="text-xs text-text-secondary">{{ row.saved.result.hint }}</span>
              <span v-if="row.taskReadFailed" class="text-xs text-text-secondary">采集任务状态读取失败，正在重试</span>
            </div>
            <Alert v-if="row.error" type="error" show-icon :message="row.error" />
          </div>
        </section>
      </section>

      <section v-for="{ platform, rows } in accountPlatforms" :key="platform.id" class="grid min-w-0 gap-3 border-t border-border-subtle pt-3"
               :aria-labelledby="`provider-traffic-accounts-${platform.id}`">
        <h3 :id="`provider-traffic-accounts-${platform.id}`" class="font-medium">{{ platform.label }} 账号</h3>
        <div v-for="[id, row] in rows" :key="id"
             class="provider-traffic-account grid min-w-0 gap-2 rounded-lg border border-border-subtle p-3">
          <div class="flex flex-wrap gap-2 text-sm">
            <span class="break-all font-medium">{{ row.saved?.name ?? row.draft.name }}</span>
            <Tag v-if="row.saved">{{ row.saved.credential_configured ? '凭据已保存' : '凭据未配置' }}</Tag>
          </div>
          <div class="break-all text-xs text-text-secondary">
            关联主机：{{ boundHosts(id).map(host => host.name).join('、') || '无' }}
          </div>
          <Input v-model:value="row.draft.name" aria-label="账号名称" placeholder="账号名称" :disabled="!!writing" />
          <Input.Password v-model:value="row.draft.credential" :aria-label="`新 ${platform.credential_label}`"
                          :placeholder="`新 ${platform.credential_label}（留空保留原凭据）`" autocomplete="new-password" :disabled="!!writing" />
          <div v-if="hasConflict(row)" class="grid justify-items-start gap-2">
            <Alert type="warning" show-icon message="账号已在其他操作中更改。采用最新设置会清除本账号草稿。" />
            <Button size="small" :disabled="!!writing" @click="useLatestAccount(id, row)">采用最新账号</Button>
          </div>
          <div class="flex flex-wrap gap-2">
            <Button type="primary" size="small" :loading="writing === 'account-' + id"
                    :disabled="!canWrite || hasConflict(row) || !accountDirty(row)" @click="saveAccount(row)">保存账号</Button>
            <Button v-if="row.saved" size="small" danger :disabled="!canWrite || !!boundHosts(id).length"
                    @click="confirmation = { kind: 'account', id, name: row.saved.name, revision: row.saved.revision }">删除账号</Button>
          </div>
          <Alert v-if="row.error" type="error" show-icon :message="row.error" />
        </div>
      </section>
    </div>
  </Card>
  <ConfirmModal :open="!!confirmation" :title="confirmation?.kind === 'account' ? '删除流量采集账号' : '解除服务器流量绑定'"
                :content="confirmation?.kind === 'account' ? `将删除账号 ${confirmation.name} 及其凭据。` : `将解除 ${confirmation?.name ?? ''} 的绑定并清除其采集结果。`"
                danger :loading="!!writing" @confirm="confirmDelete" @update:open="confirmation = undefined" />
</template>
