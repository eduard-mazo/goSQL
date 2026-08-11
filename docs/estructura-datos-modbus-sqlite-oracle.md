# Estructura de los datos: adquisición Modbus → SQLite → Oracle

Este documento describe, con referencias exactas al código, cómo `roc-collector` lee los
datos de los equipos ROC por Modbus TCP, cómo los deja en SQLite, y cómo terminan
almacenados en Oracle — tanto en el camino directo (`run`/`sync` escribiendo a Oracle) como
en el camino diferido (`--sqlite` + `push`/`backfill`).

```
┌─────────────┐   FC03 (Read Holding Registers)   ┌──────────────────┐
│  Equipo ROC │ ────────────────────────────────► │  roc-collector   │
│ (Modbus TCP)│ ◄──────────────────────────────── │  (modbus/, collector/) │
└─────────────┘        registro puntero +         └─────────┬────────┘
                        registro de datos                    │
                                                              │ UpsertBatch
                                                              ▼
                                              ┌───────────────────────────┐
                                              │  SQLite  (--sqlite path)  │
                                              │  o  Oracle  (sin --sqlite)│
                                              └─────────────┬─────────────┘
                                                             │ push / backfill
                                                             ▼
                                              ┌───────────────────────────┐
                                              │  HEPMGA.ROC_SENALES /     │
                                              │  HEPMGA.ROC_VALORES       │
                                              │  (Oracle, producción)     │
                                              └───────────────────────────┘
```

---

## 1. Adquisición por Modbus TCP

Fuente: `modbus/client.go`, `modbus/protocol.go`, `modbus/decoders.go`, `collector/collector.go`.

### 1.1 Transporte y función Modbus

- Un `net.Conn` TCP por tarea de sincronización (`modbus.ModbusClient`), con timeout de 15 s.
- Única función Modbus usada: **FC03 — Read Holding Registers** (`modbus.FCReadHoldingRegisters = 0x03`).
- Cada petición arma un PDU (`buildPDU`: FC + dirección + cantidad de registros, big-endian)
  envuelto en un MBAP header (`buildMBAP`: transaction ID + protocol ID=0 + longitud + unit ID).
- La respuesta se valida por longitud mínima (8 bytes) y por bit de excepción
  (`resp[7] >= 0x80`); las excepciones Modbus se traducen a texto vía `ModbusExceptionDesc`.
- El payload útil devuelto por `Execute()` empieza en el byte 9 de la respuesta
  (MBAP=7 + FC=1 + ByteCount=1).

### 1.2 Registro puntero (índice del buffer circular)

Cada `medidor` de `config.yaml` expone dos direcciones Modbus:

| Campo YAML | Significado |
|---|---|
| `pointer_address` | Registro que contiene el índice (0–839) del **último** slot escrito por el ROC en su buffer circular |
| `base_data_address` | Dirección base de los registros de datos; el registro efectivo a leer es `base_data_address` desplazado por el índice del puntero |

El puntero se decodifica según `data_registers_count`:

- `1` → uint16 big-endian, 1 registro (usado por LLANOS).
- `2` → float32, 1 registro compuesto de 2 words, decodificado con el endianness de puntero
  (`ptr_endian`) — es el caso general.

El buffer circular tiene **840 posiciones** (`collector.syncTotal = 840`), una por hora
— es decir, ~35 días de historia en el propio equipo antes de que el ROC sobrescriba datos
viejos.

### 1.3 Registro de datos: 40 bytes = 10 × float32

Cada slot del buffer circular es un registro de **40 bytes = 10 valores float32**
(`modbus.DecodeAllModes` los parte en grupos de 4 bytes):

| Índice (`flotante`) | Contenido |
|---|---|
| 1 | Fecha codificada como float, patrón `MMDDYY` (ej. `030524.0` = 5 de marzo de 2024) |
| 2 | Hora codificada como float, patrón `HHMM` (ej. `1145.0` = 11:45) |
| 3–10 | Señales de medición — mapeadas por `config.yaml` (ver §1.5) |

`modbus.DecodeROCDateTime` reconstruye fecha/hora a partir de los índices 1 y 2, con
validación de rango (mes 1–12, día 1–31, año 2000–2099, hora 0–23, minuto 0–59) — si el
valor decodificado no pasa esa validación, el registro completo se descarta (`ok=false`).

