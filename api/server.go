// Package api exposes a read-only REST/JSON layer on top of the
// ROC_SENALES / ROC_VALORES repositories.  It is used by the "serve"
// subcommand to power the monitoring dashboard.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"goSQL/db"
	"goSQL/models"
	"goSQL/repository"
)

// Server holds the repositories and the HTTP mux.
type Server struct {
	db             *db.DB
	senalRepo      *repository.SenalRepository
	valorRepo      *repository.ValorRepository
	mux            *http.ServeMux
	allowedOrigins []string // "*" (default) or a fixed allow-list from CORS_ALLOWED_ORIGINS
}

// New creates a Server, wires the API routes, and returns it.
// The server is API-only — the Vue dashboard (or any other frontend)
// runs separately and talks to it exclusively over HTTP/JSON.
func New(database *db.DB) *Server {
	s := &Server{
		db:             database,
		senalRepo:      repository.NewSenalRepository(database),
		valorRepo:      repository.NewValorRepository(database),
		mux:            http.NewServeMux(),
		allowedOrigins: corsOriginsFromEnv(),
	}

	// ── generic REST API ─────────────────────────────────────────────────────
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/stations", s.handleStations)
	s.mux.HandleFunc("GET /api/signals", s.handleSignals)
	s.mux.HandleFunc("GET /api/values", s.handleValues)
	s.mux.HandleFunc("GET /api/overview", s.handleOverview)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)

	// ── GIO-compatible dataservice API ───────────────────────────────────────
	// Mirrors the legacy GIO "sa/<code>" contract so existing GIO-based
	// consumers can point at this server without changes.
	s.mux.HandleFunc("GET /dataservice/api/consulta/sa/1000", s.handleGioSenales)
	s.mux.HandleFunc("GET /dataservice/api/consulta/sa/1001", s.handleGioValores)

	return s
}

// corsOriginsFromEnv reads CORS_ALLOWED_ORIGINS (comma-separated) and returns
// the allow-list. Unset or empty → ["*"], preserving the previous open-CORS
// default so local frontend development keeps working out of the box.
func corsOriginsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
	if raw == "" {
		return []string{"*"}
	}
	var out []string
	for o := range strings.SplitSeq(raw, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		return []string{"*"}
	}
	return out
}

// ListenAndServe starts the HTTP server.  Blocks until the context is
// cancelled, then shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:    addr,
		Handler: s.cors(s.mux),
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("[api] listening on %s", addr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// ── middleware ────────────────────────────────────────────────────────────────

// cors applies the CORS_ALLOWED_ORIGINS allow-list (default "*" for local
// frontend development). When a fixed list is configured, the request's
// Origin header is echoed back only if it matches — otherwise no
// Access-Control-Allow-Origin header is set and the browser blocks the read.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		for _, allowed := range s.allowedOrigins {
			if allowed == "*" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
				break
			}
			if strings.EqualFold(allowed, origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				break
			}
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ── helpers ──────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func ptrOr(p *string, fallback string) string {
	if p == nil {
		return fallback
	}
	return *p
}

// matchesFilter reports whether val satisfies filter. An empty filter
// matches everything (case-insensitive exact match otherwise).
func matchesFilter(val, filter string) bool {
	return filter == "" || strings.EqualFold(val, filter)
}

// gioTimeLayout is the legacy GIO date-time format: "2006-01-02 15:04:05"
// (space-separated, no timezone — assumed local/server time).
const gioTimeLayout = "2006-01-02 15:04:05"

// gioFechaLayout is the legacy GIO output format for FECHA values,
// e.g. "2026-06-23 00:00:00.000".
const gioFechaLayout = "2006-01-02 15:04:05.000"

// ── handlers ─────────────────────────────────────────────────────────────────

// HealthDTO is the JSON shape for /api/health.
type HealthDTO struct {
	Status  string `json:"status"`
	Backend string `json:"backend"`
	Error   string `json:"error,omitempty"`
}

// handleHealth pings the active database and reports its dialect.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	backend := "oracle"
	if s.db.Dialect == db.DialectSQLite {
		backend = "sqlite"
	}
	if err := s.db.HealthCheck(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, HealthDTO{Status: "down", Backend: backend, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, HealthDTO{Status: "ok", Backend: backend})
}

