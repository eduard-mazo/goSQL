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

// ── FECHA on Oracle: always bound as text ─────────────────────────────────────
//
// go-ora (v2.9.0) does not bind a time.Time the same way on both sides of a
// statement: an INSERT stores the wall clock verbatim, but a comparison
// (`FECHA = :t`, `FECHA > :t`) is shifted by the *process* local UTC offset.
// The two disagree, and the damage is silent.
//
// What that costs: the MERGE below can match the wrong row. A batch of hourly
// values ordered oldest-first — exactly what the collector produces — has its
// 03:00 row find the 22:00 row of the previous day (03:00 minus the UTC-5
// offset), which the same batch just inserted. It counts as already present
// and gets dropped. With 24 ascending hourly rows the pattern is 5 land, 5
// vanish, 5 land, 5 vanish — the 5 is |UTC-5|, not a coincidence. On a re-sync
// the same shift stops the ON clause from seeing what's already there, so the
// MERGE tries to insert it again: duplicates, or ORA-00001 wherever a unique
// index exists. Confirmed by an equivalent e2e test in the goROC sibling
// project (repository/valorRepository.go there — same driver, same MERGE
// shape); this is the same fix ported across, since goSQL has the identical
// exposure in UpsertBatch/UpsertBatchBulk.
//
// The fix is to keep the driver out of the conversion entirely: FECHA travels
// as text and Oracle parses it with TO_TIMESTAMP. Both sides of the MERGE use
// the same bind, so they cannot drift apart.
//
// ── and the text is always the LOCAL wall clock ───────────────────────────────
//
// FECHA is a TIMESTAMP with no time zone, so the column means whatever wall
// clock the writer happened to put in it. Every row already in
// HEPMGA.ROC_VALORES was put there by this same convention (the collector's
// recordTime is parsed via time.ParseInLocation(..., time.Local), and the
// SQLite → Oracle push path round-trips through SQLite and back without
// changing the wall-clock digits) — so LOCAL is what's already there, and
// changing it now would mean rewriting history to keep the column
// single-valued. The trade is real and deliberate: the column stays
// zone-less, so moving these processes to a host on a different zone would
// split it. See CLAUDE.md and docs/estructura-datos-modbus-sqlite-oracle.md.
//
// Reads reinterpret symmetrically — go-ora hands back the stored wall clock
// tagged UTC no matter the process zone, so FromOraTS re-tags it as local.
// Write-then-read has to be the identity, or delta-sync (MAX(FECHA) → "give
// me everything after this") walks off by the offset — which, before this
// fix, it silently did for any direct-to-Oracle deployment (`run` without
// --sqlite): MaxFechaBySenalID came back mislabeled UTC while the freshly
// decoded Modbus record stayed correctly Local, so the delta-hours math
// compared two clocks 5h apart without either side raising an error.
//
// SYNCED_AT gets the same treatment for the same reason: it is the same
// zone-less column type, and leaving it a raw time.Time would mean the two
// timestamps in a single row could disagree about which wall clock they hold.
const (
	// oraTSLayout is the Go layout emitted for Oracle.
	oraTSLayout = "2006-01-02 15:04:05.000000"
	// oraTSFormat is the matching Oracle format model.
	oraTSFormat = "YYYY-MM-DD HH24:MI:SS.FF"
)

// oraTS renders an instant as the text Oracle will store: the local wall clock.
func oraTS(t time.Time) string { return t.Local().Format(oraTSLayout) }