### 1.4 Endianness — 4 modos, por señal ninguno, por estación/medidor sí

Modbus no fija un único orden de bytes/words para float32; ROC usa por defecto
**word-swap** (`cdab`), pero eso es configurable por estación e incluso por medidor:

```go
const (
    BigEndian    = "abcd"
    LittleEndian = "dcba"
    WordSwapped  = "cdab" // default ROC
    ByteSwapped  = "badc"
)
```

`DecodeAllModes` calcula los 4 modos posibles para cada float32 leído
(`Float32Modes{ABCD, DCBA, CDAB, BADC}`); `Pick(endian)` selecciona el que corresponde
según la configuración de la tarea. Hay dos endianness independientes por tarea:

- `ptr_endian` — para decodificar el registro puntero.
- `db_endian` — para decodificar los registros de datos (fecha/hora y las 10 señales).

Ambos son configurables a nivel de `station` y sobreescribibles por `medidor` individual
(ver `collector.expandTasks`). Ejemplo real: LLANOS usa `dcba` para su puntero y `abcd`
para los datos, mientras el resto de estaciones usa `cdab` en ambos.

### 1.5 Mapeo señal → posición Modbus (`config.yaml`)

```yaml
stations:
  - name: "GLAFELIS"
    ip: "10.155.249.193"
    port: 502
    id: 1                     # Modbus UnitID
    ptr_endian: "cdab"
    db_endian:  "cdab"
    data_registers_count: 2   # 1=puntero uint16, 2=puntero float32
    medidores:
      - label: 1
        name: "M1"                    # task key = "GLAFELIS / M1"
        pointer_address: 10000
        base_data_address: 700
        signals:
          - { flotante: 3, b1: "GLAFELIS", b2: "RINT", b3: "BRAZO1",
              element: "PPH", descripcion: "Presión estática", unidades: "un" }
```

Cada entrada de `signals` (`collector.SignalConfig`) declara:

- `flotante` (3–10): en qué posición del registro de 40 bytes vive esta señal —
  el índice efectivo en el arreglo decodificado es `modes[flotante-1]`.
- `b1`/`b2`/`b3`/`element`: la identidad única de la señal en el catálogo
  (ver §2.1 — es la misma clave compuesta `B1|B2|B3|ELEMENT` usada en toda la aplicación,
  incluyendo la API GIO-compatible).
- `unidades`: unidad de medida, se guarda tal cual en el catálogo.
- `descripcion`: solo informativa, no se persiste en base de datos.

### 1.6 Sincronización delta e idempotencia de la lectura

`Collector.syncStation` (una goroutine por tarea, máx. 2 conexiones simultáneas por IP):

1. Lee `MAX(FECHA)` ya almacenado para la primera señal válida de la tarea
   (`ValorRepository.MaxFechaBySenalID`) → `lastTS`.
2. Lee el registro puntero actual (`currentPtr`) y el registro de datos en esa posición
   (`currentPtrData`), para conocer `T_current` (timestamp del dato más reciente en el
   equipo).
3. Calcula qué slots del buffer circular hay que traer (`timeDeltaPtrs`):
   - Si nunca se sincronizó (`!hasHistory`) → trae los 840 slots completos (`allPtrs`).
   - Si no (`lastTS` conocido) → calcula `deltaHours = (T_current - lastTS) / 3600` y
     arma solo esos `deltaHours` índices, con aritmética modular sobre 840 para el
     wrap-around del buffer circular.
   - Si `deltaHours >= 840` → el hueco es mayor que la capacidad del buffer, se vuelve a
     traer todo.
4. (Solo SQLite) Fusiona con `PENDING_POINTERS`: slots que fallaron en una sincronización
   anterior se reintentan junto con los nuevos (`repository.PendingRepository`,
   ver §2.3).
5. Por cada slot: decodifica fecha/hora, y por cada señal de la tarea calcula
   `modes[flotante-1].Pick(db_endian)`, sanitiza NaN/Inf a 0 (`SanitizeFloat`), y arma un
   `models.RocValor{Fecha, SyncedAt, SenalID, Valor}`.
6. Escribe el lote completo con `ValorRepo.UpsertBatch` — MERGE/`ON CONFLICT DO NOTHING`
   sobre `(SENAL_ID, FECHA)`, así que **repetir una sincronización nunca duplica filas**.

