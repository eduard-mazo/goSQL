# ──────────────────────────────────────────────────────────────────────────────
#  roc-valores — Makefile
#  Módulo Go: goSQL  |  Drivers: sijms/go-ora (Oracle) + modernc/sqlite (SQLite)
# ──────────────────────────────────────────────────────────────────────────────

# ── variables ─────────────────────────────────────────────────────────────────
BINARY    := roc-valores
MODULE    := goSQL
MAIN      := ./cmd
BUILD_DIR := ./bin

# Target OS/arch — defaults to the build machine's own (go env already knows
# this correctly, including under MSYS2/Git Bash on Windows). Override to
# cross-compile for a DIFFERENT machine, e.g. building on Windows/macOS for a
# Linux server: make package-gio GOOS=linux GOARCH=amd64
# No CGO anywhere in this repo (go-ora, modernc.org/sqlite are pure Go), so
# cross-compilation just works — no C toolchain needed for the target.
GOOS   ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

ifeq ($(GOOS),windows)
  EXT := .exe
else
  EXT :=
endif

TARGET   := $(BUILD_DIR)/$(BINARY)$(EXT)
VERSION  := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TS := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null || echo unknown)

LDFLAGS  := -s -w \
            -X main.version=$(VERSION) \
            -X main.commit=$(COMMIT) \
            -X main.buildTime=$(BUILD_TS)

PKGS     = $(shell go list ./... 2>/dev/null)

# SQLite database path (override: make serve SQLITE_DB=./other.db)
SQLITE_DB ?= ./roc.db

# API server port (override: make serve API_PORT=3000)
API_PORT ?= 8080

# Dashboard (Vue 3 + Vite) — requires Node >= 18
DASHBOARD_DIR := ./web-dashboard
DASHBOARD_DIST := $(DASHBOARD_DIR)/dist

# GIO base URL baked into the frontend at build time for the GIO-integrated
# deployment (override: make build-gio GIO_API_BASE=https://otra-url)
GIO_API_BASE ?= https://gio.epm.com.co

# Where `make package-gio` assembles the deployable bundle
PACKAGE_DIR := ./dist-package

# Subpath the dashboard is mounted under when nginx serves dist/ directly on
# the same origin as GIO (e.g. gio.epm.com.co/ui/roc/) — see `make package-nginx`
# and deploy/nginx-roc-monitor.conf. Same-origin means no CORS workaround needed:
# this is the deployment target the --gio-proxy backend workaround exists to
# get you to eventually.
BASE_PATH ?= /ui/roc/

# ── targets ──────────────────────────────────────────────────────────────────
.DEFAULT_GOAL := help

.PHONY: all build build-race build-all build-gio build-gio-proxy \
        run seed sync \
        run-sqlite seed-sqlite sync-sqlite push-to-oracle backfill-oracle \
        serve serve-oracle serve-static serve-static-proxy \
        dashboard-install dashboard-dev dashboard-build dashboard-build-gio dashboard-build-nginx \
        package-gio package-gio-proxy package-nginx \
        dev \
        test test-verbose test-race test-cover \
        vet fmt fmt-check lint staticcheck check \
        tidy deps deps-list \
        clean help

# ── build ─────────────────────────────────────────────────────────────────────

## all: fmt + vet + build
all: fmt vet build

## build: compila el binario en ./bin/ (GOOS/GOARCH override para cross-compile)
build:
	@echo "==> build  $(TARGET)  [$(VERSION)]  GOOS=$(GOOS) GOARCH=$(GOARCH)"
	@mkdir -p $(BUILD_DIR)
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(TARGET) $(MAIN)
	@echo "    OK → $(TARGET)"

## build-race: compila con el detector de carreras (solo desarrollo, requiere CGO — no cross-compilable)
build-race:
	@echo "==> build (race detector)"
	@mkdir -p $(BUILD_DIR)
	go build -race -ldflags "$(LDFLAGS)" -o $(TARGET) $(MAIN)

## build-all: backend + frontend en un solo paso (deploy API-serving: frontend llama a este backend)
build-all: build dashboard-build
	@echo "==> build-all OK"
	@echo "    Backend:  $(TARGET)"
	@echo "    Frontend: $(DASHBOARD_DIST)/  (habla con este mismo backend vía /api ó /dataservice)"

