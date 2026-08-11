<script setup lang="ts">
import { computed } from 'vue'
import { formatBogota } from '@/lib/gio'
import type { ExportRow } from '@/lib/export'
import ExportMenu from './ExportMenu.vue'

const props = defineProps<{ exportRows: ExportRow[] }>()

const MAX_ROWS_SHOWN = 500
const visibleRows = computed(() => props.exportRows.slice(0, MAX_ROWS_SHOWN))
const truncated = computed(() => props.exportRows.length > MAX_ROWS_SHOWN)

function formatFecha(iso: string): string {
  // Always Bogotá time (where the equipment is) — see lib/gio.ts.
  return formatBogota(iso, { day: '2-digit', month: 'short', year: 'numeric' })
    + ' ' + formatBogota(iso, { hour: '2-digit', minute: '2-digit' })
}

function formatValor(v: number | null): string {
  if (v == null) return '—'
  if (Math.abs(v) >= 1000) return v.toLocaleString('es-CO', { maximumFractionDigits: 2 })
  return v.toLocaleString('es-CO', { maximumFractionDigits: 4 })
}
</script>

<template>
  <div>
    <!-- Table toolbar -->
    <div class="flex items-center justify-between gap-2 px-5 py-2.5 border-b border-epm-gray-100">
      <span class="text-[11px] font-mono font-semibold text-epm-gray-400 uppercase tracking-wider">
        Datos
        <span v-if="truncated" class="normal-case font-normal text-epm-gray-300">
          — mostrando {{ MAX_ROWS_SHOWN }} de {{ exportRows.length.toLocaleString('es-CO') }} (exportar trae todo)
        </span>
      </span>
      <ExportMenu :rows="exportRows" />
    </div>

    <!-- Table -->
    <div class="overflow-x-auto max-h-[400px] overflow-y-auto">
      <table class="w-full text-sm">
        <thead>
          <tr class="bg-epm-gray-50 sticky top-0 z-10">
            <th class="text-left px-4 py-2.5 text-[11px] font-bold uppercase tracking-widest text-epm-gray-500">Fecha</th>
            <th class="text-left px-4 py-2.5 text-[11px] font-bold uppercase tracking-widest text-epm-gray-500">Señal</th>
            <th class="text-right px-4 py-2.5 text-[11px] font-bold uppercase tracking-widest text-epm-gray-500">Valor</th>
            <th class="text-left px-4 py-2.5 text-[11px] font-bold uppercase tracking-widest text-epm-gray-500">Unidades</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="(row, i) in visibleRows"
            :key="i"
            class="border-t border-epm-gray-100 hover:bg-epm-gray-50/50 transition-colors"
          >
            <td class="px-4 py-2 font-mono text-xs text-epm-gray-500 whitespace-nowrap">{{ formatFecha(row.fecha) }}</td>
            <td class="px-4 py-2 text-foreground">{{ row.senal }}</td>
            <td class="px-4 py-2 font-mono font-semibold text-right text-epm-forest">{{ formatValor(row.valor) }}</td>
            <td class="px-4 py-2 text-epm-gray-400">{{ row.unidades || '—' }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</template>
