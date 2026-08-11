<script setup lang="ts">
import { computed } from 'vue'
import { Chart, registerables } from 'chart.js'
import 'chartjs-adapter-date-fns'
import { Line } from 'vue-chartjs'
import { useDashboardStore } from '@/stores/dashboard'
import { toChartDisplayInstant } from '@/lib/gio'
import { Maximize2, Minimize2, Layers, Minus } from 'lucide-vue-next'

Chart.register(...registerables)

const store = useDashboardStore()
const multiSignal = computed(() => store.selectedSignals.length > 1)

/** Compute the visible time span in days to pick the right X-axis format */
const visibleSpanDays = computed(() => {
  let min = Infinity
  let max = -Infinity
  for (const sig of store.selectedSignals) {
    const values = store.chartData[sig.senalId] || []
    for (const v of values) {
      const t = new Date(v.fecha).getTime()
      if (t < min) min = t
      if (t > max) max = t
    }
  }
  if (min === Infinity) return 7
  return (max - min) / 86400000
})

const chartData = computed(() => ({
  datasets: store.selectedSignals.map(sig => {
    const values = store.chartData[sig.senalId] || []
    return {
      label: sig.label + (sig.unidades ? ` (${sig.unidades})` : ''),
      data: values.map(v => ({
        // Shifted so Chart.js's date-fns adapter — which only ever reads the
        // BROWSER's own local time fields — displays Bogotá wall-clock time
        // regardless of the viewer's own system timezone. See lib/gio.ts.
        x: toChartDisplayInstant(new Date(v.fecha)).getTime(),
        y: store.normalized
          ? store.normalizeValue(sig.senalId, v.valor)
          : v.valor,
        _raw: v.valor,
      })),
      borderColor: sig.color,
      backgroundColor: sig.color + '20',
      fill: store.showFill,
      pointRadius: values.length < 150 ? 2 : 0,
      pointHoverRadius: 4,
      borderWidth: 2,
      tension: 0.25,
    }
  }),
}))

const chartOptions = computed(() => {
  const span = visibleSpanDays.value

  // Pick time unit and format based on visible span
  let timeUnit: 'hour' | 'day' | 'week' | 'month' = 'hour'
  let tooltipFormat = 'dd MMM yyyy HH:mm'
  if (span > 180) {
    timeUnit = 'month'
    tooltipFormat = 'MMM yyyy'
  } else if (span > 30) {
    timeUnit = 'week'
    tooltipFormat = 'dd MMM yyyy'
  } else if (span > 3) {
    timeUnit = 'day'
    tooltipFormat = 'dd MMM yyyy HH:mm'
  }

  return {
    responsive: true,
    maintainAspectRatio: false,
    interaction: { mode: 'index' as const, intersect: false },
    plugins: {
      legend: {
        display: true,
        position: 'top' as const,
        labels: {
          color: '#6d6d6d',
          font: { family: "'JetBrains Mono', monospace", size: 11 },
          boxWidth: 12, boxHeight: 2, padding: 16,
          usePointStyle: true, pointStyle: 'line' as const,
        },
      },
      tooltip: {
        backgroundColor: '#1a1a1a',
        titleColor: '#ffffff',
        bodyColor: '#d1d1d1',
        borderColor: '#4f4f4f',
        borderWidth: 1,
        titleFont: { family: "'JetBrains Mono', monospace", size: 11 },
        bodyFont: { family: "'JetBrains Mono', monospace", size: 11 },
        padding: 10,
        callbacks: {
          label(ctx: any) {
            const raw = ctx.raw?._raw
            const lbl = ctx.dataset.label || ''
            // Truncate label for readability
            const short = lbl.length > 30 ? lbl.slice(0, 28) + '…' : lbl
            if (store.normalized && raw != null) {
              const pct = ctx.parsed.y?.toFixed(1)
              return `${short}: ${raw.toLocaleString('es-CO', { maximumFractionDigits: 4 })} (${pct}%)`
            }
            const val = ctx.parsed.y
            if (val == null) return `${short}: —`
            return `${short}: ${val.toLocaleString('es-CO', { maximumFractionDigits: 4 })}`
          },
        },
      },
    },
    scales: {
      x: {
        type: 'time' as const,
        time: {
          unit: timeUnit,
          tooltipFormat,
          displayFormats: {
            hour: 'HH:mm',
            day: 'dd MMM',
            week: 'dd MMM',
            month: 'MMM yyyy',
          },
        },
        grid: { color: '#f0f0f0' },
        ticks: {
          color: '#8B8D8E',
          font: { family: "'JetBrains Mono', monospace", size: 10 },
          maxRotation: 45,
          autoSkip: true,
          maxTicksLimit: 18,
        },
        border: { color: '#e4e4e4' },
      },
      y: {
        grid: { color: '#f0f0f0' },
        ticks: {
          color: '#8B8D8E',
          font: { family: "'JetBrains Mono', monospace", size: 10 },
          callback: store.normalized
            ? (v: string | number) => `${Number(v).toFixed(0)}%`
            : undefined,
        },
        border: { color: '#e4e4e4' },
        min: store.normalized ? 0 : undefined,
        max: store.normalized ? 100 : undefined,
        title: store.normalized
          ? { display: true, text: 'Normalizado 0–100%', color: '#8B8D8E', font: { family: "'JetBrains Mono', monospace", size: 10 } }
          : { display: false },
      },
    },
    animation: { duration: 400 },
  }
})
</script>

