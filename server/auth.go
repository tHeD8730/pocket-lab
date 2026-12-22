package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/tursodatabase/libsql-client-go/libsql"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

const (
	defaultLoginDays = 30
	maxLoginDays     = 365
	sessionCookie    = "se_session"
	maxBodyBytes     = 2 << 20
	minPasswordLen   = 8
	maxPasswordLen   = 72 // bcrypt limit
	maxDisplayName   = 40
	bcryptCost       = 12
)

type User struct {
	ID           string
	Email        string
	DisplayName  string
	PasswordHash string
	CreatedAt    int64
	Role         string
}

type UserPublic struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
}

func (u *User) public() UserPublic {
	return UserPublic{ID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: u.Role}
}

type cachedSession struct {
	user      *User
	expiresAt int64
}

type AuthStore struct {
	db        *sql.DB
	mu        sync.RWMutex
	sessions  map[string]cachedSession
	dummyHash []byte
	// primaryAdmin is the ADMIN_EMAIL account: always an admin, and off limits to other admins.
	primaryAdmin string
	loginDays    atomic.Int64 // how long a login lasts; set from the admin panel
	loginDaysMu  sync.Mutex   // serializes changes to loginDays

	// Both off by default: anyone can sign up and start right away.
	signupsClosed  atomic.Bool
	approveSignups atomic.Bool // new accounts wait as role "pending" until an admin approves them
}

var store *AuthStore

func newAuthStore(dataDir string) (*AuthStore, error) {
	dbURL := os.Getenv("TURSO_DB_URL")
	dbToken := os.Getenv("TURSO_AUTH_TOKEN")

	var dsn, driver string
	if dbURL != "" && dbToken != "" {
		dsn = dbURL + "?authToken=" + dbToken
		driver = "libsql"
		log.Printf("Database: Turso (%s)", dbURL)
	} else {
		if err := os.MkdirAll(dataDir, 0700); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
		path := filepath.Join(dataDir, "pocketlab.db")
		dsn = path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
		driver = "sqlite"
		log.Printf("Database: local SQLite (%s) — set TURSO_DB_URL/TURSO_AUTH_TOKEN for persistent hosting", path)
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if driver == "sqlite" {
		db.SetMaxOpenConns(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}

	dummy, _ := bcrypt.GenerateFromPassword([]byte("pocketlab-dummy-password"), bcryptCost)
	s := &AuthStore{db: db, sessions: make(map[string]cachedSession), dummyHash: dummy}
	if err := s.migrate(ctx); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := s.loadSettings(ctx); err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	adminEmail := os.Getenv("ADMIN_EMAIL")
	if adminEmail == "" {
		adminEmail = "admin@pocketlab.com"
	}
	s.primaryAdmin = strings.ToLower(strings.TrimSpace(adminEmail))
	if err := s.promoteAdmin(ctx, s.primaryAdmin); err != nil {
		log.Printf("promote admin: %v", err)
	}
	s.purgeExpiredSessions()
	go func() {
		for range time.Tick(6 * time.Hour) {
			s.purgeExpiredSessions()
		}
	}()
	return s, nil
}

func (s *AuthStore) Close() error { return s.db.Close() }

func (s *AuthStore) migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id            TEXT PRIMARY KEY,
			email         TEXT UNIQUE NOT NULL,
			display_name  TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			created_at    INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token      TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id)`,
		`CREATE TABLE IF NOT EXISTS user_data (
			user_id TEXT NOT NULL,
			key     TEXT NOT NULL,
			value   TEXT NOT NULL,
			PRIMARY KEY (user_id, key)
		)`,
		`CREATE TABLE IF NOT EXISTS split_groups (
			code       TEXT PRIMARY KEY,
			data       TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS split_memberships (
			user_id   TEXT NOT NULL,
			code      TEXT NOT NULL,
			member_id TEXT NOT NULL,
			hidden    INTEGER NOT NULL DEFAULT 0,
			joined_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_split_memberships_code ON split_memberships(code)`,
		`CREATE TABLE IF NOT EXISTS admin_audit_log (
			id         TEXT PRIMARY KEY,
			actor_id   TEXT NOT NULL,
			action     TEXT NOT NULL,
			target_id  TEXT,
			detail     TEXT,
			created_at INTEGER NOT NULL
		)`,
		// user_ids is a JSON array of recipients, or '' when the message is for everyone.
		`CREATE TABLE IF NOT EXISTS broadcasts (
			id         TEXT PRIMARY KEY,
			message    TEXT NOT NULL,
			user_ids   TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS app_settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// ALTER TABLE is idempotent via error check — SQLite has no IF NOT EXISTS for columns.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'user'`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return nil
}

func (s *AuthStore) loadSettings(ctx context.Context) error {
	s.loginDays.Store(defaultLoginDays)
	s.signupsClosed.Store(false)
	s.approveSignups.Store(false)
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM app_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		switch k {
		case "login_days":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 1 && n <= maxLoginDays {
				s.loginDays.Store(n)
			}
		case "signups_closed":
			s.signupsClosed.Store(v == "true")
		case "approve_signups":
			s.approveSignups.Store(v == "true")
		}
	}
	return rows.Err()
}

// setFlag saves an on/off setting and then applies it.
func (s *AuthStore) setFlag(ctx context.Context, key string, flag *atomic.Bool, on bool) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO app_settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, strconv.FormatBool(on)); err != nil {
		return err
	}
	flag.Store(on)
	return nil
}