// FromOraTS turns what the driver returns back into an instant.
//
// go-ora reads a zone-less TIMESTAMP as the stored wall clock tagged UTC —
// the digits are right, the zone is a placeholder. Since the column holds
// local time, the fix is to re-tag, not to convert.
func FromOraTS(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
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
	// FECHA is bound as text on both sides — see the note on oraTS above.
	const q = `
		MERGE INTO HEPMGA.ROC_VALORES d
		USING DUAL ON (d.SENAL_ID = :senal_id
		               AND d.FECHA = TO_TIMESTAMP(:fecha, '` + oraTSFormat + `'))
		WHEN NOT MATCHED THEN
			INSERT (FECHA, SYNCED_AT, SENAL_ID, VALOR)
			VALUES (TO_TIMESTAMP(:fecha, '` + oraTSFormat + `'),
			        TO_TIMESTAMP(:synced_at, '` + oraTSFormat + `'), :senal_id, :valor)`

	err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, q)
		if err != nil {
			return fmt.Errorf("ValorRepo.UpsertBatch prepare: %w", err)
		}
		defer stmt.Close()
		for _, v := range valores {
			res, err := stmt.ExecContext(ctx,
				sql.Named("senal_id", v.SenalID),
				sql.Named("fecha", oraTS(v.Fecha)),
				sql.Named("synced_at", oraTS(v.SyncedAt)),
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
	fechas := make([]string, len(valores))
	syncedAts := make([]string, len(valores))
	senalIDs := make([]float64, len(valores))
	valors := make([]*float64, len(valores))
	for i, v := range valores {
		fechas[i] = oraTS(v.Fecha)
		syncedAts[i] = oraTS(v.SyncedAt)
		senalIDs[i] = v.SenalID
		valors[i] = v.Valor
	}

	// FECHA bound as text on both sides — see the note on oraTS above.
	const q = `
		MERGE INTO HEPMGA.ROC_VALORES d
		USING DUAL ON (d.SENAL_ID = :senal_id
		               AND d.FECHA = TO_TIMESTAMP(:fecha, '` + oraTSFormat + `'))
		WHEN NOT MATCHED THEN
			INSERT (FECHA, SYNCED_AT, SENAL_ID, VALOR)
			VALUES (TO_TIMESTAMP(:fecha, '` + oraTSFormat + `'),
			        TO_TIMESTAMP(:synced_at, '` + oraTSFormat + `'), :senal_id, :valor)`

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
				 VALUES (TO_TIMESTAMP(:fecha, '`+oraTSFormat+`'),
				         TO_TIMESTAMP(:synced_at, '`+oraTSFormat+`'), :senal_id, :valor)`,
				sql.Named("fecha", oraTS(v.Fecha)),
				sql.Named("synced_at", oraTS(v.SyncedAt)),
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
				 VALUES (TO_TIMESTAMP(:fecha, '`+oraTSFormat+`'),
				         TO_TIMESTAMP(:synced_at, '`+oraTSFormat+`'), :senal_id, :valor)`)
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
					sql.Named("fecha", oraTS(v.Fecha)),
					sql.Named("synced_at", oraTS(v.SyncedAt)),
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
	return FromOraTS(n.Time), true, nil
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
	return FromOraTS(n.Time), true, nil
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
				` WHERE SENAL_ID = :senal_id
				  AND FECHA < TO_TIMESTAMP(:before, '`+oraTSFormat+`') ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("before", oraTS(before)))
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
				` WHERE SENAL_ID = :senal_id
				  AND FECHA > TO_TIMESTAMP(:after, '`+oraTSFormat+`') ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("after", oraTS(after)))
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
				` WHERE SENAL_ID = :senal_id
				  AND FECHA BETWEEN TO_TIMESTAMP(:desde, '`+oraTSFormat+`')
				                AND TO_TIMESTAMP(:hasta, '`+oraTSFormat+`') ORDER BY FECHA ASC`,
			sql.Named("senal_id", senalID),
			sql.Named("desde", oraTS(desde)),
			sql.Named("hasta", oraTS(hasta)))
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
	namedArgs = append(namedArgs, sql.Named("desde", oraTS(desde)), sql.Named("hasta", oraTS(hasta)))
	q := `SELECT FECHA, SYNCED_AT, SENAL_ID, VALOR FROM ` + tbl +
		` WHERE SENAL_ID IN (` + strings.Join(placeholders, ",") + `)` +
		` AND FECHA BETWEEN TO_TIMESTAMP(:desde, '` + oraTSFormat + `')` +
		`               AND TO_TIMESTAMP(:hasta, '` + oraTSFormat + `')` +
		` ORDER BY SENAL_ID ASC, FECHA ASC`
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
			out[id] = FromOraTS(n.Time)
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
			v.Fecha, v.SyncedAt = FromOraTS(v.Fecha), FromOraTS(v.SyncedAt)
		}

		if valor.Valid {
			v.Valor = &valor.Float64
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