## build-gio: backend + frontend apuntado a GIO_API_BASE (modo DIRECTO — requiere que GIO mande
## Access-Control-Allow-Origin para el origen del dashboard; si no, usa build-gio-proxy)
build-gio: build dashboard-build-gio
	@echo "==> build-gio OK"
	@echo "    Backend:  $(TARGET)  (solo recolección Modbus → Oracle: run/seed/sync/push/backfill)"
	@echo "    Frontend: $(DASHBOARD_DIST)/  (habla directo con $(GIO_API_BASE), no con este backend)"
	@echo "    Siguiente paso: make serve-static  (o copiar bin/ + $(DASHBOARD_DIST)/ al equipo destino)"

## build-gio-proxy: backend + frontend en rutas relativas — workaround TEMPORAL mientras GIO
## no manda CORS para el origen del dashboard (ver CLAUDE.md § "Workaround CORS")
build-gio-proxy: build dashboard-build
	@echo "==> build-gio-proxy OK"
	@echo "    Backend:  $(TARGET)  (recolección Modbus → Oracle + proxy TEMPORAL /dataservice/* → $(GIO_API_BASE))"
	@echo "    Frontend: $(DASHBOARD_DIST)/  (llama a su propio origen; este backend reenvía a GIO server-a-server)"
	@echo "    Siguiente paso: make serve-static-proxy  (o make package-gio-proxy para empaquetar)"

# ── run (Oracle) ──────────────────────────────────────────────────────────────

## run: daemon Oracle — seed + sync cada hora en :05
run: build
	$(TARGET) run

## seed: inserta señales faltantes en Oracle ROC_SENALES y termina
seed: build
	$(TARGET) seed

## sync: seed + un ciclo delta-sync en Oracle y termina
sync: build
	$(TARGET) sync

# ── run (SQLite) ──────────────────────────────────────────────────────────────

## run-sqlite: daemon SQLite (SQLITE_DB=./roc.db) — seed + sync cada hora en :05
run-sqlite: build
	$(TARGET) --sqlite $(SQLITE_DB) run

## seed-sqlite: inserta señales faltantes en SQLite y termina
seed-sqlite: build
	$(TARGET) --sqlite $(SQLITE_DB) seed

## sync-sqlite: seed + un ciclo delta-sync en SQLite y termina
sync-sqlite: build
	$(TARGET) --sqlite $(SQLITE_DB) sync

## push-to-oracle: empuja datos de SQLite (SQLITE_DB) a Oracle (requiere .env)
push-to-oracle: build
	$(TARGET) --sqlite $(SQLITE_DB) push

## backfill-oracle: envía datos históricos de SQLite (SQLITE_DB) a Oracle (requiere .env)
backfill-oracle: build
	$(TARGET) --sqlite $(SQLITE_DB) backfill

# ── serve (API REST) ─────────────────────────────────────────────────────────

## serve: API REST con SQLite (API_PORT=8080, SQLITE_DB=./roc.db)
serve: build
	$(TARGET) --sqlite $(SQLITE_DB) serve :$(API_PORT)

## serve-oracle: API REST con Oracle (requiere .env, API_PORT=8080)
serve-oracle: build
	$(TARGET) serve :$(API_PORT)

## serve-static: sirve web-dashboard/dist ya compilado, sin /api ni DB (modo DIRECTO — build-gio)
serve-static: build
	@test -f $(DASHBOARD_DIST)/index.html || \
		{ echo "  $(DASHBOARD_DIST)/index.html no existe — corre 'make dashboard-build-gio' primero"; exit 1; }
	$(TARGET) --static $(DASHBOARD_DIST) serve :$(API_PORT)

## serve-static-proxy: como serve-static, pero reenvía /dataservice/* a GIO_API_BASE server-a-server
## (workaround TEMPORAL de CORS — usar con build-gio-proxy, ver CLAUDE.md)
serve-static-proxy: build
	@test -f $(DASHBOARD_DIST)/index.html || \
		{ echo "  $(DASHBOARD_DIST)/index.html no existe — corre 'make dashboard-build' primero"; exit 1; }
	$(TARGET) --static $(DASHBOARD_DIST) --gio-proxy $(GIO_API_BASE) serve :$(API_PORT)

