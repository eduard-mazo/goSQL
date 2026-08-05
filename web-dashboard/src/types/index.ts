// ── GIO-compatible wire contracts ───────────────────────────────────────────
// Exact shape of /dataservice/api/consulta/sa/1000 and sa/1001. The frontend
// never talks to SQLite/Oracle directly — these two endpoints are its only
// data source (see src/api/client.ts).

/** Raw row from GET /dataservice/api/consulta/sa/1000 (signal catalog). */
export interface GioSenal {
  SENAL_ID: number
  B1: string
  B2: string
  B3: string
  ELEMENT: string
  UNIDADES: string
}

/** Raw row from GET /dataservice/api/consulta/sa/1001 (time series values).
 * Note: no SENAL_ID in this contract — rows are joined back to a GioSenal
 * via the B1|B2|B3|ELEMENT composite key (see src/lib/gio.ts). */
export interface GioValor {
  FECHA: string
  B1: string
  B2: string
  B3: string
  ELEMENT: string
  VALOR: number | null
}

// ── frontend-derived shapes ─────────────────────────────────────────────────
// Built client-side from GioSenal/GioValor (see stores/dashboard.ts). Kept
// separate from the wire types so components don't deal with GIO's
// UPPERCASE-field/no-SENAL_ID quirks directly.

export interface Station {
  name: string
  signal_count: number
}

export interface OverviewRow {
  senal_id: number
  b1: string
  b2: string
  b3: string
  element: string
  unidades: string
  last_fecha: string | null // ISO 8601 (converted from GIO's FECHA format)
  last_valor: number | null
}

export interface ValuePoint {
  fecha: string // ISO 8601 (converted from GIO's FECHA format)
  senal_id: number
  valor: number | null
}