// setLoginDays changes how long a login lasts. Existing sessions move by the same amount, so the
// new limit counts from when each person logged in.
func (s *AuthStore) setLoginDays(ctx context.Context, days int64) error {
	s.loginDaysMu.Lock()
	defer s.loginDaysMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at = expires_at + ?`, (days-s.loginDays.Load())*86400); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO app_settings (key, value) VALUES ('login_days', ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatInt(days, 10)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.loginDays.Store(days)
	s.mu.Lock()
	clear(s.sessions) // reload expiry times from the DB
	s.mu.Unlock()
	return nil
}

func (s *AuthStore) loginTTL() time.Duration {
	return time.Duration(s.loginDays.Load()) * 24 * time.Hour
}

func (s *AuthStore) promoteAdmin(ctx context.Context, email string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET role = 'admin' WHERE email = ? AND role != 'admin'`, email)
	return err
}

func (s *AuthStore) auditLog(ctx context.Context, actorID, action, targetID, detail string) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_audit_log (id, actor_id, action, target_id, detail, created_at) VALUES (?,?,?,?,?,?)`,
		genHexID(8), actorID, action, targetID, detail, time.Now().Unix())
	if err != nil {
		log.Printf("audit log: %v", err)
	}
}

func (s *AuthStore) deleteSessionsForUser(ctx context.Context, userID string) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		log.Printf("delete sessions for user: %v", err)
	}
	s.forgetCachedSessions(userID)
	closeSplitConns(userID)
}

// forgetCachedSessions makes the user's next request reload their account (e.g. a new role) from the DB.
func (s *AuthStore) forgetCachedSessions(userID string) {
	s.mu.Lock()
	for tok, cs := range s.sessions {
		if cs.user.ID == userID {
			delete(s.sessions, tok)
		}
	}
	s.mu.Unlock()
}

func (s *AuthStore) purgeExpiredSessions() {
	now := time.Now().Unix()
	if _, err := s.db.ExecContext(context.Background(), `DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		log.Printf("purge sessions: %v", err)
	}
	s.mu.Lock()
	for tok, cs := range s.sessions {
		if cs.expiresAt <= now {
			delete(s.sessions, tok)
		}
	}
	s.mu.Unlock()
}