`SYNCED_AT` es el momento en que el colector hizo el poll (`time.Now()` capturado como
`polledAt` antes del loop de lectura) — no viene del equipo de campo, es metadata de la
propia sincronización.

---

## 2. Aterrizaje en SQLite

Fuente: `db/db.go`, `db/migrate.go`, `db/migrations/*.sql`, `repository/senalRepository.go`,
`repository/valorRepository.go`, `repository/pendingRepository.go`.

### 2.1 Catálogo de señales — `EnsureSignals` (find-or-create)

Antes de la primera sincronización, `Collector.EnsureSignals` puebla `ROC_SENALES`:

1. Una sola consulta trae **todo** el catálogo existente a un mapa en memoria,
   `"B1|B2|B3|ELEMENT" → SENAL_ID` (`SenalRepo.FindAllMap`).
2. Una sola consulta obtiene `MAX(SENAL_ID)` para sembrar un contador local
   (`SenalRepo.NextID`) — de ahí en más los IDs se asignan en memoria, sin volver a
   consultar la base por cada señal nueva.
3. Por cada señal declarada en `config.yaml`: si la clave compuesta ya existe, se
   reutiliza el `SENAL_ID`; si no, se inserta una fila nueva con el siguiente ID
   disponible.
4. Se llena `signalIDs["taskKey:flotante"] → SENAL_ID`, el mapa que `syncStation` usa
   para no tener que resolver la identidad de la señal en cada ciclo de poll.

Este proceso es **single-threaded por diseño** (corre una sola vez al arrancar,
antes de lanzar las goroutines de sincronización) — es lo que hace seguro usar
`MAX(SENAL_ID)+1` en vez de una secuencia real de base de datos.

### 2.2 Esquema SQLite

`db/migrations/001_init.sql`:

```sql
CREATE TABLE IF NOT EXISTS ROC_SENALES (
    SENAL_ID REAL    NOT NULL PRIMARY KEY,
    B1       TEXT,
    B2       TEXT,
    B3       TEXT,
    ELEMENT  TEXT,
    UNIDADES TEXT,
    CREATED  TEXT    DEFAULT (STRFTIME('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ACTIVO   TEXT    NOT NULL DEFAULT 'S'
);

CREATE TABLE IF NOT EXISTS ROC_VALORES (
    FECHA      TEXT NOT NULL,
    SYNCED_AT  TEXT,
    SENAL_ID   REAL NOT NULL,
    VALOR      REAL,
    UNIQUE (SENAL_ID, FECHA)
);
```

`db/migrations/002_pending_pointers.sql` agrega `PENDING_POINTERS` (ver §2.3).

Puntos importantes del mapeo de tipos Go → SQLite:

| Concepto | Tipo Go (`models.RocValor` / `models.RocSenal`) | Columna SQLite | Nota |
|---|---|---|---|
| `SENAL_ID` | `float64` | `REAL` | Oracle `NUMBER` mapea a `float64` en go-ora; SQLite usa el mismo tipo Go para no bifurcar el modelo |
| `VALOR` | `*float64` (nullable) | `REAL` | `nil` → `NULL` |
| `FECHA` / `SYNCED_AT` | `time.Time` | `TEXT` | Se guarda como **string RFC3339 en UTC** (`v.Fecha.UTC().Format(time.RFC3339)`); SQLite no tiene tipo TIMESTAMP nativo |
| `B1`/`B2`/`B3`/`ELEMENT`/`UNIDADES` | `*string` (nullable) | `TEXT` | `nil` → `NULL` |
| `ACTIVO` | `string` (`"S"`/`"N"`) | `TEXT NOT NULL DEFAULT 'S'` | `RocSenal.EstaActivo()` compara `== "S"` |

`db/migrate.go` embebe estos `.sql` (`go:embed`) y los aplica en orden en una tabla de
control `schema_migrations` al abrir la conexión SQLite (`db.NewSQLite`) — agregar un
`db/migrations/00N_nombre.sql` nuevo es suficiente, no hace falta tocar código Go.

`db.NewSQLite` fuerza `SetMaxOpenConns(1)`: con SQLite en modo WAL, un solo escritor evita
`SQLITE_BUSY` bajo concurrencia del propio colector (múltiples tareas escribiendo a la vez).

### 2.3 `PENDING_POINTERS` — reintentos de slots fallidos (solo SQLite)