# ── dashboard (Vue 3 + Vite) ─────────────────────────────────────────────────

## dashboard-install: instala dependencias npm del dashboard
dashboard-install:
	@echo "==> npm install (web-dashboard)"
	cd $(DASHBOARD_DIR) && npm install

## dashboard-dev: Vite dev server :5173 — proxy /api → localhost:API_PORT
dashboard-dev:
	@echo "==> vite dev (proxy /api → http://localhost:$(API_PORT))"
	cd $(DASHBOARD_DIR) && VITE_API_PORT=$(API_PORT) npm run dev

## dashboard-build: compila Vue → web-dashboard/dist/ (frontend habla con este mismo backend)
dashboard-build: dashboard-install
	@echo "==> dashboard build"
	cd $(DASHBOARD_DIR) && npm run build
	@echo "    OK → $(DASHBOARD_DIST)/"

## dashboard-build-gio: compila Vue con VITE_API_BASE=GIO_API_BASE horneado en el bundle
dashboard-build-gio: dashboard-install
	@echo "==> dashboard build (GIO_API_BASE=$(GIO_API_BASE))"
	cd $(DASHBOARD_DIR) && VITE_API_BASE=$(GIO_API_BASE) npm run build
	@echo "    OK → $(DASHBOARD_DIST)/  (bundle apunta a $(GIO_API_BASE) — recompilar si la URL cambia)"

## dashboard-build-nginx: compila con BASE_PATH + rutas API relativas — mismo origen
## que /dataservice/ bajo nginx (gio.epm.com.co/ui/roc/), sin CORS, sin backend proxy
dashboard-build-nginx: dashboard-install
	@echo "==> dashboard build (BASE_PATH=$(BASE_PATH), API relativa al mismo origen)"
	cd $(DASHBOARD_DIR) && VITE_BASE_PATH=$(BASE_PATH) npm run build
	@echo "    OK → $(DASHBOARD_DIST)/  (assets bajo $(BASE_PATH) — recompilar si la ruta cambia)"

## dev: compila y corre sin generar binario (Oracle, subcomando run)
dev:
	go run $(MAIN) run

# ── empaquetado (deploy GIO-integrado) ───────────────────────────────────────

## package-gio: build-gio + arma PACKAGE_DIR listo para copiar al equipo con acceso a GIO
package-gio: build-gio
	@echo "==> package-gio → $(PACKAGE_DIR)/"
	@rm -rf $(PACKAGE_DIR)
	@mkdir -p $(PACKAGE_DIR)/dist
	cp $(TARGET) $(PACKAGE_DIR)/
	cp config.yaml $(PACKAGE_DIR)/
	cp -r $(DASHBOARD_DIST)/. $(PACKAGE_DIR)/dist/
	@echo "    OK → $(PACKAGE_DIR)/  ($(notdir $(TARGET)) + config.yaml + dist/)"
	@echo ""
	@echo "    Falta copiar a mano (nunca van al repo ni al paquete):"
	@echo "      - .env               (credenciales Oracle, para 'run/seed/sync/push/backfill')"
	@echo ""
	@echo "    En el equipo destino:"
	@echo "      ./$(notdir $(TARGET)) run"
	@echo "      ./$(notdir $(TARGET)) --static ./dist serve :$(API_PORT)"

