<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { Alert, Button, Form, Input, Progress, Radio, Result } from 'ant-design-vue'
import { ApiError } from '@/api/request'
import {
  adjustRestoreAddress, authorizeRestore, cancelRestore, commitRestore, detectBackupEnvelope,
  getRestoreAvailability, getRestoreStatus, startRestoreOidc, uploadRestore,
  type RestoreAddressChange, type RestorePhase, type RestoreStatus,
} from '@/api/setupRestore'
import ConfirmModal from '@/components/ConfirmModal.vue'
import { appPath } from '@/utils/appPath'

const emit = defineEmits<{ login: []; back: [] }>()
const props = defineProps<{ canReturn: boolean }>()

const phaseLabels: Record<RestorePhase, string> = {
  authorized: '已授权，等待上传', receiving: '正在接收备份', validating: '正在预检备份',
  needs_address: '需要修正站点地址', needs_oidc: '等待原管理员完成 OIDC 验证',
  ready_to_commit: '预检通过，可以提交恢复', switching: '正在切换业务数据',
  succeeded: '正在等待业务就绪', rolled_back: '恢复已回滚', canceled: '恢复已取消', expired: '恢复窗口已过期',
}
const status = ref<RestoreStatus>()
const availability = ref<boolean>()
const reauthorize = ref(false)
const error = ref('')
const connectionError = ref('')
const operationCode = ref('')
const file = ref<File>()
const fileInput = ref<HTMLInputElement>()
const envelope = ref<Awaited<ReturnType<typeof detectBackupEnvelope>>>()
const password = ref('')
const progress = ref(0)
const busy = ref<'authorize' | 'upload' | 'address' | 'oidc' | 'commit' | 'cancel'>()
const confirm = ref<'commit' | 'cancel'>()
const address = reactive<RestoreAddressChange>({ frontend_url: '', callback_mode: 'keep', callback_url: '' })
const editAddress = ref(false)
const connection = new AbortController()
let upload: AbortController | undefined
let refresh: Promise<void> | undefined
let timer: ReturnType<typeof setTimeout> | undefined
let readVersion = 0
let awaitingStatus = false

const phase = computed(() => status.value?.state)
const completed = computed(() => phase.value === 'succeeded' && status.value?.business_ready === true)
const closed = computed(() => phase.value === 'canceled' || phase.value === 'expired' || phase.value === 'rolled_back')
const canUpload = computed(() => phase.value === 'authorized' || phase.value === 'needs_address' ||
  phase.value === 'needs_oidc' || phase.value === 'ready_to_commit')
const canCancel = computed(() => canUpload.value || phase.value === 'receiving' || phase.value === 'validating')
const prepared = computed(() => phase.value === 'needs_address' || phase.value === 'needs_oidc' || phase.value === 'ready_to_commit')
const entry = window.location.origin + appPath('')
const secureEntry = window.location.protocol === 'https:'
const needsOtherEntry = computed(() => phase.value === 'needs_oidc' && status.value?.addresses?.login_base_url !== entry)
const fileTooLarge = computed(() => !!file.value && file.value.size > (status.value?.upload_limit_bytes ?? 0))

function clearFile() {
  readVersion += 1
  file.value = undefined
  envelope.value = undefined
  password.value = ''
  if (fileInput.value) fileInput.value.value = ''
}

function clearAddress() {
  editAddress.value = false
  Object.assign(address, { frontend_url: '', callback_mode: 'keep', callback_url: '' })
}

function showError(err: unknown, fallback: string) {
  error.value = err instanceof ApiError ? err.message : fallback
}

function refreshStatus(): Promise<void> {
  if (refresh) return refresh
  clearTimeout(timer)
  refresh = readStatus().finally(() => {
    refresh = undefined
    if (connection.signal.aborted) return
    if (awaitingStatus || connectionError.value || phase.value === 'receiving' || phase.value === 'validating' ||
      phase.value === 'switching' || (phase.value === 'succeeded' && !completed.value)) {
      timer = setTimeout(() => { void refreshStatus() }, connectionError.value ? 2500 : 1200)
    }
  })
  return refresh
}

