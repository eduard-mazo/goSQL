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

/**
 * Converts a JS Date to the GIO Desde/Hasta wire format: "YYYY-MM-DD HH:MM:SS"
 * (space-separated, no timezone). The backend parses this as UTC wall-clock
 * time (see api/server.go gioTimeLayout), so we format in UTC here to match.
 */
export function toGioDateTime(d: Date): string {
  return d.toISOString().slice(0, 19).replace('T', ' ')
}

/**
 * Converts a GIO FECHA string ("YYYY-MM-DD HH:MM:SS.mmm", UTC wall-clock, no
 * zone) to a proper ISO-8601 UTC string the browser's Date parser won't
 * misread as local time (bare "YYYY-MM-DD HH:MM:SS" strings are parsed as
 * *local* time by JS engines, unlike ISO's "T"-separated form).
 */
export function parseGioFecha(fecha: string): string {
  return fecha.replace(' ', 'T') + 'Z'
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