func (s *AuthStore) Register(ctx context.Context, email, displayName, password string) (*User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	displayName = strings.Join(strings.Fields(displayName), " ")

	switch {
	case !isValidEmail(email):
		return nil, errors.New("invalid email address")
	case len([]rune(displayName)) < 2:
		return nil, errors.New("display name must be at least 2 characters")
	case len([]rune(displayName)) > maxDisplayName:
		return nil, fmt.Errorf("display name must be at most %d characters", maxDisplayName)
	case len(password) < minPasswordLen:
		return nil, fmt.Errorf("password must be at least %d characters", minPasswordLen)
	case len(password) > maxPasswordLen:
		return nil, fmt.Errorf("password must be at most %d characters", maxPasswordLen)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return nil, errors.New("could not hash password")
	}

	u := &User{
		ID:           genHexID(12),
		Email:        email,
		DisplayName:  displayName,
		PasswordHash: string(hash),
		CreatedAt:    time.Now().Unix(),
		Role:         "user",
	}
	if s.approveSignups.Load() {
		u.Role = "pending"
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO users (id, email, display_name, password_hash, created_at, role) VALUES (?,?,?,?,?,?)`,
		u.ID, u.Email, u.DisplayName, u.PasswordHash, u.CreatedAt, u.Role)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, errors.New("an account with this email already exists")
		}
		log.Printf("register: %v", err)
		return nil, errors.New("could not create account")
	}
	return u, nil
}

func (s *AuthStore) Login(ctx context.Context, email, password string) (*User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	invalid := errors.New("invalid email or password")
	if len(password) > maxPasswordLen {
		return nil, invalid
	}

	u := &User{}
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, display_name, password_hash, created_at, role FROM users WHERE email = ?`, email).
		Scan(&u.ID, &u.Email, &u.DisplayName, &u.PasswordHash, &u.CreatedAt, &u.Role)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("login lookup: %v", err)
		}
		// Burn the same time as a real check so response timing doesn't reveal which emails exist.
		bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return nil, invalid
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
		return nil, invalid
	}
	if u.Role == "banned" {
		return nil, errors.New("your account has been suspended")
	}
	if u.Role == "pending" {
		return nil, errors.New("your account is waiting for an admin to approve it")
	}
	return u, nil
}

func (s *AuthStore) CreateSession(ctx context.Context, u *User) (string, error) {
	token := genHexID(32)
	exp := time.Now().Add(s.loginTTL()).Unix()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (token, user_id, expires_at) VALUES (?,?,?)`, token, u.ID, exp); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.sessions[token] = cachedSession{user: u, expiresAt: exp}
	s.mu.Unlock()
	return token, nil
}

func (s *AuthStore) GetSession(ctx context.Context, token string) *User {
	if token == "" {
		return nil
	}
	now := time.Now().Unix()
	s.mu.RLock()
	cs, ok := s.sessions[token]
	s.mu.RUnlock()
	if ok {
		if cs.expiresAt > now {
			return cs.user
		}
		s.mu.Lock()
		delete(s.sessions, token)
		s.mu.Unlock()
		return nil
	}

	u := &User{}
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.email, u.display_name, u.password_hash, u.created_at, u.role, s.expires_at
		 FROM sessions s JOIN users u ON s.user_id = u.id
		 WHERE s.token = ? AND s.expires_at > ?`, token, now).
		Scan(&u.ID, &u.Email, &u.DisplayName, &u.PasswordHash, &u.CreatedAt, &u.Role, &exp)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	s.sessions[token] = cachedSession{user: u, expiresAt: exp}
	s.mu.Unlock()
	return u
}

func (s *AuthStore) DeleteSession(ctx context.Context, token string) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token); err != nil {
		log.Printf("delete session: %v", err)
	}
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
}

func (s *AuthStore) GetUserData(ctx context.Context, userID, key string) ([]byte, error) {
	var val string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM user_data WHERE user_id = ? AND key = ?`, userID, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return []byte(val), err
}

func (s *AuthStore) SetUserData(ctx context.Context, userID, key string, value []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_data (user_id, key, value) VALUES (?,?,?)
		 ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value`,
		userID, key, string(value))
	return err
}

// ═══════════════════════════════════════
//  RATE LIMITING
// ═══════════════════════════════════════

type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string][]time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, hits: make(map[string][]time.Time)}
}

func (rl *rateLimiter) allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-rl.window)
	recent := rl.hits[key][:0]
	for _, t := range rl.hits[key] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= rl.limit {
		rl.hits[key] = recent
		return false
	}
	rl.hits[key] = append(recent, now)
	if len(rl.hits) > 10000 {
		for k, v := range rl.hits {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(rl.hits, k)
			}
		}
	}
	return true
}

