package repository

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"goSQL/db"
	"goSQL/models"
)

// newTestSQLite opens a fresh migrated SQLite DB in a temp dir.
func newTestSQLite(t *testing.T) *db.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	database, err := db.NewSQLite(path)
	if err != nil {
		t.Fatalf("db.NewSQLite: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// makeValores builds n synthetic RocValor rows for senalID, one hour apart
// starting at base.
func makeValores(senalID float64, base time.Time, n int) []models.RocValor {
	out := make([]models.RocValor, n)
	for i := range n {
		v := 10.5 + float64(i)
		out[i] = models.RocValor{
			Fecha:    base.Add(time.Duration(i) * time.Hour),
			SyncedAt: base.Add(time.Duration(i) * time.Hour),
			SenalID:  senalID,
			Valor:    &v,
		}
	}
	return out
}

func TestUpsertBatchBulk_SQLite_InsertsAndIsIdempotent(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)
	ctx := context.Background()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// 450 rows across 2 signals — exceeds sqliteBulkChunkRows (200) so the
	// internal chunking loop must span multiple statements within one call.
	valores := append(makeValores(1, base, 300), makeValores(2, base, 150)...)

	res, err := repo.UpsertBatchBulk(ctx, valores)
	if err != nil {
		t.Fatalf("UpsertBatchBulk: %v", err)
	}
	if res.Sent != 450 {
		t.Errorf("Sent = %d, want 450", res.Sent)
	}
	if res.Inserted != 450 {
		t.Errorf("Inserted = %d, want 450 (first run, nothing pre-existing)", res.Inserted)
	}

	// Re-running the exact same batch must insert nothing (idempotent MERGE
	// / ON CONFLICT DO NOTHING semantics) — this is the guarantee push
	// relies on to be safely re-runnable.
	res2, err := repo.UpsertBatchBulk(ctx, valores)
	if err != nil {
		t.Fatalf("UpsertBatchBulk (rerun): %v", err)
	}
	if res2.Inserted != 0 {
		t.Errorf("Inserted on rerun = %d, want 0 (idempotent)", res2.Inserted)
	}

	got, err := repo.FindBySenalID(ctx, 1)
	if err != nil {
		t.Fatalf("FindBySenalID: %v", err)
	}
	if len(got) != 300 {
		t.Errorf("FindBySenalID(1) returned %d rows, want 300", len(got))
	}
}

func TestUpsertBatchBulk_SQLite_Empty(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)

	res, err := repo.UpsertBatchBulk(context.Background(), nil)
	if err != nil {
		t.Fatalf("UpsertBatchBulk(nil): %v", err)
	}
	if res.Sent != 0 || res.Inserted != 0 {
		t.Errorf("expected zero-value result for empty input, got %+v", res)
	}
}

func TestUpsertBatchBulk_SQLite_NullValor(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)
	ctx := context.Background()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	valores := []models.RocValor{
		{Fecha: base, SyncedAt: base, SenalID: 1, Valor: nil}, // NULL VALOR must round-trip
	}
	res, err := repo.UpsertBatchBulk(ctx, valores)
	if err != nil {
		t.Fatalf("UpsertBatchBulk: %v", err)
	}
	if res.Inserted != 1 {
		t.Fatalf("Inserted = %d, want 1", res.Inserted)
	}

	got, err := repo.FindBySenalID(ctx, 1)
	if err != nil {
		t.Fatalf("FindBySenalID: %v", err)
	}
	if len(got) != 1 || got[0].Valor != nil {
		t.Errorf("expected 1 row with nil Valor, got %+v", got)
	}
}

func TestMaxFechaBySenalIDs_GroupedLookup(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)
	ctx := context.Background()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	valores := append(makeValores(1, base, 5), makeValores(2, base, 3)...)
	if _, err := repo.UpsertBatchBulk(ctx, valores); err != nil {
		t.Fatalf("seed UpsertBatchBulk: %v", err)
	}

	got, err := repo.MaxFechaBySenalIDs(ctx, []float64{1, 2, 3}) // 3 has no rows
	if err != nil {
		t.Fatalf("MaxFechaBySenalIDs: %v", err)
	}
	if _, ok := got[3]; ok {
		t.Errorf("signal 3 has no rows, should be absent from the map")
	}
	wantMax1 := base.Add(4 * time.Hour)
	if !got[1].Equal(wantMax1) {
		t.Errorf("MAX(FECHA) for signal 1 = %v, want %v", got[1], wantMax1)
	}
	wantMax2 := base.Add(2 * time.Hour)
	if !got[2].Equal(wantMax2) {
		t.Errorf("MAX(FECHA) for signal 2 = %v, want %v", got[2], wantMax2)
	}
}

func TestFindBySenalIDsRango_MultiSignal(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)
	ctx := context.Background()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	valores := append(makeValores(1, base, 5), makeValores(2, base, 5)...)
	if _, err := repo.UpsertBatchBulk(ctx, valores); err != nil {
		t.Fatalf("seed UpsertBatchBulk: %v", err)
	}

	got, err := repo.FindBySenalIDsRango(ctx, []float64{1, 2},
		base.Add(1*time.Hour), base.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("FindBySenalIDsRango: %v", err)
	}
	// Each signal has hours 1,2,3 in range → 3 rows × 2 signals = 6.
	if len(got) != 6 {
		t.Fatalf("got %d rows, want 6", len(got))
	}
	for _, v := range got {
		if v.SenalID != 1 && v.SenalID != 2 {
			t.Errorf("unexpected SenalID %v in result", v.SenalID)
		}
	}
}

func TestFindBySenalIDsRango_EmptyIDs(t *testing.T) {
	database := newTestSQLite(t)
	repo := NewValorRepository(database)

	got, err := repo.FindBySenalIDsRango(context.Background(), nil, time.Now(), time.Now())
	if err != nil {
		t.Fatalf("FindBySenalIDsRango(nil ids): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty result, got %d rows", len(got))
	}
}