async function readAvailability() {
  try {
    availability.value = (await getRestoreAvailability(connection.signal)).available
    connectionError.value = ''
  } catch {
    if (!connection.signal.aborted) connectionError.value = '恢复窗口暂时无法查询，正在重试。'
  }
}

async function readStatus() {
  try {
    status.value = await getRestoreStatus(connection.signal)
    awaitingStatus = false
    connectionError.value = ''
    if (phase.value === 'switching') error.value = ''
    if (completed.value || closed.value) {
      operationCode.value = ''
      clearFile()
      clearAddress()
    }
    if (closed.value) await readAvailability()
  } catch (err) {
    if (connection.signal.aborted) return
    if (err instanceof ApiError && [401, 403, 404].includes(err.status)) {
      status.value = undefined
      awaitingStatus = false
      clearFile()
      clearAddress()
      await readAvailability()
      return
    }
    connectionError.value = '暂时无法读取恢复状态，正在重新连接。'
  }
}

// 若操作发出前已有在途查询，等它结束后再读取操作结果。
async function refreshAfterAction() {
  await refresh
  if (!connection.signal.aborted) await refreshStatus()
}

async function authorize() {
  const code = operationCode.value.trim()
  if (!secureEntry || busy.value || code.length !== 43) return
  busy.value = 'authorize'
  operationCode.value = ''
  error.value = ''
  try { await authorizeRestore(code) }
  catch (err) { showError(err, '恢复授权失败，请重新取得操作码') }
  finally {
    await refreshAfterAction()
    busy.value = undefined
  }
}

async function selectFile(event: Event) {
  const selected = (event.target as HTMLInputElement).files?.[0]
  const version = ++readVersion
  password.value = ''
  envelope.value = undefined
  file.value = selected
  error.value = ''
  if (!selected || fileTooLarge.value) return
  try {
    const detected = await detectBackupEnvelope(selected)
    if (readVersion === version) envelope.value = detected
  } catch {
    if (readVersion === version) error.value = '读取文件头失败，请重新选择备份文件'
  }
}

async function sendFile() {
  if (busy.value || !file.value || !envelope.value || fileTooLarge.value || (envelope.value === 'age-v1' && !password.value)) return
  busy.value = 'upload'
  progress.value = 0
  error.value = ''
  upload = new AbortController()
  const selected = file.value
  const filePassword = envelope.value === 'age-v1' ? password.value : ''
  password.value = ''
  const request = uploadRestore(selected, filePassword, upload.signal, (loaded) => {
    progress.value = Math.min(100, Math.floor(loaded * 100 / selected.size))
  })
  timer = setTimeout(() => { void refreshStatus() }, 650)
  try {
    await request
    clearFile()
    clearAddress()
  } catch (err) {
    if (!upload.signal.aborted) showError(err, '上传中断，请查看恢复状态后重试')
  } finally {
    upload = undefined
    await refreshAfterAction()
    if (busy.value === 'upload') busy.value = undefined
  }
}

async function saveAddress() {
  if (busy.value) return
  busy.value = 'address'
  error.value = ''
  try {
    await adjustRestoreAddress({ ...address, frontend_url: address.frontend_url.trim(),
      callback_url: address.callback_mode === 'explicit' ? address.callback_url.trim() : '' })
    clearAddress()
  } catch (err) { showError(err, '地址更新失败，请重试') }
  finally {
    await refreshAfterAction()
    busy.value = undefined
  }
}

async function verifyOidc() {
  if (busy.value || needsOtherEntry.value) return
  busy.value = 'oidc'
  error.value = ''
  try {
    const { authorization_url } = await startRestoreOidc()
    window.location.assign(authorization_url)
  } catch (err) {
    showError(err, '无法启动 OIDC 验证，请检查登录入口和回调地址')
    busy.value = undefined
  }
}

