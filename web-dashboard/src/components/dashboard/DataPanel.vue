<script setup lang="ts">
import { computed, ref, onMounted, watch } from 'vue'
import { LineChart, Table2, X } from 'lucide-vue-next'
import { useDashboardStore } from '@/stores/dashboard'
import TimeSeriesChart from './TimeSeriesChart.vue'
import DataTable from './DataTable.vue'
import type { ExportRow } from '@/lib/export'

const store = useDashboardStore()

const tab = ref<'chart' | 'table'>('chart')
const hasData = computed(() => store.selectedSignals.length > 0)

// Full, sorted export rows — shared between DataTable (which caps the
// on-screen render for perf) and its export menu (which must not).
const exportRows = computed<ExportRow[]>(() => {
  const all: ExportRow[] = []
  for (const sig of store.selectedSignals) {
    const values = store.chartData[sig.senalId] || []
    for (const v of values) {
      all.push({ fecha: v.fecha, senal: sig.label, valor: v.valor, unidades: sig.unidades })
    }
  }
  all.sort((a, b) => new Date(b.fecha).getTime() - new Date(a.fecha).getTime())
  return all
})

// ── shared date range controls (apply to both tabs — they decide what data
// is loaded, not how it's displayed) ────────────────────────────────────
const rangeBtns = [
  { label: '24h', days: 1 },
  { label: '7d', days: 7 },
  { label: '30d', days: 30 },
  { label: '90d', days: 90 },
  { label: '1a', days: 365 },
  { label: 'Todo', days: 0 },
]
const activeRange = ref(7)
const dateFrom = ref('')
const dateTo = ref('')

async function selectRange(days: number) {
  activeRange.value = days
  dateFrom.value = ''
  dateTo.value = ''
  await store.setRange(days)
}

async function onDateChange() {
  if (dateFrom.value && dateTo.value) {
    activeRange.value = -1
    await store.setCustomRange(dateFrom.value, dateTo.value)
  }
}

watch(() => store.rangeDays, (v) => { activeRange.value = v })
onMounted(() => { activeRange.value = store.rangeDays })
</script>

<template>
  <div class="rounded-xl border border-border bg-white overflow-hidden">
    <!-- Header: tabs + date range (shared by both tabs) -->
    <div class="flex items-center justify-between px-5 py-3 border-b border-border flex-wrap gap-3">
      <!-- Tab switcher -->
      <div class="flex gap-0.5 bg-epm-gray-50 rounded-lg p-0.5">
        <button
          class="inline-flex items-center gap-1.5 font-mono text-[12px] font-semibold px-3 py-1.5 rounded-md transition-all"
          :class="tab === 'chart'
            ? 'bg-epm-forest text-white shadow-sm'
            : 'text-epm-gray-500 hover:text-foreground hover:bg-white'"
          @click="tab = 'chart'"
        >
          <LineChart :size="13" />
          Gráfico
        </button>
        <button
          class="inline-flex items-center gap-1.5 font-mono text-[12px] font-semibold px-3 py-1.5 rounded-md transition-all"
          :class="tab === 'table'
            ? 'bg-epm-forest text-white shadow-sm'
            : 'text-epm-gray-500 hover:text-foreground hover:bg-white'"
          @click="tab = 'table'"
        >
          <Table2 :size="13" />
          Tabla
          <span
            v-if="exportRows.length > 0"
            class="text-[10px] font-bold px-1.5 rounded-full"
            :class="tab === 'table' ? 'bg-white/20' : 'bg-epm-gray-200 text-epm-gray-500'"
          >
            {{ exportRows.length.toLocaleString('es-CO') }}
          </span>
        </button>
      </div>

      <!-- Date range -->
      <div class="flex items-center gap-3 flex-wrap">
        <div class="flex items-center gap-1.5 text-sm text-epm-gray-500">
          <label class="text-[10px] font-mono">Desde</label>
          <input
            v-model="dateFrom"
            type="date"
            class="font-mono text-[11px] bg-epm-gray-50 border border-border rounded-md px-1.5 py-1 text-foreground focus:border-epm-forest focus:outline-none"
            @change="onDateChange"
          />
          <label class="text-[10px] font-mono">Hasta</label>
          <input
            v-model="dateTo"
            type="date"
            class="font-mono text-[11px] bg-epm-gray-50 border border-border rounded-md px-1.5 py-1 text-foreground focus:border-epm-forest focus:outline-none"
            @change="onDateChange"
          />
        </div>
        <div class="flex gap-0.5 bg-epm-gray-50 rounded-lg p-0.5">
          <button
            v-for="btn in rangeBtns"
            :key="btn.days"
            class="font-mono text-[11px] font-medium px-2 py-1 rounded-md transition-all"
            :class="activeRange === btn.days
              ? 'bg-epm-forest text-white shadow-sm'
              : 'text-epm-gray-500 hover:text-foreground hover:bg-white'"
            @click="selectRange(btn.days)"
          >
            {{ btn.label }}
          </button>
        </div>
      </div>
    </div>

    <!-- Empty state (shared — applies regardless of tab) -->
    <div v-if="!hasData" class="flex flex-col items-center justify-center gap-3 py-24 text-epm-gray-400">
      <svg viewBox="0 0 48 48" fill="none" width="48" height="48" class="opacity-30">
        <path d="M6 36l10-14 8 10 8-18 10 22" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>
      </svg>
      <p class="text-sm">Selecciona señales para visualizar</p>
      <p class="text-xs text-epm-gray-300">Con múltiples señales activa "Normalizar" para comparar</p>
    </div>

    <template v-else>
      <TimeSeriesChart v-show="tab === 'chart'" />
      <DataTable v-show="tab === 'table'" :export-rows="exportRows" />

      <!-- Selected signal chips (shared — shows what's plotted/tabulated) -->
      <div class="flex flex-wrap gap-1.5 px-5 py-3 border-t border-epm-gray-100">
        <button
          v-for="sig in store.selectedSignals"
          :key="sig.senalId"
          class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-full text-[11px] font-mono font-medium border transition-colors hover:opacity-80"
          :style="{
            borderColor: sig.color,
            backgroundColor: sig.color + '12',
            color: sig.color,
          }"
          @click="store.removeSignal(sig.senalId)"
        >
          <span>{{ sig.label }}</span>
          <X :size="11" />
        </button>
      </div>
    </template>
  </div>
</template>