```sql
CREATE TABLE IF NOT EXISTS PENDING_POINTERS (
    TASK_KEY    TEXT    NOT NULL,
    PTR_INDEX   INTEGER NOT NULL,
    EXPECTED_TS TEXT    NOT NULL,
    DEADLINE    TEXT    NOT NULL,   -- primer fallo + 840h
    RETRY_COUNT INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (TASK_KEY, PTR_INDEX)
);
```

Cuando la lectura de un slot Modbus falla (timeout, error de red), se guarda su índice y
un timestamp aproximado (`approxPtrTime`, calculado por aritmética modular respecto al
puntero actual) con un `DEADLINE` = ahora + 840 h (la ventana completa del buffer
circular — pasado ese punto el dato original ya fue sobreescrito en el equipo, reintentar
no tiene sentido). En la siguiente sincronización esos slots se agregan a la lista de
pointers a leer; si el timestamp recuperado coincide (±90 min) con el esperado, se
considera recuperado y se borra de `PENDING_POINTERS`; si no coincide, el buffer ya dio la
vuelta y se descarta como expirado. Esta tabla no existe en Oracle — es un mecanismo
puramente operativo del lado SQLite.

---

## 3. Almacenamiento en Oracle

Fuente: `repository/senalRepository.go`, `repository/valorRepository.go`, `cmd/push.go`,
`cmd/backfill.go`, `CLAUDE.md`.

### 3.1 Esquema Oracle (gestionado externamente por un DBA)

```sql
CREATE TABLE HEPMGA.ROC_SENALES (
    SENAL_ID  NUMBER,
    B1        VARCHAR2(50 BYTE),
    B2        VARCHAR2(50 BYTE),
    B3        VARCHAR2(50 BYTE),
    ELEMENT   VARCHAR2(50 BYTE),
    UNIDADES  VARCHAR2(50 BYTE),
    CREATED   TIMESTAMP(6) DEFAULT SYSTIMESTAMP,
    ACTIVO    VARCHAR2(1 BYTE)      -- 'S' activa / 'N' inactiva
);

CREATE TABLE HEPMGA.ROC_VALORES (
    FECHA      TIMESTAMP(6),        -- momento de la medición en el equipo
    SYNCED_AT  TIMESTAMP(6),        -- momento del poll del colector
    SENAL_ID   NUMBER,              -- FK a ROC_SENALES
    VALOR      NUMBER               -- nullable
);
```

Mismas columnas lógicas que SQLite, tipos nativos de Oracle en vez de `TEXT`/`REAL`.
Los binds usan sintaxis `:nombre` (no `?`), vía `sql.Named(...)` — requerido por el driver
`go-ora`.

### 3.2 Camino directo: colector → Oracle

Cuando `roc-valores` corre **sin** `--sqlite`, `EnsureSignals` y `syncStation` escriben
directo contra `HEPMGA.ROC_SENALES`/`HEPMGA.ROC_VALORES` — es exactamente el mismo código
descrito en la sección 2, solo que `repository.*` genera SQL con sintaxis Oracle
(`db.Dialect == db.DialectOracle`) en vez de SQLite. No hay transformación adicional de
datos entre Modbus y Oracle en este camino: un valor decodificado se convierte a
`models.RocValor` una sola vez y se escribe donde corresponda según el backend activo.

### 3.3 Camino diferido: SQLite → Oracle (`push` / `backfill`)

Cuando el colector corre con `--sqlite` (ej. porque el equipo no tiene conectividad
directa a Oracle, o como buffer de campo), los datos quedan primero en SQLite y se envían
a Oracle en un paso aparte.

**El problema de identidad**: los `SENAL_ID` en SQLite se numeran desde 1 en el primer
seed; los `SENAL_ID` en Oracle pueden empezar en otro punto si la tabla ya tenía filas de
antes. `buildIDRemap` (`cmd/push.go`) resuelve esto usando la clave compuesta
`B1|B2|B3|ELEMENT` como identidad estable:

1. Trae **todas** las señales de SQLite (`SenalRepo.FindAll`) y de Oracle
   (`SenalRepo.FindAllMap`, indexado por clave compuesta) — dos consultas totales, sin
   importar cuántas señales haya.
2. Para cada señal de SQLite: si la clave existe en Oracle, mapea `sqlite_id → oracle_id`.
   Si no existe, la agrega a un lote de inserción con un nuevo `SENAL_ID` de Oracle
   (`SenalRepo.NextID` + contador local) y la inserta en batch
   (`SenalRepo.InsertBatch`).

