package repository

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	go_ora "github.com/sijms/go-ora/v2"

	"goSQL/db"
	"goSQL/models"
)

// ValorRepository opera sobre ROC_VALORES (serie temporal).
type ValorRepository struct {
	db *db.DB
}

func NewValorRepository(database *db.DB) *ValorRepository {
	return &ValorRepository{db: database}
}

func valoresTable(d db.Dialect) string {
	if d == db.DialectSQLite {
		return "ROC_VALORES"
	}
	return "HEPMGA.ROC_VALORES"
}

// ── escritura ────────────────────────────────────────────────────────────────

// UpsertResult holds the outcome of an UpsertBatch call.
type UpsertResult struct {
	Sent     int // total rows attempted
	Inserted int // rows actually inserted (not already present)
}

// UpsertBatch inserts multiple values, skipping rows that already exist
// for the same (SENAL_ID, FECHA) pair.
// Returns the count of rows actually inserted vs already present.
func (r *ValorRepository) UpsertBatch(ctx context.Context, valores []models.RocValor) (UpsertResult, error) {
	out := UpsertResult{Sent: len(valores)}
	if len(valores) == 0 {
		return out, nil
	}

	if r.db.Dialect == db.DialectSQLite {
		err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT INTO ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR)
				 VALUES (?, ?, ?, ?)
				 ON CONFLICT(SENAL_ID, FECHA) DO NOTHING`)
			if err != nil {
				return fmt.Errorf("ValorRepo.UpsertBatch prepare: %w", err)
			}
			defer stmt.Close()
			for _, v := range valores {
				res, err := stmt.ExecContext(ctx,
					v.Fecha.UTC().Format(time.RFC3339),
					v.SyncedAt.UTC().Format(time.RFC3339),
					v.SenalID, v.Valor,
				)
				if err != nil {
					return fmt.Errorf("ValorRepo.UpsertBatch senal_id=%.0f fecha=%s: %w",
						v.SenalID, v.Fecha.Format(time.RFC3339), err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					out.Inserted++
				}
			}
			return nil
		})
		return out, err
	}

	// Oracle MERGE: insert only when the (SENAL_ID, FECHA) pair is absent.
	const q = `
		MERGE INTO HEPMGA.ROC_VALORES d
		USING DUAL ON (d.SENAL_ID = :senal_id AND d.FECHA = :fecha)
		WHEN NOT MATCHED THEN
			INSERT (FECHA, SYNCED_AT, SENAL_ID, VALOR)
			VALUES (:fecha, :synced_at, :senal_id, :valor)`

	err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, q)
		if err != nil {
			return fmt.Errorf("ValorRepo.UpsertBatch prepare: %w", err)
		}
		defer stmt.Close()
		for _, v := range valores {
			res, err := stmt.ExecContext(ctx,
				sql.Named("senal_id", v.SenalID),
				sql.Named("fecha", v.Fecha),
				sql.Named("synced_at", v.SyncedAt),
				sql.Named("valor", v.Valor),
			)
			if err != nil {
				return fmt.Errorf("ValorRepo.UpsertBatch senal_id=%.0f fecha=%s: %w",
					v.SenalID, v.Fecha.Format(time.RFC3339), err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				out.Inserted++
			}
		}
		return nil
	})
	return out, err
}

// sqliteBulkChunkRows caps how many rows go into a single multi-row SQLite
// INSERT statement. 4 columns/row × 200 rows = 800 bind params, safely under
// SQLite's default SQLITE_MAX_VARIABLE_NUMBER (999 on older builds).
const sqliteBulkChunkRows = 200

// UpsertBatchBulk is the array-bind counterpart of UpsertBatch: it performs
// ONE round trip to the database for the whole input slice instead of one
// round trip per row.
//
// On Oracle this uses go-ora's array binding (go_ora.NewBatch): every bind
// parameter is a slice, and the server executes the MERGE once per array
// element server-side without an extra client↔server round trip per row.
// This is what actually fixes push's throughput — UpsertBatch already ran
// inside a single transaction, but still issued one MERGE *network call* per
// row (the real cost, since Oracle here is a remote host).
//
// On SQLite this emits one multi-row "INSERT ... VALUES (...),(...),..."
// statement per sqliteBulkChunkRows rows (SQLite has no array-bind API);
// still far fewer statement executions than one row at a time.
//
// Callers own outer chunk sizing (see PushOptions.BatchSize in cmd/push.go) —
// pass at most a few thousand rows per call to stay well within Oracle's
// bind-array and IN-list limits.
func (r *ValorRepository) UpsertBatchBulk(ctx context.Context, valores []models.RocValor) (UpsertResult, error) {
	out := UpsertResult{Sent: len(valores)}
	if len(valores) == 0 {
		return out, nil
	}

	if r.db.Dialect == db.DialectSQLite {
		err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
			for start := 0; start < len(valores); start += sqliteBulkChunkRows {
				end := min(start+sqliteBulkChunkRows, len(valores))
				chunk := valores[start:end]

				placeholders := make([]string, len(chunk))
				args := make([]any, 0, len(chunk)*4)
				for i, v := range chunk {
					placeholders[i] = "(?, ?, ?, ?)"
					args = append(args,
						v.Fecha.UTC().Format(time.RFC3339),
						v.SyncedAt.UTC().Format(time.RFC3339),
						v.SenalID, v.Valor,
					)
				}
				q := `INSERT INTO ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR) VALUES ` +
					strings.Join(placeholders, ",") +
					` ON CONFLICT(SENAL_ID, FECHA) DO NOTHING`
				res, err := tx.ExecContext(ctx, q, args...)
				if err != nil {
					return fmt.Errorf("ValorRepo.UpsertBatchBulk chunk [%d:%d]: %w", start, end, err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					out.Inserted += int(n)
				}
			}
			return nil
		})
		return out, err
	}

	// Oracle: array-bind MERGE — one round trip for the whole slice.
	fechas := make([]time.Time, len(valores))
	syncedAts := make([]time.Time, len(valores))
	senalIDs := make([]float64, len(valores))
	valors := make([]*float64, len(valores))
	for i, v := range valores {
		fechas[i] = v.Fecha
		syncedAts[i] = v.SyncedAt
		senalIDs[i] = v.SenalID
		valors[i] = v.Valor
	}

	const q = `
		MERGE INTO HEPMGA.ROC_VALORES d
		USING DUAL ON (d.SENAL_ID = :senal_id AND d.FECHA = :fecha)
		WHEN NOT MATCHED THEN
			INSERT (FECHA, SYNCED_AT, SENAL_ID, VALOR)
			VALUES (:fecha, :synced_at, :senal_id, :valor)`

	err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, q,
			sql.Named("senal_id", go_ora.NewBatch(senalIDs)),
			sql.Named("fecha", go_ora.NewBatch(fechas)),
			sql.Named("synced_at", go_ora.NewBatch(syncedAts)),
			sql.Named("valor", go_ora.NewBatch(valors)),
		)
		if err != nil {
			return fmt.Errorf("ValorRepo.UpsertBatchBulk array-bind (%d rows): %w", len(valores), err)
		}
		if n, err := res.RowsAffected(); err == nil {
			out.Inserted = int(n)
		}
		return nil
	})
	return out, err
}

// Insert inserts a single value.
func (r *ValorRepository) Insert(ctx context.Context, v models.RocValor) error {
	return r.db.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		if r.db.Dialect == db.DialectSQLite {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR) VALUES (?, ?, ?, ?)`,
				v.Fecha.UTC().Format(time.RFC3339),
				v.SyncedAt.UTC().Format(time.RFC3339),
				v.SenalID, v.Valor,
			)
		} else {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO HEPMGA.ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR)
				 VALUES (:fecha, :synced_at, :senal_id, :valor)`,
				sql.Named("fecha", v.Fecha),
				sql.Named("synced_at", v.SyncedAt),
				sql.Named("senal_id", v.SenalID),
				sql.Named("valor", v.Valor),
			)
		}
		if err != nil {
			return fmt.Errorf("ValorRepo.Insert: %w", err)
		}
		log.Printf("[repo] INSERT ROC_VALORES senal_id=%.0f fecha=%s", v.SenalID, v.Fecha.Format(time.RFC3339))
		return nil
	})
}

// InsertBatch inserts multiple values in a single transaction.
func (r *ValorRepository) InsertBatch(ctx context.Context, valores []models.RocValor) error {
	if len(valores) == 0 {
		return nil
	}
	return r.db.WithTx(ctx, func(tx *sql.Tx) error {
		var (
			stmt *sql.Stmt
			err  error
		)
		if r.db.Dialect == db.DialectSQLite {
			stmt, err = tx.PrepareContext(ctx,
				`INSERT INTO ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR) VALUES (?, ?, ?, ?)`)
		} else {
			stmt, err = tx.PrepareContext(ctx,
				`INSERT INTO HEPMGA.ROC_VALORES (FECHA, SYNCED_AT, SENAL_ID, VALOR)
				 VALUES (:fecha, :synced_at, :senal_id, :valor)`)
		}
		if err != nil {
			return fmt.Errorf("ValorRepo.InsertBatch prepare: %w", err)
		}
		defer stmt.Close()

		for _, v := range valores {
			if r.db.Dialect == db.DialectSQLite {
				_, err = stmt.ExecContext(ctx,
					v.Fecha.UTC().Format(time.RFC3339),
					v.SyncedAt.UTC().Format(time.RFC3339),
					v.SenalID, v.Valor,
				)
			} else {
				_, err = stmt.ExecContext(ctx,
					sql.Named("fecha", v.Fecha),
					sql.Named("synced_at", v.SyncedAt),
					sql.Named("senal_id", v.SenalID),
					sql.Named("valor", v.Valor),
				)
			}
			if err != nil {
				return fmt.Errorf("ValorRepo.InsertBatch senal_id=%.0f: %w", v.SenalID, err)
			}
		}
		log.Printf("[repo] InsertBatch → %d valores insertados", len(valores))
		return nil
	})
}

// ── lectura ──────────────────────────────────────────────────────────────────

// MaxFechaBySenalID returns the MAX(FECHA) stored for a given SENAL_ID.
// Returns (zero, false, nil) when there are no rows yet.
func (r *ValorRepository) MaxFechaBySenalID(ctx context.Context, senalID float64) (time.Time, bool, error) {
	if r.db.Dialect == db.DialectSQLite {
		var s sql.NullString
		err := r.db.QueryRowContext(ctx,
			`SELECT MAX(FECHA) FROM ROC_VALORES WHERE SENAL_ID = ?`, senalID,
		).Scan(&s)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("ValorRepo.MaxFechaBySenalID: %w", err)
		}
		if !s.Valid || s.String == "" {
			return time.Time{}, false, nil
		}
		t, err := time.Parse(time.RFC3339, s.String)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("ValorRepo.MaxFechaBySenalID parse %q: %w", s.String, err)
		}
		return t.Local(), true, nil
	}

	var n sql.NullTime
	err := r.db.QueryRowContext(ctx,
		`SELECT MAX(FECHA) FROM HEPMGA.ROC_VALORES WHERE SENAL_ID = :senal_id`,
		sql.Named("senal_id", senalID),
	).Scan(&n)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ValorRepo.MaxFechaBySenalID: %w", err)
	}
	if !n.Valid {
		return time.Time{}, false, nil
	}
	return n.Time, true, nil
}

// MinFechaBySenalID returns the MIN(FECHA) stored for a given SENAL_ID.
// Returns (zero, false, nil) when there are no rows yet.
func (r *ValorRepository) MinFechaBySenalID(ctx context.Context, senalID float64) (time.Time, bool, error) {
	if r.db.Dialect == db.DialectSQLite {
		var s sql.NullString
		err := r.db.QueryRowContext(ctx,
			`SELECT MIN(FECHA) FROM ROC_VALORES WHERE SENAL_ID = ?`, senalID,
		).Scan(&s)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("ValorRepo.MinFechaBySenalID: %w", err)
		}
		if !s.Valid || s.String == "" {
			return time.Time{}, false, nil
		}
		t, err := time.Parse(time.RFC3339, s.String)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("ValorRepo.MinFechaBySenalID parse %q: %w", s.String, err)
		}
		return t.Local(), true, nil
	}

	var n sql.NullTime
	err := r.db.QueryRowContext(ctx,
		`SELECT MIN(FECHA) FROM HEPMGA.ROC_VALORES WHERE SENAL_ID = :senal_id`,
		sql.Named("senal_id", senalID),
	).Scan(&n)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("ValorRepo.MinFechaBySenalID: %w", err)
	}
	if !n.Valid {
		return time.Time{}, false, nil
	}
	return n.Time, true, nil
}

// FindBySenalIDBefore returns values for a signal with FECHA strictly before `before`,
// ordered by FECHA ascending. Used for historical backfill SQLite → Oracle.
func (r *ValorRepository) FindBySenalIDBefore(ctx context.Context, senalID float64, before time.Time) ([]models.RocValor, error) {
	tbl := valoresTable(r.db.Dialect)
	var (
		rows *sql.Rows
		err  error
	)
	if r.db.Dialect == db.DialectSQLite {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = ? AND FECHA < ? ORDER BY FECHA ASC`,
			senalID, before.UTC().Format(time.RFC3339))
	} else {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = :senal_id AND FECHA < :before ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("before", before))
	}
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindBySenalIDBefore: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// FindBySenalIDFrom returns values for a signal with FECHA strictly after `after`,
// ordered by FECHA ascending. Used for incremental SQLite → Oracle push.
func (r *ValorRepository) FindBySenalIDFrom(ctx context.Context, senalID float64, after time.Time) ([]models.RocValor, error) {
	tbl := valoresTable(r.db.Dialect)
	var (
		rows *sql.Rows
		err  error
	)
	if r.db.Dialect == db.DialectSQLite {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = ? AND FECHA > ? ORDER BY FECHA ASC`,
			senalID, after.UTC().Format(time.RFC3339))
	} else {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = :senal_id AND FECHA > :after ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("after", after))
	}
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindBySenalIDFrom: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// FindBySenalID returns all values for a signal, most recent first.
func (r *ValorRepository) FindBySenalID(ctx context.Context, senalID float64) ([]models.RocValor, error) {
	tbl := valoresTable(r.db.Dialect)
	var (
		rows *sql.Rows
		err  error
	)
	if r.db.Dialect == db.DialectSQLite {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = ? ORDER BY FECHA DESC`, senalID)
	} else {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = :senal_id ORDER BY FECHA DESC`,
			sql.Named("senal_id", senalID))
	}
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindBySenalID: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// FindByRango returns values for a signal within an inclusive FECHA range.
func (r *ValorRepository) FindByRango(ctx context.Context, senalID float64, desde, hasta time.Time) ([]models.RocValor, error) {
	tbl := valoresTable(r.db.Dialect)
	var (
		rows *sql.Rows
		err  error
	)
	if r.db.Dialect == db.DialectSQLite {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = ? AND FECHA BETWEEN ? AND ? ORDER BY FECHA ASC`,
			senalID,
			desde.UTC().Format(time.RFC3339),
			hasta.UTC().Format(time.RFC3339))
	} else {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` WHERE SENAL_ID = :senal_id AND FECHA BETWEEN :desde AND :hasta ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("desde", desde),
			sql.Named("hasta", hasta))
	}
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindByRango: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// FindBySenalIDsRango returns values for a set of signals within an inclusive
// FECHA range, ordered by SENAL_ID then FECHA. One round trip regardless of
// how many signal IDs are passed. Empty ids returns an empty slice.
func (r *ValorRepository) FindBySenalIDsRango(ctx context.Context, senalIDs []float64, desde, hasta time.Time) ([]models.RocValor, error) {
	if len(senalIDs) == 0 {
		return nil, nil
	}
	tbl := valoresTable(r.db.Dialect)

	placeholders := make([]string, len(senalIDs))
	args := make([]any, 0, len(senalIDs)+2)
	if r.db.Dialect == db.DialectSQLite {
		for i, id := range senalIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		args = append(args, desde.UTC().Format(time.RFC3339), hasta.UTC().Format(time.RFC3339))
		q := `SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM ` + tbl +
			` WHERE SENAL_ID IN (` + strings.Join(placeholders, ",") + `)` +
			` AND FECHA BETWEEN ? AND ? ORDER BY SENAL_ID ASC, FECHA ASC`
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("ValorRepo.FindBySenalIDsRango: %w", err)
		}
		defer rows.Close()
		return r.scanValores(rows)
	}

	namedArgs := make([]any, 0, len(senalIDs)+2)
	for i, id := range senalIDs {
		name := fmt.Sprintf("id%d", i)
		placeholders[i] = ":" + name
		namedArgs = append(namedArgs, sql.Named(name, id))
	}
	namedArgs = append(namedArgs, sql.Named("desde", desde), sql.Named("hasta", hasta))
	q := `SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM ` + tbl +
		` WHERE SENAL_ID IN (` + strings.Join(placeholders, ",") + `)` +
		` AND FECHA BETWEEN :desde AND :hasta ORDER BY SENAL_ID ASC, FECHA ASC`
	rows, err := r.db.QueryContext(ctx, q, namedArgs...)
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindBySenalIDsRango: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// MaxFechaBySenalIDs returns MAX(FECHA) per signal for every ID in senalIDs,
// in a single round trip. Signals with no rows yet are simply absent from
// the returned map. Used by push to avoid one MAX(FECHA) query per signal.
func (r *ValorRepository) MaxFechaBySenalIDs(ctx context.Context, senalIDs []float64) (map[float64]time.Time, error) {
	out := make(map[float64]time.Time, len(senalIDs))
	if len(senalIDs) == 0 {
		return out, nil
	}
	tbl := valoresTable(r.db.Dialect)

	placeholders := make([]string, len(senalIDs))
	if r.db.Dialect == db.DialectSQLite {
		args := make([]any, len(senalIDs))
		for i, id := range senalIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		q := `SELECT SENAL_ID, MAX(FECHA) FROM ` + tbl +
			` WHERE SENAL_ID IN (` + strings.Join(placeholders, ",") + `) GROUP BY SENAL_ID`
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("ValorRepo.MaxFechaBySenalIDs: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id float64
			var s sql.NullString
			if err := rows.Scan(&id, &s); err != nil {
				return nil, fmt.Errorf("ValorRepo.MaxFechaBySenalIDs scan: %w", err)
			}
			if !s.Valid || s.String == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339, s.String)
			if err != nil {
				return nil, fmt.Errorf("ValorRepo.MaxFechaBySenalIDs parse %q: %w", s.String, err)
			}
			out[id] = t.Local()
		}
		return out, rows.Err()
	}

	namedArgs := make([]any, len(senalIDs))
	for i, id := range senalIDs {
		name := fmt.Sprintf("id%d", i)
		placeholders[i] = ":" + name
		namedArgs[i] = sql.Named(name, id)
	}
	q := `SELECT SENAL_ID, MAX(FECHA) FROM ` + tbl +
		` WHERE SENAL_ID IN (` + strings.Join(placeholders, ",") + `) GROUP BY SENAL_ID`
	rows, err := r.db.QueryContext(ctx, q, namedArgs...)
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.MaxFechaBySenalIDs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id float64
		var n sql.NullTime
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("ValorRepo.MaxFechaBySenalIDs scan: %w", err)
		}
		if n.Valid {
			out[id] = n.Time
		}
	}
	return out, rows.Err()
}

// FindUltimos returns the N most recent records across all signals.
func (r *ValorRepository) FindUltimos(ctx context.Context, n int) ([]models.RocValor, error) {
	tbl := valoresTable(r.db.Dialect)
	var (
		rows *sql.Rows
		err  error
	)
	if r.db.Dialect == db.DialectSQLite {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` ORDER BY FECHA DESC LIMIT ?`, n)
	} else {
		rows, err = r.db.QueryContext(ctx,
			`SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM `+tbl+
				` ORDER BY FECHA DESC FETCH FIRST :n ROWS ONLY`,
			sql.Named("n", n))
	}
	if err != nil {
		return nil, fmt.Errorf("ValorRepo.FindUltimos: %w", err)
	}
	defer rows.Close()
	return r.scanValores(rows)
}

// ── scan helpers ──────────────────────────────────────────────────────────────

// scanValores is a method so it can dispatch on dialect for time handling.
// SQLite stores times as RFC3339 text; Oracle returns native timestamps.
func (r *ValorRepository) scanValores(rows *sql.Rows) ([]models.RocValor, error) {
	var result []models.RocValor
	for rows.Next() {
		var v models.RocValor
		var valor sql.NullFloat64

		if r.db.Dialect == db.DialectSQLite {
			var fechaStr, syncedAtStr string
			if err := rows.Scan(&fechaStr, &syncedAtStr, &v.SenalID, &valor); err != nil {
				return nil, fmt.Errorf("ValorRepo scan: %w", err)
			}
			t, err := time.Parse(time.RFC3339, fechaStr)
			if err != nil {
				return nil, fmt.Errorf("ValorRepo scan FECHA %q: %w", fechaStr, err)
			}
			v.Fecha = t.Local()
			t2, err := time.Parse(time.RFC3339, syncedAtStr)
			if err != nil {
				return nil, fmt.Errorf("ValorRepo scan SYNCED_AT %q: %w", syncedAtStr, err)
			}
			v.SyncedAt = t2.Local()
		} else {
			if err := rows.Scan(&v.Fecha, &v.SyncedAt, &v.SenalID, &valor); err != nil {
				return nil, fmt.Errorf("ValorRepo scan: %w", err)
			}
		}

		if valor.Valid {
			v.Valor = &valor.Float64
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
