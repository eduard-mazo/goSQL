package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"goSQL/config"
	"goSQL/db"
	"goSQL/models"
	"goSQL/repository"
)

// ── PushOptions / PushResult ────────────────────────────────────────────────

// PushOptions controls batching, concurrency and retry behaviour for
// PushSQLiteToOracle. Zero-valued fields fall back to sane defaults — see
// withDefaults.
type PushOptions struct {
	// BatchSize is how many ROC_VALORES rows go into a single MERGE
	// round trip to Oracle (via array binding). Default 1000.
	BatchSize int
	// Workers is how many batches are written to Oracle concurrently.
	// Keep conservative — each worker holds its own transaction/connection.
	// Default 1.
	Workers int
	// MaxRetries is how many times a failed batch write is retried before
	// aborting the push. Default 3.
	MaxRetries int
	// RetryBackoff is the base delay between retries; actual wait grows
	// linearly with the attempt number (attempt × RetryBackoff). Default 500ms.
	RetryBackoff time.Duration
}

const (
	defaultPushBatchSize    = 1000
	defaultPushWorkers      = 1
	defaultPushMaxRetries   = 3
	defaultPushRetryBackoff = 500 * time.Millisecond
)

// withDefaults fills any zero-valued field with its default.
func (o PushOptions) withDefaults() PushOptions {
	if o.BatchSize <= 0 {
		o.BatchSize = defaultPushBatchSize
	}
	if o.Workers <= 0 {
		o.Workers = defaultPushWorkers
	}
	if o.MaxRetries <= 0 {
		o.MaxRetries = defaultPushMaxRetries
	}
	if o.RetryBackoff <= 0 {
		o.RetryBackoff = defaultPushRetryBackoff
	}
	return o
}

