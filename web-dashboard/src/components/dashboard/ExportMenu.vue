<script setup lang="ts">
import { ref } from 'vue'
import { onClickOutside, onKeyStroke } from '@vueuse/core'
import { Download, ChevronDown, FileSpreadsheet, FileJson, Braces } from 'lucide-vue-next'
import type { ExportFormat, ExportRow } from '@/lib/export'
import { downloadExport } from '@/lib/export'

const props = defineProps<{ rows: ExportRow[] }>()

const open = ref(false)
const root = ref<HTMLElement | null>(null)

const formats: Array<{ id: ExportFormat; label: string; hint: string; icon: typeof FileSpreadsheet }> = [
  { id: 'csv', label: 'CSV', hint: 'Excel, hojas de cálculo', icon: FileSpreadsheet },
  { id: 'json', label: 'JSON', hint: 'Un arreglo, para scripts', icon: FileJson },
  { id: 'jsonl', label: 'JSON Lines', hint: 'Un objeto por línea, streaming', icon: Braces },
]

function pick(format: ExportFormat) {
  downloadExport(props.rows, format, 'roc-monitor')
  open.value = false
}

onClickOutside(root, () => { open.value = false })
onKeyStroke('Escape', () => { open.value = false })
</script>

<template>
  <div ref="root" class="relative">
    <button
      class="inline-flex items-center gap-1.5 px-3 py-1.5 rounded-lg border border-border text-sm text-epm-gray-500 hover:text-epm-forest hover:border-epm-forest transition-colors disabled:opacity-40 disabled:pointer-events-none"
      :disabled="rows.length === 0"
      :aria-expanded="open"
      aria-haspopup="menu"
      @click="open = !open"
    >
      <Download :size="14" />
      Exportar
      <ChevronDown :size="13" class="transition-transform" :class="open ? 'rotate-180' : ''" />
    </button>

    <Transition
      enter-active-class="transition duration-100 ease-out"
      enter-from-class="opacity-0 scale-95 -translate-y-1"
      enter-to-class="opacity-100 scale-100 translate-y-0"
      leave-active-class="transition duration-75 ease-in"
      leave-from-class="opacity-100 scale-100"
      leave-to-class="opacity-0 scale-95"
    >
      <div
        v-if="open"
        role="menu"
        class="absolute right-0 z-20 mt-1.5 w-56 rounded-lg border border-border bg-white shadow-lg shadow-black/5 py-1 origin-top-right"
      >
        <button
          v-for="f in formats"
          :key="f.id"
          role="menuitem"
          class="w-full flex items-start gap-2.5 px-3 py-2 text-left hover:bg-epm-gray-50 transition-colors"
          @click="pick(f.id)"
        >
          <component :is="f.icon" :size="15" class="text-epm-forest mt-0.5 shrink-0" />
          <span class="flex flex-col">
            <span class="text-[13px] font-semibold text-foreground font-mono">{{ f.label }}</span>
            <span class="text-[11px] text-epm-gray-400">{{ f.hint }}</span>
          </span>
        </button>
      </div>
    </Transition>
  </div>
</template>
