package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"goSQL/api"
	"goSQL/db"
)

// runServe starts the REST API server.
//
// Usage:  roc-valores [--sqlite path] serve [:port]
//
// The server exposes JSON endpoints under /api/* and /dataservice/* and
// nothing else. Used when this backend IS the frontend's data source (dev,
// or any deployment without direct GIO access). On a machine that has GIO
// access, use `serve --static` instead — see runServeStatic below.
func runServe(ctx context.Context, database *db.DB, addr string) error {
	srv := api.New(database)

	// Graceful shutdown on SIGINT / SIGTERM.
	srvCtx, cancel := context.WithCancel(ctx)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-quit
		log.Println("[serve] shutting down…")
		cancel()
	}()

	return srv.ListenAndServe(srvCtx, addr)
}

// runServeStatic serves a pre-built web-dashboard/dist/ as static files, with
// no database connection at all. If gioProxyBase is empty, it registers no
// /api or /dataservice routes either — the frontend must have been built
// with VITE_API_BASE pointed at GIO directly (browser → GIO, no CORS
// workaround needed, but requires GIO to send Access-Control-Allow-Origin).
//
// Usage:
//
//	roc-valores serve --static ./dist [:port]                                  # direct mode
//	roc-valores serve --static ./dist --gio-proxy https://gio.epm.com.co [:port] # proxied mode
//
// Proxied mode (gioProxyBase set) is a TEMPORARY workaround for GIO not
// (yet) sending CORS headers for this dashboard's origin — the browser can't
// call gio.epm.com.co directly, so it calls this server's own /dataservice/*
// instead (same-origin, no CORS involved) and this process forwards the
// request to GIO server-to-server, where CORS doesn't apply at all (it's a
// browser-only mechanism). The proxy only forwards bytes — no data is read,
// transformed, or persisted here — but this DOES put the backend back in the
// data path, which is why this is opt-in and meant to be temporary: once
// GIO's team allowlists the dashboard's origin, rebuild the frontend with
// VITE_API_BASE=https://gio.epm.com.co and drop --gio-proxy.
//
// In proxied mode the frontend must be built WITHOUT VITE_API_BASE (relative
// paths, same-origin) — see `make dashboard-build-gio-proxy`.
func runServeStatic(ctx context.Context, dir string, gioProxyBase string, addr string) error {
	indexPath := filepath.Join(dir, "index.html")
	if _, err := os.Stat(indexPath); err != nil {
		return fmt.Errorf("no se encontró %s — ¿corriste 'npm run build' en web-dashboard/?: %w", indexPath, err)
	}

	mux := http.NewServeMux()
	mode := "sin API propia — el frontend consume GIO directamente"

	if gioProxyBase != "" {
		target, err := url.Parse(gioProxyBase)
		if err != nil {
			return fmt.Errorf("--gio-proxy inválido %q: %w", gioProxyBase, err)
		}
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = target.Host // some servers key off Host, not just SNI/target
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				log.Printf("[serve-static] proxy GIO error %s %s: %v", r.Method, r.URL.Path, err)
				http.Error(w, `{"error":"gio proxy unreachable"}`, http.StatusBadGateway)
			},
		}
		// Scoped to /dataservice/ only — this is a workaround for one specific
		// contract, not a general open proxy.
		mux.Handle("/dataservice/", proxy)
		mode = "proxy TEMPORAL /dataservice/* → " + gioProxyBase + " (workaround CORS — ver CLAUDE.md)"
	}

	mux.Handle("/", http.FileServer(spaFileSystem{http.Dir(dir)}))

	srv := &http.Server{Addr: addr, Handler: mux}

	srvCtx, cancel := context.WithCancel(ctx)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-quit
		log.Println("[serve-static] shutting down…")
		cancel()
	}()
	go func() {
		<-srvCtx.Done()
		shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShut()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("[serve-static] sirviendo %s en %s (%s)", dir, addr, mode)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// spaFileSystem falls back to index.html for any path that doesn't exist on
// disk, so Vue Router's history-mode client-side routes (e.g. /dashboard,
// deep-linked or reloaded) resolve instead of 404ing. Delegates all path
// resolution/cleaning to http.Dir, which already guards against traversal.
type spaFileSystem struct {
	root http.FileSystem
}

func (fs spaFileSystem) Open(name string) (http.File, error) {
	f, err := fs.root.Open(name)
	if os.IsNotExist(err) {
		return fs.root.Open("index.html")
	}
	return f, err
}