// pushOptionsFromEnv reads PUSH_BATCH_SIZE, PUSH_WORKERS, PUSH_MAX_RETRIES
// and PUSH_RETRY_BACKOFF_MS, falling back to defaults for unset/invalid values.
func pushOptionsFromEnv() PushOptions {
	return PushOptions{
		BatchSize:    envInt("PUSH_BATCH_SIZE", defaultPushBatchSize),
		Workers:      envInt("PUSH_WORKERS", defaultPushWorkers),
		MaxRetries:   envInt("PUSH_MAX_RETRIES", defaultPushMaxRetries),
		RetryBackoff: time.Duration(envInt("PUSH_RETRY_BACKOFF_MS", int(defaultPushRetryBackoff.Milliseconds()))) * time.Millisecond,
	}
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// PushResult reports what PushSQLiteToOracle did, including per-stage
// timings so slow stages are visible without re-instrumenting.
type PushResult struct {
	Sent            int // rows attempted against Oracle
	Inserted        int // rows actually inserted (idempotent MERGE skips existing)
	SignalsTotal    int
	SignalsWithNew  int
	SignalsUpToDate int
	MinFecha        time.Time
	MaxFecha        time.Time

	BatchesSent int // number of Oracle round trips (MERGE array-bind calls)
	RetriesUsed int // total retry attempts consumed across all batches

	Duration         time.Duration // wall-clock total
	RemapDuration    time.Duration // buildIDRemap (signal catalog sync)
	MaxFechaDuration time.Duration // grouped Oracle MAX(FECHA) lookup
	ReadDuration     time.Duration // reading pending rows from SQLite
	WriteDuration    time.Duration // writing batches to Oracle
}

// RowsPerSecond returns write throughput, or 0 if WriteDuration is zero.
func (r PushResult) RowsPerSecond() float64 {
	if r.WriteDuration <= 0 {
		return 0
	}
	return float64(r.Inserted) / r.WriteDuration.Seconds()
}

// ── orchestration ────────────────────────────────────────────────────────────

// PushSQLiteToOracle transfers all pending data from a local SQLite database
// into Oracle. It is safe to re-run (idempotent MERGE on SENAL_ID+FECHA).
//
// Why a remap is necessary:
//
//	SQLite SENAL_IDs are assigned starting from 1 on first seed.
//	Oracle SENAL_IDs may start at a different offset if the table already had rows.
//	The composite key B1|B2|B3|ELEMENT is the canonical signal identity.
//	buildIDRemap uses it to translate SQLite IDs → Oracle IDs before writing values.
//
// Performance strategy (see repository.ValorRepository.UpsertBatchBulk and
// MaxFechaBySenalIDs for the mechanics):
//
//  1. One query loads the whole SQLite signal catalog, one loads Oracle's —
//     the remap itself was never the bottleneck (already O(1) round trips).
//  2. Oracle MAX(FECHA) is fetched for every remapped signal in a single
//     grouped query, instead of one query per signal (was O(signals) round trips).
//  3. Pending rows are read from SQLite per signal (local, no network cost)
//     and accumulated into one buffer, re-stamped with their Oracle SENAL_ID.
//  4. The buffer is split into BatchSize chunks and written to Oracle via
//     array-bind MERGE — one round trip per chunk instead of one per row
//     (was O(rows) round trips: the actual root cause of the reported
//     46–150 rows/sec throughput).
//  5. Chunks are dispatched across Workers goroutines, each retrying
//     transient failures up to MaxRetries with linear backoff.
func PushSQLiteToOracle(ctx context.Context, sqliteDB *db.DB, oracleDB *db.DB, opts PushOptions) (*PushResult, error) {
	opts = opts.withDefaults()
	start := time.Now()
	res := &PushResult{}

	sqliteSenalRepo := repository.NewSenalRepository(sqliteDB)
	sqliteValorRepo := repository.NewValorRepository(sqliteDB)
	oracleSenalRepo := repository.NewSenalRepository(oracleDB)
	oracleValorRepo := repository.NewValorRepository(oracleDB)

	// ── stage 1: signal remap (sqlite_id → oracle_id) ────────────────────────
	remapStart := time.Now()
	remap, err := buildIDRemap(ctx, sqliteSenalRepo, oracleSenalRepo)
	res.RemapDuration = time.Since(remapStart)
	if err != nil {
		return res, fmt.Errorf("remap: %w", err)
	}
	res.SignalsTotal = len(remap)
	if len(remap) == 0 {
		res.Duration = time.Since(start)
		return res, nil
	}

	oracleIDs := make([]float64, 0, len(remap))
	for _, oracleID := range remap {
		oracleIDs = append(oracleIDs, oracleID)
	}

	// ── stage 2: Oracle MAX(FECHA) per signal, ONE round trip ───────────────
	maxFechaStart := time.Now()
	maxFechaByOracleID, err := oracleValorRepo.MaxFechaBySenalIDs(ctx, oracleIDs)
	res.MaxFechaDuration = time.Since(maxFechaStart)
	if err != nil {
		return res, fmt.Errorf("oracle MaxFechaBySenalIDs: %w", err)
	}

	// ── stage 3: read pending rows from SQLite (local — cheap per signal) ───
	readStart := time.Now()
	var pending []models.RocValor
	for sqliteID, oracleID := range remap {
		var valores []models.RocValor
		if cutoff, ok := maxFechaByOracleID[oracleID]; ok {
			valores, err = sqliteValorRepo.FindBySenalIDFrom(ctx, sqliteID, cutoff)
		} else {
			valores, err = sqliteValorRepo.FindBySenalID(ctx, sqliteID)
		}
		if err != nil {
			return res, fmt.Errorf("sqlite read sqliteID=%.0f: %w", sqliteID, err)
		}
		if len(valores) == 0 {
			res.SignalsUpToDate++
			continue
		}
		res.SignalsWithNew++
		for i := range valores {
			valores[i].SenalID = oracleID // re-stamp before writing to Oracle
		}
		pending = append(pending, valores...)
	}
	res.ReadDuration = time.Since(readStart)
	res.Sent = len(pending)

	if len(pending) == 0 {
		res.Duration = time.Since(start)
		return res, nil
	}

	// ── stage 4: batched, concurrent, retried writes to Oracle ──────────────
	writeStart := time.Now()
	if err := writeBatches(ctx, oracleValorRepo, pending, opts, res); err != nil {
		res.WriteDuration = time.Since(writeStart)
		res.Duration = time.Since(start)
		return res, err
	}
	res.WriteDuration = time.Since(writeStart)
	res.Duration = time.Since(start)
	return res, nil
}

// writeBatches splits pending into opts.BatchSize chunks and writes them to
// Oracle using opts.Workers concurrent goroutines, retrying each chunk up to
// opts.MaxRetries times with linear backoff. Mutates res.Inserted,
// res.BatchesSent, res.RetriesUsed, res.MinFecha, res.MaxFecha in place.
func writeBatches(
	ctx context.Context,
	oracleValorRepo *repository.ValorRepository,
	pending []models.RocValor,
	opts PushOptions,
	res *PushResult,
) error {
	chunks := chunkValores(pending, opts.BatchSize)
	jobCh := make(chan []models.RocValor, len(chunks))
	for _, c := range chunks {
		jobCh <- c
	}
	close(jobCh)

	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		firstErr error
		done     int
	)

	renderBar := func() {
		total := len(chunks)
		pct := done * 100 / total
		const width = 30
		filled := width * pct / 100
		bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
		line := fmt.Sprintf("\r[push] [%s] %3d%%  %d/%d lotes  nuevos:%d",
			bar, pct, done, total, res.Inserted)
		fmt.Fprintf(os.Stderr, "%-80s", line)
	}

	var wg sync.WaitGroup
	for range opts.Workers {
		wg.Go(func() {
			for chunk := range jobCh {
				if writeCtx.Err() != nil {
					return
				}

				var (
					ur       repository.UpsertResult
					attempts int
				)
				err := retryWithBackoff(writeCtx, opts.MaxRetries, opts.RetryBackoff, func() error {
					var execErr error
					ur, execErr = oracleValorRepo.UpsertBatchBulk(writeCtx, chunk)
					return execErr
				}, &attempts)

				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("batch de %d filas: %w", len(chunk), err)
						cancel()
					}
					mu.Unlock()
					return
				}
				res.Inserted += ur.Inserted
				res.BatchesSent++
				res.RetriesUsed += attempts
				done++
				for _, v := range chunk {
					if res.MinFecha.IsZero() || v.Fecha.Before(res.MinFecha) {
						res.MinFecha = v.Fecha
					}
					if v.Fecha.After(res.MaxFecha) {
						res.MaxFecha = v.Fecha
					}
				}
				renderBar()
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	// Clear the progress bar line so the summary starts clean.
	fmt.Fprintf(os.Stderr, "\r%-80s\r", "")

	return firstErr
}

// chunkValores splits valores into contiguous slices of at most size rows.
func chunkValores(valores []models.RocValor, size int) [][]models.RocValor {
	if size <= 0 {
		size = defaultPushBatchSize
	}
	chunks := make([][]models.RocValor, 0, (len(valores)+size-1)/size)
	for start := 0; start < len(valores); start += size {
		end := min(start+size, len(valores))
		chunks = append(chunks, valores[start:end])
	}
	return chunks
}

// retryWithBackoff calls fn until it succeeds or maxRetries is exhausted,
// waiting attempt×backoff (linear) between attempts. *attempts is set to the
// number of retries actually consumed (0 if fn succeeded on the first try).
func retryWithBackoff(ctx context.Context, maxRetries int, backoff time.Duration, fn func() error, attempts *int) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			*attempts = attempt
			wait := backoff * time.Duration(attempt)
			log.Printf("[push] reintento %d/%d en %s tras error: %v", attempt, maxRetries, wait, lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return lastErr
		}
	}
	return lastErr
}

