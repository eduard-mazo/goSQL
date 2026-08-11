import { ref, computed } from 'vue'
import { defineStore } from 'pinia'
import type { GioSenal, GioValor, Station, OverviewRow, ValuePoint } from '@/types'
import { fetchCatalog, fetchValores } from '@/api/client'
import { compositeKey, senalKey, toGioDateTime, parseGioFecha, chunkDateRange } from '@/lib/gio'
import { cacheGet, cacheSet } from '@/lib/sessionCache'

/** Chart colors — high contrast, perceptually distinct for overlaid lines */
export const CHART_COLORS = [
  '#009653', // EPM forest green
  '#e04040', // red
  '#0082b6', // cerulean blue
  '#d56b00', // burnt orange
  '#8b5cf6', // violet
  '#d29922', // amber/gold
  '#ec4899', // pink
  '#1a9090', // teal
]

// "Todo" (all-time) range: sa/1001 always requires Desde/Hasta, so unbounded
// history is approximated as "a few years back" — plenty for this collector's
// realistic history, and bounded so chunkDateRange (below) doesn't generate
// an absurd number of requests for a fixed distant epoch that only grows
// more wasteful every year.
const ALL_TIME_LOOKBACK_YEARS = 3

// How far back to look for "latest value" when building the overview. A
// station going quiet for longer than this drops off the overview instead
// of showing a stale reading — a wide-but-bounded window avoids downloading
// full history just to find one row per signal (the same anti-pattern
// PushSQLiteToOracle was rewritten to avoid on the backend side).
const OVERVIEW_LOOKBACK_DAYS = 7

// GIO's sa/1001 has been observed to silently drop/truncate data for very
// wide date ranges (a multi-month dashboard query showed a gap for a period
// a narrower direct query returned real data for) — chart requests are
// split into windows of at most this many days and merged, instead of one
// big request. No known official limit from GIO; 30 is a conservative guess
// matching the UI's own "30d" preset, which is known to render correctly.
const MAX_CHART_RANGE_DAYS = 30

export interface SelectedSignal {
  senalId: number
  label: string
  color: string
  unidades: string
}

