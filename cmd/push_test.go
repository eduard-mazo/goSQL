package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"goSQL/db"
	"goSQL/models"
	"goSQL/repository"
)

func TestChunkValores(t *testing.T) {
	valores := make([]models.RocValor, 450)
	chunks := chunkValores(valores, 200)
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3", len(chunks))
	}
	if len(chunks[0]) != 200 || len(chunks[1]) != 200 || len(chunks[2]) != 50 {
		t.Errorf("unexpected chunk sizes: %d, %d, %d", len(chunks[0]), len(chunks[1]), len(chunks[2]))
	}

	if chunks := chunkValores(nil, 200); len(chunks) != 0 {
		t.Errorf("chunkValores(nil) = %d chunks, want 0", len(chunks))
	}

	// size <= 0 falls back to the default instead of infinite-looping.
	single := make([]models.RocValor, 5)
	if chunks := chunkValores(single, 0); len(chunks) != 1 {
		t.Errorf("chunkValores with size=0 should fall back to default batch size, got %d chunks", len(chunks))
	}
}

func TestRetryWithBackoff_SucceedsAfterTransientFailures(t *testing.T) {
	calls := 0
	attempts := 0
	err := retryWithBackoff(context.Background(), 3, time.Millisecond, func() error {
		calls++
		if calls < 3 {
			return errors.New("transient")
		}
		return nil
	}, &attempts)
	if err != nil {
		t.Fatalf("retryWithBackoff: %v", err)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (2 retries before success)", attempts)
	}
}

func TestRetryWithBackoff_ExhaustsRetries(t *testing.T) {
	calls := 0
	attempts := 0
	wantErr := errors.New("permanent")
	err := retryWithBackoff(context.Background(), 2, time.Millisecond, func() error {
		calls++
		return wantErr
	}, &attempts)
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if calls != 3 { // 1 initial + 2 retries
		t.Errorf("calls = %d, want 3", calls)
	}
}

func TestRetryWithBackoff_RespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	err := retryWithBackoff(ctx, 5, time.Millisecond, func() error {
		return errors.New("boom")
	}, &attempts)
	if err == nil {
		t.Fatal("expected an error when fn always fails")
	}
}

// TestPushOptions_Defaults verifies zero-valued fields fall back correctly,
// and that explicit values are preserved.
func TestPushOptions_Defaults(t *testing.T) {
	got := PushOptions{}.withDefaults()
	want := PushOptions{
		BatchSize:    defaultPushBatchSize,
		Workers:      defaultPushWorkers,
		MaxRetries:   defaultPushMaxRetries,
		RetryBackoff: defaultPushRetryBackoff,
	}
	if got != want {
		t.Errorf("withDefaults() = %+v, want %+v", got, want)
	}

	custom := PushOptions{BatchSize: 50, Workers: 2, MaxRetries: 1, RetryBackoff: time.Second}.withDefaults()
	if custom.BatchSize != 50 || custom.Workers != 2 || custom.MaxRetries != 1 || custom.RetryBackoff != time.Second {
		t.Errorf("withDefaults() should not override explicit values, got %+v", custom)
	}
}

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

// TestPushSQLiteToOracle_EndToEnd exercises the full orchestration
// (remap → grouped MAX(FECHA) → batched writes → idempotent re-run) using
// two SQLite databases: one standing in for the "source" and one for the
// "destination" (Oracle). This validates every stage EXCEPT the Oracle
// array-bind path itself (repository.ValorRepository.UpsertBatchBulk takes
// the SQLite branch on both ends here) — that path can only be exercised
// against a real Oracle instance, which this environment does not have.
func TestPushSQLiteToOracle_EndToEnd(t *testing.T) {
	source := newTestSQLite(t)
	dest := newTestSQLite(t)
	ctx := context.Background()

	sourceSenalRepo := repository.NewSenalRepository(source)
	sourceValorRepo := repository.NewValorRepository(source)

	// Seed 2 signals with 30 values each in the source DB.
	senales := []models.RocSenal{
		{SenalID: 1, B1: models.S("EST1"), B2: models.S("M1"), B3: models.S("BRAZO1"), Element: models.S("PPH"), Unidades: models.S("un"), Activo: "S"},
		{SenalID: 2, B1: models.S("EST1"), B2: models.S("M1"), B3: models.S("BRAZO1"), Element: models.S("TPH"), Unidades: models.S("un"), Activo: "S"},
	}
	for _, s := range senales {
		if err := sourceSenalRepo.Insert(ctx, s); err != nil {
			t.Fatalf("seed signal: %v", err)
		}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	valores := append(makeValores(1, base, 30), makeValores(2, base, 30)...)
	if _, err := sourceValorRepo.UpsertBatchBulk(ctx, valores); err != nil {
		t.Fatalf("seed values: %v", err)
	}

	opts := PushOptions{BatchSize: 10, Workers: 2, MaxRetries: 1, RetryBackoff: time.Millisecond}
	res, err := PushSQLiteToOracle(ctx, source, dest, opts)
	if err != nil {
		t.Fatalf("PushSQLiteToOracle: %v", err)
	}
	if res.SignalsTotal != 2 {
		t.Errorf("SignalsTotal = %d, want 2", res.SignalsTotal)
	}
	if res.SignalsWithNew != 2 {
		t.Errorf("SignalsWithNew = %d, want 2", res.SignalsWithNew)
	}
	if res.Inserted != 60 {
		t.Errorf("Inserted = %d, want 60", res.Inserted)
	}
	if res.BatchesSent != 6 { // 60 rows / batch size 10
		t.Errorf("BatchesSent = %d, want 6", res.BatchesSent)
	}

	// Re-running must be a no-op (idempotent) and report AL DIA (0 inserted).
	res2, err := PushSQLiteToOracle(ctx, source, dest, opts)
	if err != nil {
		t.Fatalf("PushSQLiteToOracle (rerun): %v", err)
	}
	if res2.Inserted != 0 {
		t.Errorf("Inserted on rerun = %d, want 0", res2.Inserted)
	}
	if res2.SignalsUpToDate != 2 {
		t.Errorf("SignalsUpToDate on rerun = %d, want 2", res2.SignalsUpToDate)
	}

	destValorRepo := repository.NewValorRepository(dest)
	got, err := destValorRepo.FindBySenalID(ctx, 1)
	if err != nil {
		t.Fatalf("FindBySenalID on dest: %v", err)
	}
	if len(got) != 30 {
		t.Errorf("dest signal 1 has %d rows, want 30", len(got))
	}
}

// makeValores builds n synthetic RocValor rows for senalID, one hour apart
// starting at base. Mirrors repository.makeValores (unexported, package-local).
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
