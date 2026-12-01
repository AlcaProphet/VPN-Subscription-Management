<script setup lang="ts">
import dayjs from 'dayjs'
import type { ProviderTrafficSample } from '@/api/providerTraffic'

defineProps<{ sample: ProviderTrafficSample; half: boolean; previous: boolean }>()
</script>

<template>
  <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
    <span>
      {{ half ? '估算可用余量（50%）' : '剩余' }}
      <span class="font-medium">{{ sample.remaining.toFixed(2) }}</span> {{ sample.unit }}
    </span>
    <span v-if="sample.used !== undefined">已用 {{ sample.used.toFixed(2) }} {{ sample.unit }}</span>
    <span v-if="sample.total !== undefined">总量 {{ sample.total.toFixed(2) }} {{ sample.unit }}</span>
    <span class="text-xs text-text-secondary">
      {{ previous ? '上次成功' : '采集于' }}
      <time :datetime="sample.sampled_at">{{ dayjs(sample.sampled_at).format('YYYY-MM-DD HH:mm:ss') }}</time>
    </span>
  </div>
</template>