// StationDTO is the JSON shape for /api/stations.
type StationDTO struct {
	Name        string `json:"name"`
	SignalCount int    `json:"signal_count"`
	ActiveCount int    `json:"active_count"`
}

// handleStations returns distinct B1 values with signal counts.
func (s *Server) handleStations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	senales, err := s.senalRepo.FindAll(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	type stationAcc struct {
		total  int
		active int
	}
	byStation := make(map[string]*stationAcc)
	var order []string

	for _, sig := range senales {
		name := ptrOr(sig.B1, "?")
		acc, ok := byStation[name]
		if !ok {
			acc = &stationAcc{}
			byStation[name] = acc
			order = append(order, name)
		}
		acc.total++
		if sig.EstaActivo() {
			acc.active++
		}
	}

	out := make([]StationDTO, 0, len(order))
	for _, name := range order {
		acc := byStation[name]
		out = append(out, StationDTO{
			Name:        name,
			SignalCount: acc.total,
			ActiveCount: acc.active,
		})
	}
	writeJSON(w, 200, out)
}

// SignalDTO is the JSON shape for /api/signals.
type SignalDTO struct {
	SenalID  float64 `json:"senal_id"`
	B1       string  `json:"b1"`
	B2       string  `json:"b2"`
	B3       string  `json:"b3"`
	Element  string  `json:"element"`
	Unidades string  `json:"unidades"`
	Activo   bool    `json:"activo"`
}

// handleSignals returns all signals, optionally filtered by station/b1,
// b2 (medidor), b3 (grupo) and element.
func (s *Server) handleSignals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	senales, err := s.senalRepo.FindAll(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	q := r.URL.Query()
	// "station" is the original dashboard param name; "b1" mirrors the
	// PARTE 1 API spec. Both are accepted for the same filter.
	b1Filter := q.Get("b1")
	if b1Filter == "" {
		b1Filter = q.Get("station")
	}
	b2Filter := q.Get("b2")
	b3Filter := q.Get("b3")
	elementFilter := q.Get("element")

	out := make([]SignalDTO, 0, len(senales))
	for _, sig := range filterSenales(senales, b1Filter, b2Filter, b3Filter, elementFilter) {
		out = append(out, SignalDTO{
			SenalID:  sig.SenalID,
			B1:       ptrOr(sig.B1, ""),
			B2:       ptrOr(sig.B2, ""),
			B3:       ptrOr(sig.B3, ""),
			Element:  ptrOr(sig.Element, ""),
			Unidades: ptrOr(sig.Unidades, ""),
			Activo:   sig.EstaActivo(),
		})
	}
	writeJSON(w, 200, out)
}

// filterSenales returns the subset of senales matching every non-empty filter.
func filterSenales(senales []models.RocSenal, b1, b2, b3, element string) []models.RocSenal {
	out := make([]models.RocSenal, 0, len(senales))
	for _, sig := range senales {
		if !matchesFilter(ptrOr(sig.B1, ""), b1) {
			continue
		}
		if !matchesFilter(ptrOr(sig.B2, ""), b2) {
			continue
		}
		if !matchesFilter(ptrOr(sig.B3, ""), b3) {
			continue
		}
		if !matchesFilter(ptrOr(sig.Element, ""), element) {
			continue
		}
		out = append(out, sig)
	}
	return out
}

// ValueDTO is the JSON shape for /api/values.
type ValueDTO struct {
	Fecha    string   `json:"fecha"`
	SyncedAt string   `json:"synced_at"`
	SenalID  float64  `json:"senal_id"`
	Valor    *float64 `json:"valor"`
}

