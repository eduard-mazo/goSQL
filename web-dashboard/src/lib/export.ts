import { formatBogota } from './gio'

export type ExportFormat = 'csv' | 'json' | 'jsonl'

export interface ExportRow {
  fecha: string // ISO instant, as produced by parseGioFecha (correct, -05:00)
  senal: string
  valor: number | null
  unidades: string
}

const MIME: Record<ExportFormat, string> = {
  csv: 'text/csv;charset=utf-8;',
  json: 'application/json;charset=utf-8;',
  jsonl: 'application/x-ndjson;charset=utf-8;',
}

function csvField(v: string): string {
  return /[",\n]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v
}

/** FECHA column for CSV: Bogotá wall-clock, space-separated — matches what's
 * on screen, so a row in the export reads the same as the dashboard. */
function csvFecha(iso: string): string {
  return formatBogota(iso, {
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  }).replace(',', '')
}

function toCSV(rows: ExportRow[]): string {
  const header = 'FECHA,SENAL,VALOR,UNIDADES\n'
  const body = rows
    .map(r => [csvFecha(r.fecha), csvField(r.senal), r.valor ?? '', r.unidades].join(','))
    .join('\n')
  return header + body
}

// JSON/JSONL keep `fecha` as the full ISO instant (with its explicit -05:00
// offset) — unambiguous and machine-parseable, while still showing the same
// Bogotá wall-clock digits as the dashboard and the CSV export.
function toJSON(rows: ExportRow[]): string {
  return JSON.stringify(rows, null, 2)
}

function toJSONL(rows: ExportRow[]): string {
  return rows.map(r => JSON.stringify(r)).join('\n')
}

/** Builds the file content for `format` from `rows`. */
export function buildExport(rows: ExportRow[], format: ExportFormat): string {
  if (format === 'csv') return toCSV(rows)
  if (format === 'jsonl') return toJSONL(rows)
  return toJSON(rows)
}

/** Builds the export and triggers a browser download. `baseName` gets the
 * date and extension appended, e.g. "roc-monitor" → "roc-monitor-2026-08-10.csv". */
export function downloadExport(rows: ExportRow[], format: ExportFormat, baseName: string): void {
  const content = buildExport(rows, format)
  const blob = new Blob([content], { type: MIME[format] })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `${baseName}-${new Date().toISOString().slice(0, 10)}.${format}`
  a.click()
  URL.revokeObjectURL(url)
}