// ── CLI entry point ──────────────────────────────────────────────────────────

// runPushToOracle is the "push" CLI subcommand: opens SQLite (source) and
// Oracle (destination), runs PushSQLiteToOracle with options read from
// PUSH_* environment variables, and prints a summary.
func runPushToOracle(ctx context.Context, sqlitePath string) error {
	opts := pushOptionsFromEnv()

	// ── source: SQLite ───────────────────────────────────────────────────────
	sqliteDB, err := db.NewSQLite(sqlitePath)
	if err != nil {
		return fmt.Errorf("sqlite: %w", err)
	}
	defer sqliteDB.Close()
	// Relax the 1-writer limit since push only reads from this DB.
	sqliteDB.SetMaxOpenConns(max(2, opts.Workers))

	// ── destination: Oracle ──────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("oracle config: %w", err)
	}
	oracleDB, err := db.New(cfg)
	if err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	defer oracleDB.Close()

	log.Printf("[push] opciones: batch_size=%d workers=%d max_retries=%d retry_backoff=%s",
		opts.BatchSize, opts.Workers, opts.MaxRetries, opts.RetryBackoff)

	res, err := PushSQLiteToOracle(ctx, sqliteDB, oracleDB, opts)

	// ── summary ──────────────────────────────────────────────────────────────
	const sep = "────────────────────────────────────────────────────"
	log.Printf("[push] %s", sep)
	if err != nil {
		log.Printf("[push]  Estado:        INTERRUMPIDO")
	} else if res.Inserted == 0 {
		log.Printf("[push]  Estado:        AL DIA")
	} else {
		log.Printf("[push]  Estado:        OK")
	}
	log.Printf("[push]  Duración:      %.1fs  (remap:%.1fs maxfecha:%.1fs read:%.1fs write:%.1fs)",
		res.Duration.Seconds(), res.RemapDuration.Seconds(), res.MaxFechaDuration.Seconds(),
		res.ReadDuration.Seconds(), res.WriteDuration.Seconds())
	log.Printf("[push]  Señales:       %d total, %d con nuevos datos, %d al día",
		res.SignalsTotal, res.SignalsWithNew, res.SignalsUpToDate)
	log.Printf("[push]  Lotes:         %d enviados (batch_size=%d), %d reintentos",
		res.BatchesSent, opts.BatchSize, res.RetriesUsed)
	log.Printf("[push]  Insertados:    %d valores nuevos en Oracle (%.0f filas/s)",
		res.Inserted, res.RowsPerSecond())
	if !res.MinFecha.IsZero() {
		log.Printf("[push]  Rango:         %s → %s",
			res.MinFecha.Format("2006-01-02 15:04"),
			res.MaxFecha.Format("2006-01-02 15:04"))
	}
	if err != nil {
		log.Printf("[push]  Error:         %v", err)
	}
	log.Printf("[push] %s", sep)

	if err != nil {
		return fmt.Errorf("push values: %w", err)
	}
	return nil
}

