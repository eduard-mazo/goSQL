import type { GioSenal } from '@/types'

/**
 * The signal identity used everywhere B1/B2/B3/ELEMENT need to collapse to
 * one lookup key — mirrors the backend's B1|B2|B3|ELEMENT composite key
 * (see CLAUDE.md § "Signal identity"). Used to join sa/1001 value rows
 * (which carry no SENAL_ID) back to their sa/1000 catalog entry.
 */
export function compositeKey(b1: string, b2: string, b3: string, element: string): string {
  return `${b1}|${b2}|${b3}|${element}`
}

export function senalKey(s: GioSenal): string {
  return compositeKey(s.B1, s.B2, s.B3, s.ELEMENT)
}

// ── Timezone ─────────────────────────────────────────────────────────────
//
// GIO's FECHA/Desde/Hasta strings carry NO timezone marker at all, but the
// values behind them are Oracle TIMESTAMP columns holding Colombia LOCAL
// wall-clock time (confirmed against production: a row stored as
// "10-AUG-26 03.00.00 AM" in Oracle came back from the dashboard's chart
// tooltip as "09 Aug 2026 22:00" — a straight -5h shift). Bogotá has been a
// fixed UTC-5 offset year-round since 1993, with no DST ever — so hardcoding
// it is safe and, unlike most timezones, never goes stale.
//
// An earlier version of this file tagged parsed FECHA values as UTC ('Z').
// That was the bug: for anyone viewing the dashboard from Bogotá (the
// overwhelmingly common case, and the one in the reported screenshot), the
// browser then converted that mislabeled "UTC" value back to local time,
// subtracting another 5 hours on top of an offset that was never applied in
// the first place — a double shift, 5h off in the UI. The fix is to treat
// FECHA as what it actually is (Bogotá local time) both when parsing it
// in and when formatting it back out, everywhere in this app.
export const BOGOTA_TZ = 'America/Bogota'
const BOGOTA_UTC_OFFSET_MIN = 5 * 60 // UTC-5, fixed, no DST

/**
 * Converts a JS Date (a true, unambiguous instant) to the GIO Desde/Hasta
 * wire format: "YYYY-MM-DD HH:MM:SS" (space-separated, no timezone) —
 * expressed in Bogotá LOCAL wall-clock digits, because that's what FECHA
 * itself is stored as (see parseGioFecha) and Desde/Hasta are compared
 * against it as plain strings. Formatting this in UTC instead (the
 * previous bug) would silently ask GIO for the wrong 5-hour window on
 * every request.
 */
export function toGioDateTime(d: Date): string {
  const parts = new Intl.DateTimeFormat('en-CA', {
    timeZone: BOGOTA_TZ,
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit',
    hour12: false,
  }).formatToParts(d)
  const get = (type: string) => parts.find(p => p.type === type)?.value ?? '00'
  return `${get('year')}-${get('month')}-${get('day')} ${get('hour')}:${get('minute')}:${get('second')}`
}

/**
 * Converts a GIO FECHA string ("YYYY-MM-DD HH:MM:SS.mmm", Bogotá local
 * wall-clock, no zone marker) to a proper ISO-8601 string with an explicit
 * "-05:00" offset — a correct, unambiguous instant that also happens to
 * display the exact same digits GIO gave us, and that `new Date(...)`
 * parses reliably (unlike the bare, offset-less original, which different
 * JS engines are free to interpret differently).
 */
export function parseGioFecha(fecha: string): string {
  return fecha.replace(' ', 'T') + '-05:00'
}

/**
 * Formats an ISO instant (as produced by parseGioFecha) for display, always
 * in Bogotá local time regardless of the viewer's own system timezone —
 * this is a fixed-location industrial dashboard (the ROC equipment is
 * physically in Colombia), so "plant time" should read the same for every
 * viewer, not shift depending on where their laptop's clock is set.
 */
export function formatBogota(iso: string, options: Intl.DateTimeFormatOptions): string {
  return new Intl.DateTimeFormat('es-CO', { ...options, timeZone: BOGOTA_TZ }).format(new Date(iso))
}

/**
 * Chart.js (via chartjs-adapter-date-fns) formats axis ticks/tooltips using
 * whatever timezone the BROWSER itself is running in — there's no hook to
 * pass it a fixed IANA zone without swapping to a heavier adapter. Since a
 * correct instant (see parseGioFecha) already renders correctly for anyone
 * actually in Bogotá (the common case — this returns the input unchanged
 * for them, see the derivation below), this shim exists only to keep the
 * chart consistent with the rest of the UI for a viewer in a *different*
 * timezone too (e.g. someone on VPN from elsewhere).
 *
 * It returns a Date whose LOCAL fields (as read by the viewer's own browser
 * — all Chart.js's date adapter ever reads) equal the Bogotá wall-clock
 * reading for the true instant `d`. Safe only because Bogotá's offset never
 * changes (no DST) — this exact trick would break twice a year for a zone
 * that observes it.
 */
export function toChartDisplayInstant(d: Date): Date {
  const viewerOffsetMin = d.getTimezoneOffset() // positive when local is behind UTC
  return new Date(d.getTime() - BOGOTA_UTC_OFFSET_MIN * 60000 + viewerOffsetMin * 60000)
}

/**
 * Splits [desde, hasta] into contiguous chunks of at most maxDays each.
 *
 * Confirmed in production: a single wide-range sa/1001 call (e.g. 90d/1a/Todo)
 * silently comes back with a gap for a period that a narrower, direct query
 * for that same window returns real data for — GIO appears to truncate or
 * drop rows for very wide ranges without any error. Fetching in smaller
 * windows and merging avoids that at the cost of more round trips.
 */
export function chunkDateRange(desde: Date, hasta: Date, maxDays: number): Array<{ desde: Date; hasta: Date }> {
  const chunks: Array<{ desde: Date; hasta: Date }> = []
  const maxMs = maxDays * 86400000
  let start = desde
  while (start < hasta) {
    const end = new Date(Math.min(start.getTime() + maxMs, hasta.getTime()))
    chunks.push({ desde: start, hasta: end })
    start = end
  }
  return chunks
}