// handleValues returns time series values.
//
// Two modes:
//   - single-signal: ?senal_id=<id>[&from=&to=] (RFC3339) — unchanged
//     behaviour, from/to optional (all history when omitted).
//   - station/group: ?b1=<B1>[&b2=&b3=&element=]&from=&to= (RFC3339,
//     required) — resolves matching signals first, then queries their
//     values in the given range in a single round trip.
func (s *Server) handleValues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	idStr := q.Get("senal_id")
	fromStr := q.Get("from")
	toStr := q.Get("to")

	var valores []models.RocValor

	if idStr != "" {
		senalID, err := strconv.ParseFloat(idStr, 64)
		if err != nil {
			writeErr(w, 400, "invalid senal_id")
			return
		}

		if fromStr != "" && toStr != "" {
			desde, err1 := time.Parse(time.RFC3339, fromStr)
			hasta, err2 := time.Parse(time.RFC3339, toStr)
			if err1 != nil || err2 != nil {
				writeErr(w, 400, "from/to must be RFC3339")
				return
			}
			valores, err = s.valorRepo.FindByRango(ctx, senalID, desde, hasta)
		} else {
			// No range: return ALL values for this signal.
			valores, err = s.valorRepo.FindBySenalID(ctx, senalID)
		}
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	} else {
		b1 := q.Get("b1")
		if b1 == "" {
			writeErr(w, 400, "missing senal_id or b1 parameter")
			return
		}
		if fromStr == "" || toStr == "" {
			writeErr(w, 400, "from and to (RFC3339) are required when querying by b1")
			return
		}
		desde, err1 := time.Parse(time.RFC3339, fromStr)
		hasta, err2 := time.Parse(time.RFC3339, toStr)
		if err1 != nil || err2 != nil {
			writeErr(w, 400, "from/to must be RFC3339")
			return
		}

		senales, err := s.senalRepo.FindAll(ctx)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		matched := filterSenales(senales, b1, q.Get("b2"), q.Get("b3"), q.Get("element"))
		ids := make([]float64, len(matched))
		for i, sig := range matched {
			ids[i] = sig.SenalID
		}

		valores, err = s.valorRepo.FindBySenalIDsRango(ctx, ids, desde, hasta)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}

	out := make([]ValueDTO, 0, len(valores))
	for _, v := range valores {
		out = append(out, ValueDTO{
			// v.Fecha/SyncedAt are already correctly time.Local-tagged by the
			// repository (repository.FromOraTS on the Oracle path) — no .UTC()
			// here, or this would shift the digits instead of just labeling
			// them, same class of bug as lib/gio.ts's parseGioFecha had.
			Fecha:    v.Fecha.Format(time.RFC3339),
			SyncedAt: v.SyncedAt.Format(time.RFC3339),
			SenalID:  v.SenalID,
			Valor:    v.Valor,
		})
	}
	writeJSON(w, 200, out)
}

// OverviewRow is returned by /api/overview — latest value per signal.
type OverviewRow struct {
	SenalID   float64  `json:"senal_id"`
	B1        string   `json:"b1"`
	B2        string   `json:"b2"`
	B3        string   `json:"b3"`
	Element   string   `json:"element"`
	Unidades  string   `json:"unidades"`
	LastFecha *string  `json:"last_fecha"`
	LastValor *float64 `json:"last_valor"`
}