// ── shared with backfill.go ─────────────────────────────────────────────────

// pushResult is kept for backfill.go's simpler, lower-volume code path
// (historical backfill is a rare, small operation — see backfill.go).
type pushResult struct {
	inserted        int       // rows actually inserted into Oracle
	signalsTotal    int       // total signals processed
	signalsWithNew  int       // signals that had at least 1 new insert
	signalsUpToDate int       // signals with no pending values at all
	minFecha        time.Time // earliest FECHA among inserted values
	maxFecha        time.Time // latest FECHA among inserted values
}

// buildIDRemap maps every SQLite SENAL_ID to its corresponding Oracle SENAL_ID
// using the composite key B1|B2|B3|ELEMENT as the stable signal identity.
// Signals present in SQLite but absent in Oracle are inserted into Oracle first.
func buildIDRemap(
	ctx context.Context,
	sqliteRepo *repository.SenalRepository,
	oracleRepo *repository.SenalRepository,
) (map[float64]float64, error) {

	// All SQLite signals with full column data.
	sqliteSenales, err := sqliteRepo.FindAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite FindAll: %w", err)
	}

	// Oracle existing signals indexed by composite key.
	oracleByKey, err := oracleRepo.FindAllMap(ctx)
	if err != nil {
		return nil, fmt.Errorf("oracle FindAllMap: %w", err)
	}

	// Next available Oracle SENAL_ID.
	nextID, err := oracleRepo.NextID(ctx)
	if err != nil {
		return nil, fmt.Errorf("oracle NextID: %w", err)
	}

	remap := make(map[float64]float64, len(sqliteSenales))
	var toInsert []models.RocSenal

	for _, s := range sqliteSenales {
		key := senalKey(s)
		oracleID, ok := oracleByKey[key]
		if !ok {
			// Signal exists in SQLite but not Oracle — queue for batch insert.
			toInsert = append(toInsert, models.RocSenal{
				SenalID:  nextID,
				B1:       s.B1,
				B2:       s.B2,
				B3:       s.B3,
				Element:  s.Element,
				Unidades: s.Unidades,
				Activo:   s.Activo,
			})
			oracleByKey[key] = nextID
			oracleID = nextID
			nextID++
		}
		remap[s.SenalID] = oracleID
	}

	if len(toInsert) > 0 {
		if err := oracleRepo.InsertBatch(ctx, toInsert); err != nil {
			return nil, fmt.Errorf("oracle InsertBatch: %w", err)
		}
		for _, s := range toInsert {
			log.Printf("[push] nueva señal Oracle ID=%.0f: %s", s.SenalID, senalKey(s))
		}
	}

	log.Printf("[push] remap: %d señales (%d nuevas en Oracle)", len(remap), len(toInsert))
	return remap, nil
}

// senalKey builds the B1|B2|B3|ELEMENT composite key from a RocSenal.
func senalKey(s models.RocSenal) string {
	return fmt.Sprintf("%s|%s|%s|%s",
		ptrStr(s.B1), ptrStr(s.B2), ptrStr(s.B3), ptrStr(s.Element))
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