<template>
  <div>
    <!-- Chart-only toolbar -->
    <div class="flex items-center gap-2 px-5 py-2.5 border-b border-epm-gray-100">
      <span class="text-[11px] font-mono font-semibold text-epm-gray-400 uppercase tracking-wider mr-1">
        Serie Temporal
      </span>

      <!-- Normalize toggle -->
      <button
        v-if="multiSignal"
        class="inline-flex items-center gap-1 px-2 py-1 rounded-md text-[11px] font-mono font-semibold border transition-all duration-150"
        :class="store.normalized
          ? 'bg-epm-forest text-white border-epm-forest'
          : 'border-epm-gray-200 text-epm-gray-500 hover:border-epm-gray-300'"
        @click="store.toggleNormalized()"
      >
        <component :is="store.normalized ? Minimize2 : Maximize2" :size="11" />
        {{ store.normalized ? '0–100%' : 'Normalizar' }}
      </button>

      <!-- Fill toggle -->
      <button
        class="inline-flex items-center gap-1 px-2 py-1 rounded-md text-[11px] font-mono font-semibold border transition-all duration-150"
        :class="store.showFill
          ? 'bg-epm-gray-700 text-white border-epm-gray-700'
          : 'border-epm-gray-200 text-epm-gray-500 hover:border-epm-gray-300'"
        @click="store.toggleFill()"
      >
        <component :is="store.showFill ? Layers : Minus" :size="11" />
        {{ store.showFill ? 'Área' : 'Línea' }}
      </button>
    </div>

    <!-- Normalization bounds banner -->
    <div
      v-if="store.normalized"
      class="px-5 py-1.5 bg-epm-gray-50 border-b border-epm-gray-100 flex items-center gap-3 text-[10px] font-mono overflow-x-auto"
    >
      <span class="text-epm-gray-500 font-semibold shrink-0">MIN–MAX:</span>
      <span
        v-for="sig in store.selectedSignals"
        :key="sig.senalId"
        class="inline-flex items-center gap-1 shrink-0"
        :style="{ color: sig.color }"
      >
        <span class="w-1.5 h-1.5 rounded-full" :style="{ backgroundColor: sig.color }" />
        {{ sig.label.split(' > ').pop() }}
        <template v-if="store.signalBounds[sig.senalId]">
          [{{ store.signalBounds[sig.senalId].min.toLocaleString('es-CO', { maximumFractionDigits: 2 }) }}
          →
          {{ store.signalBounds[sig.senalId].max.toLocaleString('es-CO', { maximumFractionDigits: 2 }) }}]
        </template>
      </span>
    </div>

    <!-- Chart -->
    <div class="relative h-[400px] p-4">
      <Line :data="chartData" :options="chartOptions" />
    </div>
  </div>
</template>