// handleOverview returns the latest value for every active signal.
func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	senales, err := s.senalRepo.FindActivas(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	// Dashboard-specific query: latest value per signal in one scan.
	var q string
	if s.db.Dialect == db.DialectSQLite {
		q = `SELECT v.SENAL_ID, v.FECHA, v.VALOR
		     FROM ROC_VALORES v
		     INNER JOIN (
		       SELECT SENAL_ID, MAX(FECHA) AS mf
		       FROM ROC_VALORES GROUP BY SENAL_ID
		     ) latest ON v.SENAL_ID = latest.SENAL_ID AND v.FECHA = latest.mf`
	} else {
		q = `SELECT v.SENAL_ID, v.FECHA, v.VALOR
		     FROM HEPMGA.ROC_VALORES v
		     INNER JOIN (
		       SELECT SENAL_ID, MAX(FECHA) AS mf
		       FROM HEPMGA.ROC_VALORES GROUP BY SENAL_ID
		     ) latest ON v.SENAL_ID = latest.SENAL_ID AND v.FECHA = latest.mf`
	}

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()

	type latestInfo struct {
		fecha string
		valor *float64
	}
	latestByID := make(map[float64]latestInfo)

	for rows.Next() {
		var senalID float64
		var valor sql.NullFloat64
		if s.db.Dialect == db.DialectSQLite {
			var fechaStr string
			if err := rows.Scan(&senalID, &fechaStr, &valor); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			v := latestInfo{fecha: fechaStr}
			if valor.Valid {
				v.valor = &valor.Float64
			}
			latestByID[senalID] = v
		} else {
			var fecha time.Time
			if err := rows.Scan(&senalID, &fecha, &valor); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			// Raw SQL, bypasses ValorRepository — re-tag manually, same as
			// repository.FromOraTS (see valorRepository.go for why).
			v := latestInfo{fecha: repository.FromOraTS(fecha).Format(time.RFC3339)}
			if valor.Valid {
				v.valor = &valor.Float64
			}
			latestByID[senalID] = v
		}
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	out := make([]OverviewRow, 0, len(senales))
	for _, sig := range senales {
		row := OverviewRow{
			SenalID:  sig.SenalID,
			B1:       ptrOr(sig.B1, ""),
			B2:       ptrOr(sig.B2, ""),
			B3:       ptrOr(sig.B3, ""),
			Element:  ptrOr(sig.Element, ""),
			Unidades: ptrOr(sig.Unidades, ""),
		}
		if info, ok := latestByID[sig.SenalID]; ok {
			row.LastFecha = &info.fecha
			row.LastValor = info.valor
		}
		out = append(out, row)
	}
	writeJSON(w, 200, out)
}

// StatsDTO is the JSON shape for /api/stats.
type StatsDTO struct {
	TotalSignals  int    `json:"total_signals"`
	ActiveSignals int    `json:"active_signals"`
	TotalValues   int    `json:"total_values"`
	MinFecha      string `json:"min_fecha"`
	MaxFecha      string `json:"max_fecha"`
	StationCount  int    `json:"station_count"`
}

// handleStats returns global statistics.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	senales, err := s.senalRepo.FindAll(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	total := len(senales)
	active := 0
	stations := make(map[string]struct{})
	for _, sig := range senales {
		if sig.EstaActivo() {
			active++
		}
		if sig.B1 != nil {
			stations[*sig.B1] = struct{}{}
		}
	}

	// Value counts + date range
	var countQ, rangeQ string
	if s.db.Dialect == db.DialectSQLite {
		countQ = `SELECT COUNT(*) FROM ROC_VALORES`
		rangeQ = `SELECT MIN(FECHA), MAX(FECHA) FROM ROC_VALORES`
	} else {
		countQ = `SELECT COUNT(*) FROM HEPMGA.ROC_VALORES`
		rangeQ = `SELECT MIN(FECHA), MAX(FECHA) FROM HEPMGA.ROC_VALORES`
	}

	var totalValues int
	_ = s.db.QueryRowContext(ctx, countQ).Scan(&totalValues)

	dto := StatsDTO{
		TotalSignals:  total,
		ActiveSignals: active,
		TotalValues:   totalValues,
		StationCount:  len(stations),
	}

	if s.db.Dialect == db.DialectSQLite {
		var minF, maxF sql.NullString
		if err := s.db.QueryRowContext(ctx, rangeQ).Scan(&minF, &maxF); err == nil {
			if minF.Valid {
				dto.MinFecha = minF.String
			}
			if maxF.Valid {
				dto.MaxFecha = maxF.String
			}
		}
	} else {
		var minF, maxF sql.NullTime
		if err := s.db.QueryRowContext(ctx, rangeQ).Scan(&minF, &maxF); err == nil {
			// Raw SQL, bypasses ValorRepository — re-tag manually, same as
			// repository.FromOraTS (see valorRepository.go for why).
			if minF.Valid {
				dto.MinFecha = repository.FromOraTS(minF.Time).Format(time.RFC3339)
			}
			if maxF.Valid {
				dto.MaxFecha = repository.FromOraTS(maxF.Time).Format(time.RFC3339)
			}
		}
	}

	writeJSON(w, 200, dto)
}

// ── GIO-compatible dataservice API ──────────────────────────────────────────
//
// These two handlers replicate the response shape of the legacy GIO
// "sa/<code>" data service so existing GIO consumers can be repointed at
// this server without changing their parsing code. They are thin adapters
// over the same repositories used by /api/* — no separate data path.

