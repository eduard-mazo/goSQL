// Centralized API service. The dashboard's ONLY data source is the
// GIO-compatible /dataservice/api/consulta/sa/* adapter — never SQLite,
// never Oracle, never the generic /api/* surface. See CLAUDE.md § "REST API".
import type { GioSenal, GioValor } from '@/types'

const BASE = import.meta.env.VITE_API_BASE ?? ''

async function get<T>(path: string): Promise<T> {
  const res = await fetch(`${BASE}${path}`)
  if (!res.ok) {
    const body = await res.text()
    throw new Error(`API ${res.status}: ${body}`)
  }
  return res.json() as Promise<T>
}

/** sa/1000 — signal catalog. Omit b1 for the full catalog (used once, cached
 * in sessionStorage — see stores/dashboard.ts). */
export function fetchCatalog(filters?: { b1?: string; b2?: string; b3?: string; element?: string }): Promise<GioSenal[]> {
  const params = new URLSearchParams()
  if (filters?.b1) params.set('B1', filters.b1)
  if (filters?.b2) params.set('B2', filters.b2)
  if (filters?.b3) params.set('B3', filters.b3)
  if (filters?.element) params.set('ELEMENT', filters.element)
  const qs = params.toString()
  return get<GioSenal[]>(`/dataservice/api/consulta/sa/1000${qs ? `?${qs}` : ''}`)
}

/** sa/1001 — time series values for a station (optionally narrowed to one
 * signal via b2/b3/element). desde/hasta must already be in GIO wire format
 * ("YYYY-MM-DD HH:MM:SS") — see src/lib/gio.ts#toGioDateTime. */
export function fetchValores(
  filters: { b1: string; b2?: string; b3?: string; element?: string },
  desde: string,
  hasta: string,
): Promise<GioValor[]> {
  const params = new URLSearchParams({ B1: filters.b1, Desde: desde, Hasta: hasta })
  if (filters.b2) params.set('B2', filters.b2)
  if (filters.b3) params.set('B3', filters.b3)
  if (filters.element) params.set('ELEMENT', filters.element)
  return get<GioValor[]>(`/dataservice/api/consulta/sa/1001?${params}`)
}
