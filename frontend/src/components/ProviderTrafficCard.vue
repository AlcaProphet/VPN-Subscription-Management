<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { Alert, Card } from 'ant-design-vue'
import ProviderTrafficSample from '@/components/ProviderTrafficSample.vue'
import { getHomeProviderTraffic, PROVIDER_TRAFFIC_POLL_INTERVAL_MS, type ProviderTrafficHomeRow } from '@/api/providerTraffic'

const items = ref<ProviderTrafficHomeRow[]>([])
const loadError = ref('')
let timer: number | undefined
let requestSeq = 0

const groups = computed(() => {
  const platforms = new Map<string, { label: string; hosts: ProviderTrafficHomeRow[] }>()
  for (const item of items.value) {
    const group = platforms.get(item.provider)
    if (group) group.hosts.push(item)
    else platforms.set(item.provider, { label: item.provider_label, hosts: [item] })
  }
  return platforms
})

async function load() {
  const seq = ++requestSeq
  try {
    const data = await getHomeProviderTraffic()
    if (seq !== requestSeq) return
    items.value = data.usage
    loadError.value = ''
  } catch {
    if (seq === requestSeq) loadError.value = '服务器余量读取失败'
  }
}

onMounted(() => {
  void load()
  timer = window.setInterval(() => void load(), PROVIDER_TRAFFIC_POLL_INTERVAL_MS)
})
onBeforeUnmount(() => {
  requestSeq += 1
  window.clearInterval(timer)
})
</script>

<template>
  <Card v-if="loadError || groups.size" id="provider-traffic-home" class="shadow-xs">
    <h2 class="mb-2 text-sm font-medium">服务器剩余流量</h2>
    <Alert v-if="loadError" type="warning" show-icon :message="loadError" />
    <div v-else class="grid gap-3">
      <section v-for="[id, group] in groups" :key="id" :aria-label="group.label" class="grid min-w-0 gap-1">
        <h3 class="text-sm font-medium">{{ group.label }}</h3>
        <div v-for="item in group.hosts" :key="item.host_id"
             class="grid min-w-0 gap-1 rounded bg-surface-subtle p-2 text-sm sm:grid-cols-[minmax(7rem,1fr)_3fr] sm:gap-x-3">
          <span class="min-w-0 break-all text-text-secondary">{{ item.name }}</span>
          <div class="grid min-w-0 gap-1">
            <span v-if="item.paused" class="text-text-secondary">采集已暂停</span>
            <span v-else-if="item.status === 'waiting'" class="text-text-secondary">等待采集</span>
            <span v-else-if="item.status === 'error'" class="text-danger">{{ item.latest_success ? '更新失败' : '采集失败' }}</span>
            <ProviderTrafficSample v-if="item.latest_success" :sample="item.latest_success"
                                   :half="item.half_remaining" :previous="item.paused || item.status === 'error'" />
          </div>
        </div>
      </section>
    </div>
  </Card>
</template>
