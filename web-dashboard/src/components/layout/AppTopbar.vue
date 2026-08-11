<script setup lang="ts">
import { ref, onMounted, onUnmounted } from 'vue'
import EpmLogo from './EpmLogo.vue'
import { BOGOTA_TZ } from '@/lib/gio'

const clock = ref('')
let timer: ReturnType<typeof setInterval>

function tick() {
  // Bogotá time (where the equipment is), not the viewer's own system clock.
  clock.value = new Date().toLocaleTimeString('es-CO', {
    hour: '2-digit', minute: '2-digit', second: '2-digit', timeZone: BOGOTA_TZ,
  })
}

onMounted(() => {
  tick()
  timer = setInterval(tick, 1000)
})

onUnmounted(() => clearInterval(timer))
</script>

<template>
  <header class="sticky top-0 z-50 flex items-center justify-between gap-6 px-6 py-3 bg-white border-b border-border backdrop-blur-sm bg-white/95">
    <!-- Brand -->
    <div class="flex items-center gap-4 shrink-0">
      <EpmLogo :size="100" />
      <div class="hidden sm:block border-l border-epm-gray-200 pl-4">
        <h1 class="text-base font-bold font-display text-epm-forest-800 leading-tight">ROC Monitor</h1>
        <span class="text-xs text-epm-gray-500">Panel de Control</span>
      </div>
    </div>

    <!-- Clock -->
    <div class="flex items-center gap-2 shrink-0">
      <span class="w-2 h-2 rounded-full bg-epm-citric animate-pulse" />
      <span class="font-mono text-sm text-epm-gray-500 min-w-[68px]">{{ clock }}</span>
    </div>
  </header>
</template>