export const useDashboardStore = defineStore('dashboard', () => {
  // ── state ──────────────────────────────────────────────────────────
  // Full signal catalog from sa/1000 (no B1 filter) — fetched once per
  // browser tab and cached in sessionStorage. Every derived view (station
  // list, per-station signal picker) is computed from this in memory.
  const catalog = ref<GioSenal[]>([])
  const overview = ref<OverviewRow[]>([])
  const selectedStation = ref<string | null>(null)
  const selectedSignals = ref<SelectedSignal[]>([])
  const chartData = ref<Record<number, ValuePoint[]>>({})
  const rangeDays = ref(7)
  const customFrom = ref<string | null>(null)
  const customTo = ref<string | null>(null)
  const loading = ref(false)
  const normalized = ref(false)
  const showFill = ref(false)

  // ── catalog lookups ───────────────────────────────────────────────────
  const catalogBySenalId = computed(() => {
    const m = new Map<number, GioSenal>()
    for (const sig of catalog.value) m.set(sig.SENAL_ID, sig)
    return m
  })

  /** Distinct B1 values with signal counts — replaces the old /api/stations.
   * No active/inactive split: sa/1000's contract has no ACTIVO field. */
  const stations = computed<Station[]>(() => {
    const counts = new Map<string, number>()
    const order: string[] = []
    for (const sig of catalog.value) {
      if (!counts.has(sig.B1)) {
        counts.set(sig.B1, 0)
        order.push(sig.B1)
      }
      counts.set(sig.B1, counts.get(sig.B1)! + 1)
    }
    return order.map(name => ({ name, signal_count: counts.get(name)! }))
  })

  // ── getters ────────────────────────────────────────────────────────
  const filteredOverview = computed(() => {
    if (!selectedStation.value) return overview.value
    return overview.value.filter(r => r.b1 === selectedStation.value)
  })

  const overviewGrouped = computed(() => {
    const groups: Record<string, OverviewRow[]> = {}
    const order: string[] = []
    for (const row of filteredOverview.value) {
      const key = row.b1 || '?'
      if (!groups[key]) {
        groups[key] = []
        order.push(key)
      }
      groups[key].push(row)
    }
    return order.map(name => ({ name, signals: groups[name] }))
  })

  /** Per-signal min/max for normalization */
  const signalBounds = computed(() => {
    const bounds: Record<number, { min: number; max: number }> = {}
    for (const sig of selectedSignals.value) {
      const values = chartData.value[sig.senalId] || []
      let min = Infinity
      let max = -Infinity
      for (const v of values) {
        if (v.valor != null) {
          if (v.valor < min) min = v.valor
          if (v.valor > max) max = v.valor
        }
      }
      if (min !== Infinity && max !== -Infinity) {
        bounds[sig.senalId] = { min, max }
      }
    }
    return bounds
  })

  /** Normalize a value to 0–100 range using its signal's min/max, clamped */
  function normalizeValue(senalId: number, valor: number | null): number | null {
    if (valor == null) return null
    const b = signalBounds.value[senalId]
    if (!b || b.max === b.min) return 50 // flat line → middle
    const pct = ((valor - b.min) / (b.max - b.min)) * 100
    return Math.max(0, Math.min(100, pct))
  }

  function toggleNormalized() {
    normalized.value = !normalized.value
  }

  function toggleFill() {
    showFill.value = !showFill.value
  }

  // ── helpers ────────────────────────────────────────────────────────
  /** Returns the active chart range in GIO wire format (Desde/Hasta). */
  function getDateRange(): { desde: Date; hasta: Date } {
    if (customFrom.value && customTo.value) {
      // The <input type="date"> picker means "this calendar day in Bogotá"
      // (that's the equipment's own timezone) — not UTC. '-05:00' instead
      // of 'Z' here, same fix and same reason as parseGioFecha in lib/gio.ts.
      return {
        desde: new Date(customFrom.value + 'T00:00:00-05:00'),
        hasta: new Date(customTo.value + 'T23:59:59-05:00'),
      }
    }
    const hasta = new Date()
    const desde = rangeDays.value === 0
      ? new Date(hasta.getTime() - ALL_TIME_LOOKBACK_YEARS * 365 * 86400000)
      : new Date(hasta.getTime() - rangeDays.value * 86400000)
    return { desde, hasta }
  }

  // ── actions ────────────────────────────────────────────────────────
  /** Loads the full signal catalog (sa/1000, no B1) — sessionStorage-cached
   * for the life of the tab. Pass force=true to bypass the cache. */
  async function loadCatalog(force = false) {
    if (!force) {
      const cached = cacheGet<GioSenal[]>('catalog')
      if (cached) {
        catalog.value = cached
        return
      }
    }
    catalog.value = await fetchCatalog()
    cacheSet('catalog', catalog.value)
  }

  /** Builds the overview (latest value per signal) from sa/1001, one call per
   * station in parallel, over an OVERVIEW_LOOKBACK_DAYS window. Cached per
   * hour bucket so repeated loads within the hour are free. */
  async function loadOverview(force = false) {
    const bucket = new Date().toISOString().slice(0, 13) // hour resolution
    const cacheKey = `overview:${bucket}`
    if (!force) {
      const cached = cacheGet<OverviewRow[]>(cacheKey)
      if (cached) {
        overview.value = cached
        return
      }
    }

    const hasta = new Date()
    const desde = new Date(hasta.getTime() - OVERVIEW_LOOKBACK_DAYS * 86400000)
    const desdeStr = toGioDateTime(desde)
    const hastaStr = toGioDateTime(hasta)

    const perStation = await Promise.all(
      stations.value.map(st =>
        fetchValores({ b1: st.name }, desdeStr, hastaStr).catch(() => [] as GioValor[]),
      ),
    )

    // Reduce to the latest row per composite key. FECHA's fixed-width
    // "YYYY-MM-DD HH:MM:SS.mmm" format sorts lexicographically, so a plain
    // string comparison is enough — no date parsing needed here.
    const latestByKey = new Map<string, GioValor>()
    for (const rows of perStation) {
      for (const row of rows) {
        const key = compositeKey(row.B1, row.B2, row.B3, row.ELEMENT)
        const existing = latestByKey.get(key)
        if (!existing || row.FECHA > existing.FECHA) {
          latestByKey.set(key, row)
        }
      }
    }

    const rows: OverviewRow[] = catalog.value.map(sig => {
      const latest = latestByKey.get(senalKey(sig))
      return {
        senal_id: sig.SENAL_ID,
        b1: sig.B1,
        b2: sig.B2,
        b3: sig.B3,
        element: sig.ELEMENT,
        unidades: sig.UNIDADES,
        last_fecha: latest ? parseGioFecha(latest.FECHA) : null,
        last_valor: latest ? latest.VALOR : null,
      }
    })

    overview.value = rows
    cacheSet(cacheKey, rows)
  }

  /** Loads the catalog then the overview. Pass force=true to bypass the
   * sessionStorage caches (manual refresh). */
  async function loadAll(force = false) {
    loading.value = true
    try {
      await loadCatalog(force)
      await loadOverview(force)
    } finally {
      loading.value = false
    }
  }

  function selectStation(name: string | null) {
    selectedStation.value = name
  }

  function isSignalSelected(senalId: number): boolean {
    return selectedSignals.value.some(s => s.senalId === senalId)
  }

  async function toggleSignal(row: OverviewRow) {
    const idx = selectedSignals.value.findIndex(s => s.senalId === row.senal_id)
    if (idx >= 0) {
      selectedSignals.value.splice(idx, 1)
      delete chartData.value[row.senal_id]
      return
    }
    if (selectedSignals.value.length >= 8) {
      const removed = selectedSignals.value.shift()!
      delete chartData.value[removed.senalId]
    }
    const color = CHART_COLORS[selectedSignals.value.length % CHART_COLORS.length]
    selectedSignals.value.push({
      senalId: row.senal_id,
      label: `${row.b1} > ${row.b3} > ${row.element}`,
      color,
      unidades: row.unidades || '',
    })
    await loadSignalData(row.senal_id)
  }

  function removeSignal(senalId: number) {
    const idx = selectedSignals.value.findIndex(s => s.senalId === senalId)
    if (idx >= 0) {
      selectedSignals.value.splice(idx, 1)
      delete chartData.value[senalId]
    }
  }

  /** Loads chart values for one signal via sa/1001, resolving its B1/B2/B3/
   * ELEMENT from the cached catalog first (sa/1001 has no SENAL_ID param).
   *
   * The B2/B3/ELEMENT filters are sent, but never trusted blindly: GIO's
   * real sa/1001 may ignore filter params it doesn't recognize/implement and
   * return the whole B1 station instead of just this signal — silently
   * mapping every returned row to this senal_id would then mix every
   * element's values into one series (symptom: every selected signal
   * renders the exact same chart, since it's secretly always the full
   * station). Each row is checked against the signal's own composite key
   * before being kept, regardless of what the server actually filtered. */
  async function loadSignalData(senalId: number) {
    const sig = catalogBySenalId.value.get(senalId)
    if (!sig) {
      chartData.value[senalId] = []
      return
    }
    const key = senalKey(sig)

    const { desde, hasta } = getDateRange()
    const cacheKey = `values:${senalId}:${desde.toISOString()}:${hasta.toISOString()}`
    const cached = cacheGet<ValuePoint[]>(cacheKey)
    if (cached) {
      chartData.value[senalId] = cached
      return
    }

    try {
      // Fetch in MAX_CHART_RANGE_DAYS windows and merge — see its comment:
      // one big request for a wide range has been observed to silently drop
      // data GIO does have (confirmed via a narrower direct query for the
      // same period). Sequential, not parallel: this is a monitoring
      // dashboard, not latency-critical, and sequential keeps request
      // volume against GIO predictable regardless of how wide "Todo" ends
      // up being.
      const chunks = chunkDateRange(desde, hasta, MAX_CHART_RANGE_DAYS)
      const rawChunks: GioValor[][] = []
      for (const c of chunks) {
        rawChunks.push(
          await fetchValores(
            { b1: sig.B1, b2: sig.B2, b3: sig.B3, element: sig.ELEMENT },
            toGioDateTime(c.desde),
            toGioDateTime(c.hasta),
          ).catch(() => [] as GioValor[]),
        )
      }

      const points: ValuePoint[] = rawChunks
        .flat()
        .filter(v => compositeKey(v.B1, v.B2, v.B3, v.ELEMENT) === key)
        .map(v => ({
          fecha: parseGioFecha(v.FECHA),
          senal_id: senalId,
          valor: v.VALOR,
        }))
        // FECHA's fixed-width format sorts lexicographically, but points
        // are already converted to ISO strings here too, so plain string
        // comparison still works — and this is the one thing that actually
        // matters for a line chart: Chart.js draws segments in array order,
        // not x-value order, so anything less than fully sorted renders as
        // the zigzag/diagonal-lines symptom this fix exists for.
        .sort((a, b) => a.fecha.localeCompare(b.fecha))

      chartData.value[senalId] = points
      cacheSet(cacheKey, points)
    } catch {
      chartData.value[senalId] = []
    }
  }

  async function reloadAllSignalData() {
    await Promise.all(
      selectedSignals.value.map(s => loadSignalData(s.senalId)),
    )
  }

  async function setRange(days: number) {
    rangeDays.value = days
    customFrom.value = null
    customTo.value = null
    await reloadAllSignalData()
  }

  async function setCustomRange(from: string, to: string) {
    customFrom.value = from
    customTo.value = to
    await reloadAllSignalData()
  }

  return {
    // state
    catalog,
    stations,
    overview,
    selectedStation,
    selectedSignals,
    chartData,
    rangeDays,
    customFrom,
    customTo,
    loading,
    normalized,
    showFill,
    // getters
    filteredOverview,
    overviewGrouped,
    signalBounds,
    // actions
    loadAll,
    selectStation,
    isSignalSelected,
    toggleSignal,
    removeSignal,
    setRange,
    setCustomRange,
    reloadAllSignalData,
    normalizeValue,
    toggleNormalized,
    toggleFill,
  }
})