## package-gio-proxy: build-gio-proxy + arma PACKAGE_DIR (workaround TEMPORAL de CORS, ver CLAUDE.md)
package-gio-proxy: build-gio-proxy
	@echo "==> package-gio-proxy → $(PACKAGE_DIR)/"
	@rm -rf $(PACKAGE_DIR)
	@mkdir -p $(PACKAGE_DIR)/dist
	cp $(TARGET) $(PACKAGE_DIR)/
	cp config.yaml $(PACKAGE_DIR)/
	cp -r $(DASHBOARD_DIST)/. $(PACKAGE_DIR)/dist/
	@echo "    OK → $(PACKAGE_DIR)/  ($(notdir $(TARGET)) + config.yaml + dist/)"
	@echo ""
	@echo "    Falta copiar a mano (nunca van al repo ni al paquete):"
	@echo "      - .env               (credenciales Oracle, para 'run/seed/sync/push/backfill')"
	@echo ""
	@echo "    En el equipo destino:"
	@echo "      ./$(notdir $(TARGET)) run"
	@echo "      ./$(notdir $(TARGET)) --static ./dist --gio-proxy $(GIO_API_BASE) serve :$(API_PORT)"
	@echo ""
	@echo "    Este proxy es TEMPORAL: en cuanto GIO agregue Access-Control-Allow-Origin"
	@echo "    para el origen del dashboard, migra a 'make package-nginx' (despliegue final)."

## package-nginx: dashboard-build-nginx + arma un tar.gz de dist/ para el equipo de nginx/GIO
## (despliegue final recomendado: mismo origen que /dataservice/, sin CORS, sin proxy propio)
package-nginx: dashboard-build-nginx
	@echo "==> package-nginx → roc-monitor-ui.tar.gz"
	@rm -rf $(PACKAGE_DIR) roc-monitor-ui.tar.gz
	@mkdir -p $(PACKAGE_DIR)
	cp -r $(DASHBOARD_DIST)/. $(PACKAGE_DIR)/
	tar -czf roc-monitor-ui.tar.gz -C $(PACKAGE_DIR) .
	@echo "    OK → ./roc-monitor-ui.tar.gz  (contenido de dist/, para desplegar bajo $(BASE_PATH))"
	@echo ""
	@echo "    Entregar junto con deploy/nginx-roc-monitor.conf al equipo que administra"
	@echo "    gio.epm.com.co — ver CLAUDE.md § \"Despliegue nginx (producción)\"."
	@echo "    Este binario roc-valores NO participa en este despliegue — el frontend vive"
	@echo "    enteramente en nginx, hablando directo con /dataservice/ (mismo origen)."

# ── test ──────────────────────────────────────────────────────────────────────

## test: corre todos los tests unitarios
test:
	@echo "==> test"
	go test -count=1 -timeout 60s $(PKGS)

## test-verbose: tests con salida detallada
test-verbose:
	@echo "==> test (verbose)"
	go test -v -count=1 -timeout 60s $(PKGS)

## test-race: tests con detector de data races
test-race:
	@echo "==> test (race)"
	go test -race -count=1 -timeout 60s $(PKGS)

## test-cover: cobertura de tests → cover.html
test-cover:
	@echo "==> test (coverage)"
	go test -count=1 -timeout 60s -coverprofile=cover.out $(PKGS)
	go tool cover -html=cover.out -o cover.html
	@echo "    Reporte → cover.html"

# ── calidad ───────────────────────────────────────────────────────────────────

## vet: análisis estático estándar de Go
vet:
	@echo "==> vet"
	go vet $(PKGS)

## fmt: formatea el código fuente con gofmt
fmt:
	@echo "==> fmt"
	gofmt -l -w .

## fmt-check: verifica formato sin modificar archivos (útil en CI)
fmt-check:
	@echo "==> fmt check"
	@DIFF=$$(gofmt -l .); \
	if [ -n "$$DIFF" ]; then \
		echo "Archivos sin formatear:"; echo "$$DIFF"; exit 1; \
	fi
	@echo "    OK"

## lint: golangci-lint (instalar: go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest)
lint:
	@echo "==> lint"
	@command -v golangci-lint >/dev/null 2>&1 || \
		{ echo "  SKIP: golangci-lint no instalado."; exit 0; }
	golangci-lint run ./...

## staticcheck: análisis avanzado (instalar: go install honnef.co/go/tools/cmd/staticcheck@latest)
staticcheck:
	@echo "==> staticcheck"
	@command -v staticcheck >/dev/null 2>&1 || \
		{ echo "  SKIP: staticcheck no instalado."; exit 0; }
	staticcheck $(PKGS)

## check: suite completa — fmt-check + vet + test
check: fmt-check vet test

# ── dependencias ──────────────────────────────────────────────────────────────