async function confirmAction() {
  const action = confirm.value
  if (!action || (busy.value && !(action === 'cancel' && busy.value === 'upload'))) return
  confirm.value = undefined
  busy.value = action
  error.value = ''
  try {
    if (action === 'cancel') {
      await cancelRestore()
      upload?.abort()
      clearFile()
    } else {
      awaitingStatus = true
      await commitRestore()
    }
  } catch (err) {
    if (action !== 'commit' || (err instanceof ApiError && err.status >= 400 && err.status < 500)) {
      showError(err, '操作失败，请刷新状态后重试')
    } else {
      error.value = '提交响应中断，正在查询本次恢复结果。'
    }
  } finally {
    await refreshAfterAction()
    if (busy.value === action) busy.value = undefined
  }
}

onMounted(() => { void refreshStatus() })
onBeforeUnmount(() => {
  clearTimeout(timer)
  connection.abort()
  upload?.abort()
  operationCode.value = ''
  clearFile()
})
</script>

<template>
  <section class="space-y-4" aria-label="整站恢复">
    <Result v-if="completed" status="success" title="恢复完成" sub-title="请用原站账号重新登录，管理员登录后可在面板配置中接管后台任务。">
      <template #extra><Button type="primary" @click="emit('login')">前往登录</Button></template>
    </Result>
    <template v-else>
      <h2 class="text-lg font-semibold">整站恢复</h2>
      <Alert v-if="connectionError" type="warning" show-icon :message="connectionError" />
      <Alert v-if="error || (phase !== 'canceled' && status?.error)" type="error" show-icon :message="error || status?.error" />
      <Alert v-if="status" :type="phase === 'rolled_back' || phase === 'expired' ? 'warning' : 'info'"
             show-icon :message="phaseLabels[status.state]" />

      <template v-if="!status || closed">
        <Alert v-if="!secureEntry" type="warning" show-icon message="请切换到此站点的 HTTPS 入口后输入操作码。" />
        <Alert v-if="availability !== undefined" :type="availability ? 'info' : 'warning'" show-icon
               :message="availability ? '恢复窗口已开启' : '当前没有可用的恢复窗口'"
               :description="availability ? undefined : '请由部署者检查开窗命令的返回结果。若提示目标数据冲突，请核对所列目录或改用空数据卷。'" />
        <p class="text-sm text-text-secondary break-words">
          在空白 Production 目标通过同源 HTTPS 访问。部署者以服务用户执行 <code>server restore open</code>，
          然后输入一次性操作码。找回同一操作时，执行 <code>server restore reauthorize</code> 并输入新的操作码。
        </p>
        <Button v-if="!status && secureEntry && availability === false && !reauthorize" @click="reauthorize = true">重新授权已有操作</Button>
        <Form v-if="secureEntry && (availability || (!status && reauthorize))" layout="vertical" :model="{}" @finish="authorize">
          <Form.Item label="一次性操作码" html-for="restore-code">
            <Input.Password id="restore-code" v-model:value="operationCode" autocomplete="off" />
          </Form.Item>
          <Button type="primary" html-type="submit" :disabled="operationCode.trim().length !== 43" :loading="busy === 'authorize'">授权恢复</Button>
        </Form>
      </template>

      <div v-if="canUpload && status" class="space-y-3">
        <p v-if="status.upload_limit_bytes" class="text-sm text-text-secondary">当前上传上限 {{ status.upload_limit_bytes.toLocaleString() }} 字节。</p>
        <template v-if="status.upload_limit_bytes">
          <label for="restore-file" class="block font-medium">{{ prepared ? '重新选择整站备份' : '整站备份文件' }}</label>
          <input id="restore-file" ref="fileInput" type="file" accept=".vpnbackup,application/octet-stream"
                 class="block w-full text-sm" :disabled="!!busy" @change="selectFile" />
          <Alert v-if="fileTooLarge" type="error" show-icon message="文件超过当前目标的上传上限" />
          <Alert v-else-if="envelope === null" type="error" show-icon
                 message="无法识别整站备份文件头，请选择 .vpnbackup 文件"
                 description="持有旧版备份时，请在原版本恢复可用站点，再升级并生成新版备份。" />
          <div v-if="envelope === 'age-v1'">
            <label for="restore-file-password" class="block mb-1">备份文件密码</label>
            <Input.Password id="restore-file-password" v-model:value="password" autocomplete="off" :disabled="!!busy" />
          </div>
          <Button :type="prepared ? 'default' : 'primary'" :loading="busy === 'upload'"
                  :disabled="!!busy || !envelope || fileTooLarge || (envelope === 'age-v1' && !password)" @click="sendFile">上传并预检</Button>
        </template>
      </div>

      <div v-if="busy === 'upload'" class="space-y-2">
        <Progress :percent="progress" :status="phase === 'validating' ? 'success' : 'active'" />
        <p class="text-sm text-text-secondary">{{ progress === 100 ? '文件已发送，正在等待服务器预检结果。' : '正在上传文件。' }}</p>
        <Button v-if="progress < 100" @click="upload?.abort()">中止上传</Button>
      </div>

      <template v-if="prepared">
        <ul v-if="status?.addresses" class="space-y-1 text-sm break-all">
          <li>站点地址：{{ status.addresses.frontend_url || '未指定' }}</li>
          <li v-if="status.addresses.login_base_url">OIDC 登录入口：{{ status.addresses.login_base_url }}</li>
          <li v-if="status.addresses.callback_url">完整 OIDC 回调 URI：{{ status.addresses.callback_url }}（请在提供方登记）</li>
        </ul>
        <Alert v-if="needsOtherEntry" type="warning" show-icon
               message="请修正回调，或从上方 OIDC 登录入口打开 Setup，再用新操作码重新授权同一操作。" />
        <Form v-if="editAddress || phase === 'needs_address'" layout="vertical" :model="address" :disabled="!!busy" @finish="saveAddress">
          <Form.Item label="目标站点地址" html-for="restore-site-url">
            <Input id="restore-site-url" v-model:value="address.frontend_url" :placeholder="status?.addresses?.frontend_url || entry" />
            <Button type="link" class="px-0!" @click="address.frontend_url = entry">使用当前入口</Button>
          </Form.Item>
          <Form.Item label="OIDC 回调地址">
            <Radio.Group v-model:value="address.callback_mode" class="flex! flex-wrap gap-2" aria-label="OIDC 回调地址处理方式">
              <Radio value="keep">沿用备份</Radio>
              <Radio value="derive">按站点地址推导</Radio>
              <Radio value="explicit">指定回调地址</Radio>
            </Radio.Group>
          </Form.Item>
          <Form.Item v-if="address.callback_mode === 'explicit'" label="完整回调 URI" html-for="restore-callback-url">
            <Input id="restore-callback-url" v-model:value="address.callback_url" />
          </Form.Item>
          <Button html-type="submit" :disabled="!!busy || (address.callback_mode === 'explicit' && !address.callback_url.trim())"
                  :loading="busy === 'address'">保存地址</Button>
          <Button v-if="phase !== 'needs_address'" type="link" @click="clearAddress">收起</Button>
        </Form>
        <div v-else class="flex flex-wrap gap-2">
          <Button @click="editAddress = true">调整地址</Button>
          <Button v-if="phase === 'needs_oidc'" type="primary" :disabled="!!busy || needsOtherEntry" :loading="busy === 'oidc'" @click="verifyOidc">验证原管理员 OIDC</Button>
          <Button v-if="phase === 'ready_to_commit'" type="primary" :disabled="!!busy" @click="confirm = 'commit'">提交恢复</Button>
        </div>
      </template>

      <div class="flex flex-wrap gap-2">
        <Button :disabled="busy === 'authorize'" @click="refreshStatus">刷新恢复状态</Button>
        <Button v-if="canCancel" danger :disabled="!!busy && busy !== 'upload'" @click="confirm = 'cancel'">取消恢复</Button>
        <Button v-if="props.canReturn && !busy && !canCancel && phase !== 'switching' && phase !== 'succeeded'" @click="emit('back')">返回首次配置</Button>
      </div>
    </template>
    <ConfirmModal :open="!!confirm" :title="confirm === 'commit' ? '提交整站恢复' : '取消整站恢复'" danger
                  :content="confirm === 'commit' ? '系统将切换到已预检的站点数据，期间业务暂不可用。完成后请使用原站账号重新登录。' : '本次上传及候选数据将被清理；如需继续，请由部署者重新开窗。'"
                  @update:open="confirm = undefined" @confirm="confirmAction" />
  </section>
</template>