// GioSenalDTO is the JSON shape for GET /dataservice/api/consulta/sa/1000.
type GioSenalDTO struct {
	SenalID  float64 `json:"SENAL_ID"`
	B1       string  `json:"B1"`
	B2       string  `json:"B2"`
	B3       string  `json:"B3"`
	Element  string  `json:"ELEMENT"`
	Unidades string  `json:"UNIDADES"`
}

// handleGioSenales returns the signal catalog, optionally filtered by
// station. Query params: B1, B2, B3, ELEMENT — all optional, exact match.
// Omitting B1 returns the full catalog (used by the dashboard to build its
// station list and signal picker from a single cached call).
//
//	GET /dataservice/api/consulta/sa/1000?B1=GLLCUIVA
//	GET /dataservice/api/consulta/sa/1000                (full catalog)
func (s *Server) handleGioSenales(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	senales, err := s.senalRepo.FindAll(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	matched := filterSenales(senales, q.Get("B1"), q.Get("B2"), q.Get("B3"), q.Get("ELEMENT"))
	out := make([]GioSenalDTO, 0, len(matched))
	for _, sig := range matched {
		out = append(out, GioSenalDTO{
			SenalID:  sig.SenalID,
			B1:       ptrOr(sig.B1, ""),
			B2:       ptrOr(sig.B2, ""),
			B3:       ptrOr(sig.B3, ""),
			Element:  ptrOr(sig.Element, ""),
			Unidades: ptrOr(sig.Unidades, ""),
		})
	}
	writeJSON(w, 200, out)
}

// GioValorDTO is the JSON shape for GET /dataservice/api/consulta/sa/1001.
type GioValorDTO struct {
	Fecha   string   `json:"FECHA"`
	B1      string   `json:"B1"`
	B2      string   `json:"B2"`
	B3      string   `json:"B3"`
	Element string   `json:"ELEMENT"`
	Valor   *float64 `json:"VALOR"`
}

// handleGioValores returns time series values for a station in a date range.
// Query params: Desde, Hasta ("2006-01-02 15:04:05", required), B1 (required),
// B2, B3, ELEMENT (optional, exact match).
//
//	GET /dataservice/api/consulta/sa/1001?Desde=2026-06-23 00:00:00&Hasta=2026-06-23 01:00:00&B1=GLLCUIVA
func (s *Server) handleGioValores(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	b1 := q.Get("B1")
	if b1 == "" {
		writeErr(w, 400, "missing B1 parameter")
		return
	}
	desdeStr, hastaStr := q.Get("Desde"), q.Get("Hasta")
	if desdeStr == "" || hastaStr == "" {
		writeErr(w, 400, "missing Desde/Hasta parameters")
		return
	}
	desde, err1 := time.Parse(gioTimeLayout, desdeStr)
	hasta, err2 := time.Parse(gioTimeLayout, hastaStr)
	if err1 != nil || err2 != nil {
		writeErr(w, 400, "Desde/Hasta must be \"YYYY-MM-DD HH:MM:SS\"")
		return
	}

	senales, err := s.senalRepo.FindAll(ctx)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	matched := filterSenales(senales, b1, q.Get("B2"), q.Get("B3"), q.Get("ELEMENT"))
	if len(matched) == 0 {
		writeJSON(w, 200, []GioValorDTO{})
		return
	}

	sigByID := make(map[float64]models.RocSenal, len(matched))
	ids := make([]float64, len(matched))
	for i, sig := range matched {
		ids[i] = sig.SenalID
		sigByID[sig.SenalID] = sig
	}

	valores, err := s.valorRepo.FindBySenalIDsRango(ctx, ids, desde, hasta)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	out := make([]GioValorDTO, 0, len(valores))
	for _, v := range valores {
		sig := sigByID[v.SenalID]
		out = append(out, GioValorDTO{
			// v.Fecha is already correctly time.Local-tagged by the repository
			// — no .UTC() here. Real GIO's own sa/1001 returns raw Bogotá
			// wall-clock digits (verified against production); this mirrors
			// that instead of shifting them.
			Fecha:   v.Fecha.Format(gioFechaLayout),
			B1:      ptrOr(sig.B1, ""),
			B2:      ptrOr(sig.B2, ""),
			B3:      ptrOr(sig.B3, ""),
			Element: ptrOr(sig.Element, ""),
			Valor:   v.Valor,
		})
	}
	writeJSON(w, 200, out)
}