var authLimiter = newRateLimiter(20, 10*time.Minute)

func clientIP(r *http.Request) string {
	// Render and most PaaS proxies put the real client first in X-Forwarded-For.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ═══════════════════════════════════════
//  MIDDLEWARE
// ═══════════════════════════════════════

func sessionFromReq(r *http.Request) *User {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	return store.GetSession(r.Context(), cookie.Value)
}

func requireAuth(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := sessionFromReq(r)
		if u == nil {
			jsonErr(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r, u)
	}
}

func requireAdmin(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := sessionFromReq(r)
		if u == nil {
			jsonErr(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if u.Role != "admin" {
			jsonErr(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r, u)
	}
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	maxAge := int(store.loginTTL().Seconds())
	if token == "" {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		jsonErr(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}

// ═══════════════════════════════════════
//  HTTP HANDLERS
// ═══════════════════════════════════════

func handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !authLimiter.allow(clientIP(r)) {
		jsonErr(w, "too many attempts, try again in a few minutes", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email       string `json:"email"`
		DisplayName string `json:"displayName"`
		Password    string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if store.signupsClosed.Load() {
		jsonErr(w, "new sign-ups are turned off", http.StatusForbidden)
		return
	}
	u, err := store.Register(r.Context(), req.Email, req.DisplayName, req.Password)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if u.Role == "pending" {
		jsonOK(w, map[string]bool{"pending": true})
		return
	}
	startSession(w, r, u)
}

// handleSignupInfo tells the login page whether to offer account creation.
func handleSignupInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, map[string]bool{"open": !store.signupsClosed.Load(), "autoApprove": !store.approveSignups.Load()})
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !authLimiter.allow(clientIP(r)) {
		jsonErr(w, "too many attempts, try again in a few minutes", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	u, err := store.Login(r.Context(), req.Email, req.Password)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusUnauthorized)
		return
	}
	startSession(w, r, u)
}

func startSession(w http.ResponseWriter, r *http.Request, u *User) {
	token, err := store.CreateSession(r.Context(), u)
	if err != nil {
		log.Printf("create session: %v", err)
		jsonErr(w, "could not sign in, please try again", http.StatusInternalServerError)
		return
	}
	setSessionCookie(w, r, token)
	jsonOK(w, u.public())
}

func handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		store.DeleteSession(r.Context(), cookie.Value)
	}
	setSessionCookie(w, r, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleMe(w http.ResponseWriter, r *http.Request) {
	u := sessionFromReq(r)
	if u == nil {
		jsonErr(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	jsonOK(w, u.public())
}

// ═══════════════════════════════════════
//  SPENDLY DATA API
// ═══════════════════════════════════════

var spendlyKeys = map[string]bool{
	"expenses": true, "income": true, "budgets": true, "currency": true, "recurring": true,
}

func handleSpendlyData(w http.ResponseWriter, r *http.Request, u *User) {
	name := strings.TrimPrefix(r.URL.Path, "/api/spendly/")
	if !spendlyKeys[name] {
		jsonErr(w, "unknown key", http.StatusNotFound)
		return
	}
	key := "spendly_" + name

	switch r.Method {
	case http.MethodGet:
		data, err := store.GetUserData(r.Context(), u.ID, key)
		if err != nil {
			log.Printf("get user data: %v", err)
			jsonErr(w, "could not load data", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if data == nil {
			w.Write([]byte("null"))
			return
		}
		w.Write(data)
	case http.MethodPut, http.MethodPost:
		var raw json.RawMessage
		if !decodeJSON(w, r, &raw) {
			return
		}
		if err := store.SetUserData(r.Context(), u.ID, key, raw); err != nil {
			log.Printf("set user data: %v", err)
			jsonErr(w, "could not save", http.StatusInternalServerError)
			return
		}
		jsonOK(w, map[string]bool{"ok": true})
	default:
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ═══════════════════════════════════════
//  HELPERS
// ═══════════════════════════════════════

func genHexID(nBytes int) string {
	b := make([]byte, nBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var emailRe = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)

func isValidEmail(e string) bool { return len(e) <= 254 && emailRe.MatchString(e) }

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
