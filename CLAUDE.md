# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

Background Go daemon (`roc-collector`) that polls ROC flow-meter stations via **Modbus TCP** and writes hourly measurement records to `ROC_SENALES` (signal catalog) and `ROC_VALORES` (time series). Supports two backends — Oracle (production) and SQLite (fallback/offline). Both drivers are pure Go, no CGO: [sijms/go-ora](https://github.com/sijms/go-ora) for Oracle, [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite) for SQLite.

## Commands

```bash
make build           # compile → ./bin/roc-valores
make run             # build + daemon (Oracle)
make seed            # seed Oracle ROC_SENALES and exit
make sync            # seed + one delta-sync cycle (Oracle) and exit
make run-sqlite      # daemon with SQLite (SQLITE_DB=./roc.db)
make seed-sqlite     # seed SQLite and exit
make sync-sqlite     # seed + one delta-sync cycle (SQLite) and exit
make dev             # go run without producing a binary
make test            # all unit tests
make test-verbose    # tests with -v
make test-cover      # coverage report → cover.html
make check           # fmt-check + vet + test (CI suite)
make vet             # go vet
make fmt             # gofmt -w
make tidy            # go mod tidy
make clean           # remove ./bin, cover.out, cover.html
```

Run subcommands directly:
```bash
# Oracle (requires .env)
./bin/roc-valores seed
./bin/roc-valores sync
./bin/roc-valores run        # default

# SQLite (no .env needed — creates DB file on first run)
./bin/roc-valores --sqlite ./roc.db seed
./bin/roc-valores --sqlite ./roc.db sync
./bin/roc-valores --sqlite ./roc.db run

# SQLite → Oracle transfer (requires both --sqlite and .env)
./bin/roc-valores --sqlite ./roc.db push       # forward: FECHA > Oracle MAX
./bin/roc-valores --sqlite ./roc.db backfill   # backward: FECHA < Oracle MIN

# Dashboard web server (API-serving mode — backend IS the frontend's data source)
./bin/roc-valores --sqlite ./roc.db serve          # SQLite backend, http://localhost:8080
./bin/roc-valores --sqlite ./roc.db serve :3000     # custom port
./bin/roc-valores serve                             # Oracle backend

# Dashboard web server (static-only mode — frontend talks to gio.epm.com.co directly;
# see "Despliegue GIO-integrado" below). NOTE: flags go BEFORE the subcommand.
./bin/roc-valores --static ./web-dashboard/dist serve :8080
```

### CLI subcommands reference

| Command    | Backend needed     | Description                                                       |
|------------|--------------------|-------------------------------------------------------------------|
| `seed`     | Oracle or SQLite   | Populate `ROC_SENALES` from `config.yaml` and exit                |
| `sync`     | Oracle or SQLite   | Seed + one delta-sync cycle (poll devices via Modbus) and exit    |
| `run`      | Oracle or SQLite   | Daemon mode: seed, sync now, then re-sync every hour at :05       |
| `push`     | `--sqlite` + `.env`| **Forward sync** — send SQLite rows with `FECHA > Oracle MAX(FECHA)` to Oracle. Covers new data collected since last push. |
| `backfill` | `--sqlite` + `.env`| **Backward sync** — send SQLite rows with `FECHA < Oracle MIN(FECHA)` to Oracle. Covers historical data migrated into SQLite from older sources (e.g. `modbus.db`). |
| `serve`    | Oracle or SQLite   | **Dashboard** — starts HTTP server with REST API + web frontend on `:8080` (default). Optional port arg: `serve :3000`. |

Both `push` and `backfill` are idempotent (MERGE / ON CONFLICT DO NOTHING) and safe to re-run.

Run without building:
```bash
go run ./cmd/main.go seed
go run ./cmd/main.go --sqlite ./roc.db sync
go run ./cmd/main.go --sqlite ./roc.db push
go run ./cmd/main.go --sqlite ./roc.db backfill
go run ./cmd/main.go --sqlite ./roc.db serve
```

## Configuration

Requires a `.env` file at the project root (not committed):
```env
DB_HOST=SGIODB-scan
DB_PORT=1526
DB_SERVICE=giodb
DB_USER=...
DB_PASSWORD=...
DB_MAX_OPEN_CONNS=5
DB_MAX_IDLE_CONNS=2
DB_CONN_MAX_LIFETIME_MIN=30
```

Station definitions are loaded from `config.yaml` at runtime (not embedded).

`push` (SQLite → Oracle) is tunable via environment variables, all optional:

| Variable | Default | Meaning |
|----------|---------|---------|
| `PUSH_BATCH_SIZE` | `1000` | Rows per Oracle MERGE round trip (array-bind). |
| `PUSH_WORKERS` | `1` | Concurrent batch-writer goroutines. Each holds its own Oracle connection/transaction — keep well below `DB_MAX_OPEN_CONNS`. |
| `PUSH_MAX_RETRIES` | `3` | Retries per failed batch before aborting the push. |
| `PUSH_RETRY_BACKOFF_MS` | `500` | Base retry delay; actual wait is `attempt × backoff` (linear). |

`CORS_ALLOWED_ORIGINS` (comma-separated, optional) restricts `serve`'s CORS to a fixed origin list instead of the open `*` default.

## Architecture

```
config/          → Load .env, build Oracle DSN via go_ora.BuildUrl()
db/              → DB struct (wraps *sql.DB + Dialect); New (Oracle), NewSQLite, HealthCheck, WithTx
db/migrate.go    → SQLite-only migration runner (go:embed + schema_migrations tracking table)
db/migrations/   → Numbered *.sql files applied in order on SQLite startup
modbus/          → Modbus TCP client (FC03 only), float32 decoders, ROC date/time decoder
collector/       → Station config types (YAML), Collector struct, delta-sync logic
models/          → RocSenal, RocValor structs + S() / F() pointer helpers
repository/      → Dialect-aware CRUD: SenalRepository, ValorRepository (Oracle + SQLite)
api/             → REST/JSON HTTP server (read-only): stations, signals, values, overview, stats, health,
                   plus a GIO-compatible /dataservice/api/consulta/sa/* adapter — see "REST API" below
web-dashboard/   → Vue 3 + TypeScript + Tailwind + Vite dashboard — a fully separate frontend that talks
                   to api/ exclusively over HTTP/JSON (no Modbus/Oracle/SQLite code on this side).
                   Its only data source is the GIO-compatible sa/1000 + sa/1001 pair below — not
                   the generic /api/* endpoints, which remain for other consumers.
cmd/             → Entry point: [--sqlite PATH] seed | sync | push | backfill | serve | run
config.yaml      → 9 ROC stations (some with multiple medidores)
```

Data flow: `main` → `collector.New` (reads config.yaml) → `EnsureSignals` (seeds ROC_SENALES, caches SENAL_IDs) → `SyncAll` goroutines → Modbus TCP → `valorRepo.UpsertBatch` → Oracle **or SQLite**.

## REST API

`serve` exposes two parallel surfaces over the same repositories — no separate data path:

**Generic JSON API** (`/api/*`):

| Endpoint | Params | Notes |
|----------|--------|-------|
| `GET /api/health` | — | `{"status":"ok","backend":"sqlite\|oracle"}`, 503 on DB failure |
| `GET /api/stations` | — | Distinct `B1` values with signal counts |
| `GET /api/signals` | `b1`/`station`, `b2`, `b3`, `element` (all optional, case-insensitive exact match) | |
| `GET /api/values` | `senal_id` **or** `b1` (+`b2`/`b3`/`element`); `from`/`to` RFC3339 | With `senal_id`, `from`/`to` are optional (all history). With `b1`, `from`/`to` are required — resolves matching signals, then fetches all their values in one round trip |
| `GET /api/overview` | — | Latest value per active signal |
| `GET /api/stats` | — | Global counts + date range |

**GIO-compatible adapter** (`/dataservice/api/consulta/sa/*`) — same response shape as the legacy GIO data service. This is **the dashboard's actual data source** (`web-dashboard/src/api/client.ts` calls only these two — never `/api/*`):

```
GET /dataservice/api/consulta/sa/1000[?B1=GLLCUIVA][&B2=&B3=&ELEMENT=]
→ [{"SENAL_ID":17,"B1":"GLLCUIVA","B2":"DS","B3":"BRAZO1","ELEMENT":"MinQAcum","UNIDADES":"un"}]
   B1 is optional — omit it for the full catalog (the dashboard fetches this once per
   tab and caches it in sessionStorage; everything else is derived from it client-side).

GET /dataservice/api/consulta/sa/1001?Desde=2026-06-23 00:00:00&Hasta=2026-06-23 01:00:00&B1=GLLCUIVA[&B2=&B3=&ELEMENT=]
→ [{"FECHA":"2026-06-23 00:00:00.000","B1":"GLLCUIVA","B2":"DS","B3":"BRAZO1","ELEMENT":"TPH","VALOR":10.1018}]
   Desde/Hasta and B1 are required. No SENAL_ID in this contract — the dashboard joins
   rows back to a catalog entry via the B1|B2|B3|ELEMENT composite key
   (web-dashboard/src/lib/gio.ts#compositeKey).
```

`Desde`/`Hasta` use `"YYYY-MM-DD HH:MM:SS"` (space-separated, no timezone — parsed as UTC), matching the legacy contract; `/api/*` uses RFC3339 throughout.

Two things the dashboard deliberately does **not** get from this contract, since sa/1000/sa/1001 have no server-side aggregation and no ACTIVO field:
- **Stats panel** — removed. `total_values`/date-coverage require a `COUNT`/`MIN`/`MAX` over the whole `ROC_VALORES` table; deriving that from ranged sa/1001 calls would mean downloading full history into the browser (the same anti-pattern `PushSQLiteToOracle` was rewritten to avoid, just client-side instead of push-side).
- **Active/inactive signal state** — not shown. sa/1000's contract has no `ACTIVO`; every signal renders as if active.
- **"Latest value" (overview)** is approximated: the dashboard queries the last `OVERVIEW_LOOKBACK_DAYS` (7) per station via sa/1001 and takes the newest row per signal, instead of an indexed `MAX(FECHA)` — a station silent for longer than that window drops off the overview instead of showing a stale reading.

CORS defaults to `*` (open, for local frontend dev). Set `CORS_ALLOWED_ORIGINS` (comma-separated) to restrict it — the request's `Origin` is echoed back only when it matches.

## Despliegue nginx (producción, recomendado)

The final, non-temporary deployment: `web-dashboard/dist/` served directly by nginx on
the **same origin** as `gio.epm.com.co` itself (`gio.epm.com.co/ui/roc/`). Confirmed
against the real config (`nginx for Windows`, `C:\nginx\conf\nginx.conf`): there's already
a `server_name gio.epm.com.co` block with a `location /ui/generacion/ { try_files $uri
$uri/ /ui/generacion/index.html; }` for a different app, serving files straight out of
`root C:/nginx/html;` — i.e. `C:\nginx\html\ui\generacion\`. `deploy/nginx-roc-monitor.conf`
adds the identical pattern for `/ui/roc/`, on purpose: consistency with what's already
proven to work on that box beats a "more correct" alternative.

**Why this kills CORS without needing anything from GIO's team**: that `nginx.conf` has no
`/dataservice/` location at all — whatever answers `/dataservice/api/consulta/sa/*` for
`gio.epm.com.co` is handled elsewhere (in front of or beside this nginx; there's a
`weblogicpdn` upstream already defined, suggesting a WebLogic backend + a front-door
layer doing path-based routing — that layer isn't visible from this repo). None of that
matters for CORS: the **browser** only ever sees one origin, `https://gio.epm.com.co`.
As long as the dashboard is served from that same hostname, `fetch('/dataservice/...')`
is same-origin regardless of what happens behind that hostname infrastructure-wise.
`roc-valores` doesn't participate in this deployment at all — its only jobs stay
`run`/`seed`/`sync`/`push`/`backfill` (field collection → Oracle), running wherever that
already happens.

```bash
make package-nginx                              # → roc-monitor-ui.tar.gz
# override the subpath if it's not /ui/roc/: make package-nginx BASE_PATH=/otra/ruta/
```

Steps for whoever administers that nginx (spelled out in `deploy/nginx-roc-monitor.conf`,
Windows commands since that's the confirmed target):
1. Extract `roc-monitor-ui.tar.gz` into `C:\nginx\html\ui\roc\` (so `...\ui\roc\index.html`
   exists — same convention as the existing `generacion` folder).
2. Add the `location /ui/roc/ { ... }` block into the existing `server{}` in
   `C:\nginx\conf\nginx.conf`, next to `/ui/generacion/`.
3. `.\nginx.exe -t` then `.\nginx.exe -s reload`.

**Confirm before relying on this**: that `/ui/roc/` isn't already claimed by something
else, and that whatever actually serves `/dataservice/` really is reachable under the
exact same `gio.epm.com.co` hostname the dashboard will be served from (not a
lookalike/internal-only hostname) — I can't see the front-door/load-balancer layer from
here to verify that myself.

**The subpath is baked in at build time** (Vite `base`, read back by Vue Router via
`import.meta.env.BASE_URL` — see `vite.config.ts` / `router/index.ts`), not runtime
config — changing `BASE_PATH` later means rebuilding and redeploying, not just editing
nginx. `api/client.ts`'s fetches to `/dataservice/*` are deliberately root-absolute and
untouched by `BASE_PATH` — that route lives at the site root regardless of where the
dashboard itself is mounted.

This supersedes the `--gio-proxy` workaround below once it's live — that workaround
exists specifically to unblock testing *before* this same-origin deployment is in place.

## Despliegue GIO-integrado (`serve --static`)

On a machine with network access to `gio.epm.com.co`, this backend is **not** in the
frontend's data path at all: the browser talks to GIO directly, and this process's only
jobs are field Modbus collection + Oracle loading. `serve --static` serves the pre-built
dashboard as plain static files — no `/api`, no `/dataservice`, no DB connection:

```bash
# One command: builds backend + frontend (VITE_API_BASE=GIO_API_BASE baked in at build
# time — changing the URL later means rebuilding, not a runtime config change) and
# assembles ./dist-package/ (binary + config.yaml + dist/) ready to ship:
make package-gio
# override the URL if needed: make package-gio GIO_API_BASE=https://otra-url

# Building FOR a different machine than the one running `make`? Check the target's
# OS/arch first (`uname -sm` on Linux/macOS) — this repo has zero CGO (go-ora,
# modernc.org/sqlite are pure Go), so cross-compiling is just GOOS/GOARCH, no C
# toolchain for the target needed:
make package-gio GOOS=linux GOARCH=amd64      # Linux x86_64 server
make package-gio GOOS=linux GOARCH=arm64      # Linux ARM64
make package-gio GOOS=windows GOARCH=amd64    # Windows x86_64 (.exe)
# Running the wrong GOOS/GOARCH binary on the target is exactly what produces
# "cannot execute binary file: Exec format error" — that error IS this mismatch.

# Ship dist-package/ to the target machine, plus .env by hand (never in the package —
# holds Oracle credentials). Then run the two concerns as independent processes
# (flags go BEFORE the subcommand):
./roc-valores run                          # field collection → Oracle (needs .env)
./roc-valores --static ./dist serve :8080  # static dashboard (needs nothing else)

# Or test the static serving locally before shipping: make serve-static
```

Before relying on this: `curl` `sa/1000`/`sa/1001` on `gio.epm.com.co` directly to confirm
the response shape matches `web-dashboard/src/types/index.ts` exactly (path, casing, field
names) — this repo's contract was built to *mirror* GIO's, not verified against the live
system (**confirmed matching** as of this writing — both endpoints tested against the real
`gio.epm.com.co`). And note that **it's each end user's browser that calls GIO**, not the
hosting machine — everyone who opens the dashboard needs their own network path to
`gio.epm.com.co`, not just wherever `serve --static` runs.

### Workaround CORS (`serve --static --gio-proxy`)

`curl`/`Invoke-RestMethod` never enforce CORS — only browsers do — so a working `curl`
test against `gio.epm.com.co` does **not** mean the dashboard will work: **confirmed in
practice** that `gio.epm.com.co` does not send `Access-Control-Allow-Origin`, so the
browser blocks every `fetch` from the dashboard's origin even though the same request
succeeds from `curl`/PowerShell/Postman.

Until GIO's team allowlists the dashboard's origin, use the proxied deployment instead of
the direct one — same `serve --static`, plus `--gio-proxy` and a frontend built with
**no** `VITE_API_BASE` (relative paths, same-origin):

```bash
make package-gio-proxy   # backend + frontend (relative paths) + ./dist-package/
make serve-static-proxy  # test locally before shipping
```

On the target machine:
```bash
./roc-valores --static ./dist --gio-proxy https://gio.epm.com.co serve :8080
```

The browser now calls this server's own `/dataservice/*` (same-origin, no CORS involved),
and this process forwards the request to GIO **server-to-server** — CORS is a browser-only
mechanism, so it never applies there. The proxy only forwards bytes: no data is read,
transformed, or persisted here, and it's scoped to `/dataservice/` only (not a general open
proxy). This does put the backend back in the data path, network-plumbing-wise — which is
exactly why it's opt-in and meant to be **temporary**: once GIO sends
`Access-Control-Allow-Origin` for this dashboard's origin, switch back to `make
package-gio` + `make serve-static` (direct mode, no proxy, backend genuinely out of the
data path) — no code changes needed, just a different pair of Makefile targets.

## Schema

Both backends use the same logical tables. Oracle prefixes them with `HEPMGA.`.

```sql
-- Signal catalog: one row per (station, meter, signal)
ROC_SENALES: SENAL_ID, B1 (station), B2 (meter/null), B3 (signal name),
             ELEMENT, UNIDADES, CREATED (DEFAULT SYSTIMESTAMP / STRFTIME), ACTIVO

-- Time series: one row per (signal, hour)
ROC_VALORES: FECHA (ROC device timestamp), SYNCED_AT (poll time),
             SENAL_ID (FK), VALOR (NULLable float)
```

Oracle schema is managed externally by a DBA. SQLite schema is created automatically via `db/migrations/` on first run.

**SQLite-specific notes:**
- `NUMBER` → `REAL`, `TIMESTAMP(6)` → `TEXT` (RFC3339 UTC strings)
- `UNIQUE(SENAL_ID, FECHA)` on `ROC_VALORES` enables `ON CONFLICT DO NOTHING` upserts
- `MaxOpenConns` is forced to 1 (WAL mode, one writer)

## Signal identity — unique key and SENAL_ID strategy

Every signal in `ROC_SENALES` is uniquely identified by the composite key **`B1|B2|B3|ELEMENT`**:

| Column  | Meaning                         | Example          |
|---------|---------------------------------|------------------|
| B1      | Station code                    | `GTASAJER`       |
| B2      | System / subsystem              | `MEDICION`       |
| B3      | Element group (brazo, punto…)   | `BRAZO1`         |
| ELEMENT | Signal code                     | `PPH`            |

`EnsureSignals` runs at startup (single-threaded):
1. **One SELECT** — loads all existing rows into `map["B1|B2|B3|ELEMENT"]→SENAL_ID`.
2. **One MAX query** — seeds a local counter for new IDs.
3. Iterates config signals: cache hit → reuse ID; cache miss → INSERT + increment counter.
4. Populates `signalIDs["taskKey:flotante"]→SENAL_ID` for use during sync.

`NextID` uses `SELECT NVL(MAX(SENAL_ID),0)+1` — safe because seeding is single-threaded. If a proper Oracle sequence is ever added, only `NextID` and `Insert` need changing.

## Signal layout in the Modbus record

Each 40-byte ROC hourly record = 10 × float32 (indexed 1–10):

| Index (flotante) | Content                       |
|------------------|-------------------------------|
| 1                | Date float (MMDDYY) — internal |
| 2                | Time float (HHMM) — internal   |
| 3–10             | Measurement signals            |

`SignalConfig.Flotante` declares which position each signal occupies. In code: `modes[flotante-1].Pick(dbEndian)`.

## config.yaml structure

Every station always has at least one `medidor`. Each `medidor` carries its own `signals` list. Signal entries are self-describing (all Oracle keys are explicit per signal):

```yaml
stations:
  - name: "GLAFELIS"          # used as task key prefix
    ip: "10.155.249.193"
    port: 502
    id: 1                     # Modbus UnitID
    ptr_endian: "cdab"
    db_endian:  "cdab"
    data_registers_count: 2   # 1=uint16 ptr, 2=float32 ptr
    medidores:
      - label: 1
        name: "M1"            # task key = "GLAFELIS / M1"
        pointer_address: 10000
        base_data_address: 700
        signals:
          - { flotante: 3, b1: "GLAFELIS", b2: "RINT", b3: "BRAZO1",
              element: "PPH", descripcion: "Presión estática", unidades: "un" }
```

## Key Conventions

- **Oracle bind variables use `:name` syntax** (not `?`). Always pass `sql.Named("name", value)`. SQLite uses positional `?`.
- **Never bind a raw `time.Time` for `FECHA`/`SYNCED_AT` against Oracle** — go-ora v2.9.0 binds a `time.Time` differently in an INSERT than in a comparison (`FECHA = :t`), silently disagreeing with itself and dropping or duplicating rows in a `MERGE` whenever the process runs with a non-UTC local `TZ` (confirmed at `TZ=America/Bogota`, the production case: an ascending hourly batch lands 5, drops 5, repeating — the 5 is `|UTC-5|`). The fix, used everywhere in `repository/valorRepository.go` that touches `ROC_VALORES.FECHA`/`SYNCED_AT` on Oracle: bind it as **text** via `oraTS(t)` (`t.Local().Format(oraTSLayout)`) and wrap the SQL side in `TO_TIMESTAMP(:fecha, '`+oraTSFormat+`')` — on both sides of every comparison, not just the INSERT. Reads go through `repository.FromOraTS(t)`, which re-tags (not converts) the `time.Local`-mislabeled-as-UTC value go-ora hands back. `FECHA` is a zone-less Oracle `TIMESTAMP`, and the established convention (matching every row already there) is that it holds whatever wall clock the writing host's `time.Local` was — not UTC. Ported from an equivalent fix/e2e test in the sibling `goROC` project, which found this first.
- **Dialect branching**: check `r.db.Dialect == db.DialectSQLite` in repositories. Helpers `senalesTable(d)` and `valoresTable(d)` return the correct table name per dialect.
- **NULLable columns**: `*string` / `*float64` in structs; scan via `sql.NullString` / `sql.NullFloat64`, convert with `nullStrToPtr`.
- **SYNCED_AT** = `time.Now()` at poll time (the collector has no controller-provided sync timestamp).
- **All writes use `db.WithTx()`** — automatic commit/rollback/panic-recovery.
- **`UpsertBatch`** uses Oracle MERGE ON `(SENAL_ID, FECHA)` or SQLite `INSERT ... ON CONFLICT(SENAL_ID, FECHA) DO NOTHING` — idempotent on both backends. Row-by-row: one network round trip per row. Used by `sync`/`run` (small hourly batches — round-trip cost doesn't matter there).
- **`UpsertBatchBulk`** is the array-bind counterpart used by `push` for high-volume transfers: ONE round trip writes the whole input slice. On Oracle this uses go-ora's `go_ora.NewBatch(slice)` array binding (every bind param is a slice; the server iterates it without extra client↔server round trips) inside a single MERGE. On SQLite it's a chunked multi-row `INSERT ... VALUES (...),(...),...`. This is what fixes push's throughput — `UpsertBatch` already ran inside one transaction, but still issued one MERGE *network call* per row, which is the actual bottleneck when Oracle is a remote host.
- **`cmd/push.go`**: `PushSQLiteToOracle(ctx, sqliteDB, oracleDB, opts PushOptions) (*PushResult, error)` is the reusable entry point. Stages: (1) `buildIDRemap` — one full-table SELECT per side, unchanged; (2) `MaxFechaBySenalIDs` — Oracle `MAX(FECHA)` for every remapped signal in one grouped query instead of one query per signal; (3) per-signal SQLite reads (local, cheap, not parallelized); (4) all pending rows chunked to `PUSH_BATCH_SIZE` and written via `UpsertBatchBulk` across `PUSH_WORKERS` goroutines with linear-backoff retries. `backfill.go` intentionally keeps the older one-round-trip-per-row path — it's a rare, low-volume historical operation, not the one the performance numbers were measured against.
- **`SenalID` and `VALOR` are `float64` / `*float64`** because Oracle NUMBER maps to float64 in go-ora (SQLite REAL also maps to float64).
- **Delta sync**: on each poll, reads `MAX(FECHA)` for a task's first signal, then fetches only the missing circular-buffer slots (0–839) from the device.
- **Endianness**: ROC devices use `cdab` (word-swapped) by default; LLANOS uses `dcba` for its pointer register and `abcd` for data. Per-station and per-medidor overrides are in `config.yaml`.
- **Signal extraction**: `modes[sig.Flotante - 1].Pick(dbEndian)` — `flotante` is 1-based, modes are 0-based.
- **`FindAllMap`** in SenalRepository does a single full SELECT to bootstrap `EnsureSignals`; `NextID` and `Insert` are only called during seeding (single-threaded).
- **SQLite migrations**: adding a new `db/migrations/00N_name.sql` file is enough — the runner applies it automatically at next startup and records it in `schema_migrations`.
