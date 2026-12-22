package main

import (
	"bufio"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

var startTime = time.Now()
var adminHub *Hub

var maintenanceMu sync.RWMutex
var maintenanceMode bool

func selfPing(ctx context.Context, url string) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			resp, err := http.Get(url)
			if err != nil {
				log.Printf("self-ping failed: %v", err)
				continue
			}
			resp.Body.Close()
		}
	}
}

// resolveDir finds a project directory whether run via `go run` from server/ or as a binary from the project root.
func resolveDir(envVar, name string) string {
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	_, srcFile, _, _ := runtime.Caller(0)
	candidate := filepath.Join(filepath.Dir(srcFile), "..", name)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return "./" + name
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, rw.status, time.Since(start))
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}

// Hijack is required for WebSocket upgrades, which type-assert http.Hijacker on the writer.
func (rw *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	rw.status = http.StatusSwitchingProtocols
	return http.NewResponseController(rw.ResponseWriter).Hijack()
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		if r.Header.Get("X-Forwarded-Proto") == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			// Pages change on every deploy; always revalidate so users don't run stale JS against a new API.
			h.Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	frontendDir := resolveDir("FRONTEND_DIR", "frontend")
	dataDir := resolveDir("DATA_DIR", "data")

	var err error
	store, err = newAuthStore(dataDir)
	if err != nil {
		log.Fatalf("auth store: %v", err)
	}
	defer store.Close()

	hub := newHub()
	adminHub = hub
	go hub.run()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("Config: PORT=%s FRONTEND_DIR=%s DATA_DIR=%s TURSO=%v APP_URL=%s",
		port, frontendDir, dataDir,
		os.Getenv("TURSO_DB_URL") != "",
		os.Getenv("APP_URL"),
	)
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newRouter(hub, frontendDir),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if appURL := os.Getenv("APP_URL"); appURL != "" {
		go selfPing(ctx, strings.TrimRight(appURL, "/")+"/health")
	}

	go func() {
		log.Printf("PocketLab listening on :%s (frontend: %s)", port, frontendDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down…")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
}

func maintenanceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		maintenanceMu.RLock()
		on := maintenanceMode
		maintenanceMu.RUnlock()
		if on {
			// A signed-out admin must still be able to log in and turn maintenance off.
			switch p := r.URL.Path; {
			case strings.HasPrefix(p, "/admin/"), p == "/health", p == "/login.html", p == "/auth/login", p == "/auth/logout":
				next.ServeHTTP(w, r)
				return
			}
			u := sessionFromReq(r)
			if u == nil || u.Role != "admin" {
				jsonErr(w, "maintenance", http.StatusServiceUnavailable)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func newRouter(hub *Hub, frontendDir string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(frontendDir)))

	mux.HandleFunc("/auth/register", handleRegister)
	mux.HandleFunc("/auth/signup", handleSignupInfo)
	mux.HandleFunc("/auth/login", handleLogin)
	mux.HandleFunc("/auth/logout", handleLogout)
	mux.HandleFunc("/auth/me", handleMe)

	mux.HandleFunc("/api/spendly/", requireAuth(handleSpendlyData))

	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) { serveWS(hub, w, r) })

	mux.HandleFunc("/split/create", requireAuth(handleSplitCreate))
	mux.HandleFunc("/split/ws", handleSplitWS)
	mux.HandleFunc("/api/split/groups", requireAuth(handleSplitGroups))
	mux.HandleFunc("/api/split/leave", requireAuth(handleSplitLeave))
	mux.HandleFunc("/api/split/member", requireAuth(handleSplitAddMember))
	mux.HandleFunc("/api/split/links", requireAuth(handleSplitLinks))
	mux.HandleFunc("/api/split/expense", requireAuth(handleSplitAddLinked))
	mux.HandleFunc("/api/split/expense/settle", requireAuth(handleSplitSettleLinked))

	mux.HandleFunc("/api/broadcasts", requireAuth(handleBroadcasts))

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, map[string]string{"status": "ok", "time": time.Now().Format(time.RFC3339)})
	})

	// Admin routes
	mux.HandleFunc("/admin/stats", requireAdmin(handleAdminStats))
	mux.HandleFunc("/admin/users", requireAdmin(handleAdminUsers))
	mux.HandleFunc("/admin/users/delete", requireAdmin(handleAdminDeleteUser))
	mux.HandleFunc("/admin/users/ban", requireAdmin(handleAdminBanUser))
	mux.HandleFunc("/admin/users/approve", requireAdmin(handleAdminApproveUser))
	mux.HandleFunc("/admin/users/unban", requireAdmin(handleAdminUnbanUser))
	mux.HandleFunc("/admin/users/role", requireAdmin(handleAdminSetRole))
	mux.HandleFunc("/admin/users/reset-password", requireAdmin(handleAdminResetPassword))
	mux.HandleFunc("/admin/groups", requireAdmin(handleAdminGroups))
	mux.HandleFunc("/admin/group", requireAdmin(handleAdminGroup))
	mux.HandleFunc("/admin/sessions/expire", requireAdmin(handleAdminExpireSessions))
	mux.HandleFunc("/admin/broadcast", requireAdmin(handleAdminBroadcast))
	mux.HandleFunc("/admin/broadcasts", requireAdmin(handleAdminBroadcasts))
	mux.HandleFunc("/admin/broadcast/delete", requireAdmin(handleAdminDeleteBroadcast))
	mux.HandleFunc("/admin/settings", requireAdmin(handleAdminSettings))
	mux.HandleFunc("/admin/maintenance", requireAdmin(handleAdminMaintenance))
	mux.HandleFunc("/admin/audit-log", requireAdmin(handleAdminAuditLog))
	mux.HandleFunc("/admin/impersonate", requireAdmin(handleAdminImpersonate))

	return requestLogger(maintenanceMiddleware(securityHeaders(mux)))
}