**Transferencia de valores** — `PushSQLiteToOracle` (`cmd/push.go`):

1. `MaxFechaBySenalIDs` trae el `MAX(FECHA)` de Oracle para **todas** las señales
   remapeadas en una sola consulta agrupada (no una por señal).
2. Por cada señal, lee de SQLite (local, barato) los valores con `FECHA >` ese máximo
   (o el historial completo si la señal es nueva en Oracle), y re-marca cada fila con el
   `SENAL_ID` de Oracle correspondiente.
3. Acumula todas las filas pendientes de todas las señales en un solo buffer, lo trocea en
   lotes de `PUSH_BATCH_SIZE` (env, default 1000), y escribe cada lote a Oracle con
   `ValorRepo.UpsertBatchBulk` — un **MERGE con array binding** (`go_ora.NewBatch`): cada
   parámetro del `MERGE` es un slice, y Oracle lo ejecuta internamente fila por fila del
   lado del servidor, en **un solo round-trip de red** por lote en vez de uno por fila.
   Lotes distribuidos entre `PUSH_WORKERS` goroutines concurrentes, con reintentos
   (`PUSH_MAX_RETRIES`, backoff lineal `PUSH_RETRY_BACKOFF_MS`).
4. El `MERGE` es sobre `(SENAL_ID, FECHA)` — idempotente: correr `push` dos veces con los
   mismos datos no inserta duplicados.

`backfill` (`cmd/backfill.go`) resuelve el caso inverso — datos históricos migrados a
SQLite desde una fuente más vieja (ej. `modbus.db`) después de que ya se había hecho un
`push` con datos nuevos — enviando filas con `FECHA < MIN(FECHA) de Oracle`. Usa el mismo
`buildIDRemap`, pero conserva la estrategia fila-por-fila (bajo volumen esperado, no es el
camino que se optimizó).

---

## 4. Resumen: un valor, tres representaciones

| Etapa | Representación | Tipo | Ejemplo |
|---|---|---|---|
| Modbus (cable) | 4 bytes crudos, orden de bytes dependiente de `db_endian` | `[]byte` | `43 8A F5 C3` (word-swap) |
| Decodificado | `float32` (una de 4 interpretaciones posibles, `Pick(endian)` elige la correcta) | `float32` | `301.2524719...` |
| En memoria (colector) | `models.RocValor{Fecha, SyncedAt, SenalID, Valor}` | `Valor *float64` | `301.2524719238281` |
| SQLite | Columna `VALOR` de `ROC_VALORES` | `REAL` | `301.2524719238281` |
| Oracle | Columna `VALOR` de `HEPMGA.ROC_VALORES` | `NUMBER` | `301.2524719238281` |
| API (GIO-compat) | Campo `VALOR` de la respuesta JSON de `sa/1001` | `number \| null` | `301.2524719238281` |

La fecha sigue un camino similar: dos floats Modbus (`MMDDYY`/`HHMM`) → `time.Time` en
memoria → string `TEXT` RFC3339 UTC en SQLite → `TIMESTAMP(6)` nativo en Oracle →
string `"YYYY-MM-DD HH:MM:SS.mmm"` en la respuesta JSON de `sa/1001` (ver
`api/server.go`, `gioFechaLayout`).

## Referencias de código

| Tema | Archivo |
|---|---|
| Protocolo Modbus TCP (MBAP, FC03) | `modbus/protocol.go`, `modbus/client.go` |
| Decodificación float32 / fecha-hora ROC | `modbus/decoders.go` |
| Config de estaciones/medidores/señales | `collector/config.go`, `config.yaml` |
| Lógica de sincronización delta + gaps | `collector/collector.go` |
| Migraciones y conexión SQLite | `db/db.go`, `db/migrate.go`, `db/migrations/*.sql` |
| CRUD señales (catálogo) | `repository/senalRepository.go` |
| CRUD valores (serie temporal) + upsert bulk | `repository/valorRepository.go` |
| Reintentos de slots fallidos (SQLite) | `repository/pendingRepository.go` |
| Transferencia SQLite → Oracle | `cmd/push.go`, `cmd/backfill.go` |
| Modelos compartidos | `models/rocSenal.go`, `models/rocValor.go` |