## tidy: limpia y sincroniza go.mod / go.sum
tidy:
	@echo "==> go mod tidy"
	go mod tidy

## deps: descarga dependencias al cache local
deps:
	@echo "==> go mod download"
	go mod download

## deps-list: muestra las dependencias directas
deps-list:
	@echo "==> dependencias directas"
	go list -m -f '{{if not .Indirect}}{{.}}{{end}}' all

# ── limpieza ──────────────────────────────────────────────────────────────────

## clean: elimina binarios, cobertura, dist del dashboard y el paquete GIO
clean:
	@echo "==> clean"
	@rm -rf $(BUILD_DIR) cover.out cover.html $(DASHBOARD_DIST) $(PACKAGE_DIR) roc-monitor-ui.tar.gz
	@echo "    OK"

# ── ayuda ─────────────────────────────────────────────────────────────────────

## help: lista todos los targets disponibles
help:
	@echo ""
	@echo "  $(MODULE) — $(BINARY)"
	@echo "  Uso: make <target>"
	@echo ""
	@grep -E '^## ' $(MAKEFILE_LIST) | \
		sed 's/## //' | \
		awk -F: '{printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'
	@echo ""
	@echo "  Variables:"
	@echo "    SQLITE_DB=./roc.db                ruta a la base SQLite"
	@echo "    API_PORT=8080                     puerto del servidor"
	@echo "    GIO_API_BASE=https://gio.epm.com.co  URL horneada en el build del frontend GIO"
	@echo "    BASE_PATH=/ui/roc/                subpath del build nginx (make *-nginx)"
	@echo "    GOOS / GOARCH                     SO/arquitectura DESTINO (default: los de esta máquina)"
	@echo ""
	@echo "  ── Dashboard, backend como fuente de datos (dev / sin acceso a GIO) ──"
	@echo "  Un comando:    make build-all"
	@echo "  Desarrollo:    terminal 1: make serve"
	@echo "                 terminal 2: make dashboard-dev"
	@echo "  Puerto custom: make serve API_PORT=3000"
	@echo ""
	@echo "  ── Dashboard bajo nginx en gio.epm.com.co/ui/roc/ (PRODUCCIÓN — recomendado) ──"
	@echo "  Mismo origen que /dataservice/ → sin CORS, sin proxy propio, roc-valores no participa:"
	@echo "    make package-nginx        # → roc-monitor-ui.tar.gz, ver deploy/nginx-roc-monitor.conf"
	@echo ""
	@echo "  ── Dashboard, GIO como fuente de datos vía este backend (equipo con acceso a GIO) ──"
	@echo "  Modo directo (navegador → GIO, requiere que GIO mande CORS para el origen):"
	@echo "    make package-gio          # backend + frontend + empaqueta en $(PACKAGE_DIR)/"
	@echo "    make serve-static          # probar local"
	@echo "  Modo proxy TEMPORAL (mientras GIO no manda CORS — ver CLAUDE.md):"
	@echo "    make package-gio-proxy     # backend + frontend + empaqueta en $(PACKAGE_DIR)/"
	@echo "    make serve-static-proxy    # probar local"
	@echo ""
	@echo "  ── Cross-compile (el equipo destino NO es el mismo donde compilas) ──"
	@echo "  Sin CGO en todo el repo → cross-compilar es directo, sin toolchain C del destino:"
	@echo "    make package-gio GOOS=linux GOARCH=amd64      # servidor Linux x86_64"
	@echo "    make package-gio GOOS=linux GOARCH=arm64      # servidor Linux ARM64"
	@echo "    make package-gio GOOS=windows GOARCH=amd64    # Windows x86_64 (genera .exe)"
	@echo "  Verifica el destino con 'uname -sm' (Linux/macOS) antes de elegir GOOS/GOARCH —"
	@echo "  \"Exec format error\" al ejecutar el binario es justo este mismatch."
	@echo ""
	@echo "  CLI directo:"
	@echo "    ./bin/roc-valores --sqlite ./roc-valores.db serve :3000"
	@echo "    ./bin/roc-valores --static ./web-dashboard/dist serve :8080"
	@echo ""
