package main

import (
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ═══════════════════════════════════════
//  STATS
// ═══════════════════════════════════════

func handleAdminStats(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()

	var totalUsers, activeUsers, bannedUsers, activeSessions, splitGroups int
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&totalUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role IN ('user','admin')`).Scan(&activeUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'banned'`).Scan(&bannedUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE expires_at > ?`, time.Now().Unix()).Scan(&activeSessions)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM split_groups`).Scan(&splitGroups)

	gameRooms := adminHub.roomCount()
	maintenanceMu.RLock()
	maintenance := maintenanceMode
	maintenanceMu.RUnlock()

	jsonOK(w, map[string]any{
		"totalUsers":     totalUsers,
		"activeUsers":    activeUsers,
		"bannedUsers":    bannedUsers,
		"activeSessions": activeSessions,
		"splitGroups":    splitGroups,
		"gameRooms":      gameRooms,
		"maintenance":    maintenance,
		"uptimeSeconds":  int(time.Since(startTime).Seconds()),
	})
}

// ═══════════════════════════════════════
//  USERS
// ═══════════════════════════════════════

type adminUserRow struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	Role        string `json:"role"`
	CreatedAt   int64  `json:"createdAt"`
}

func handleAdminUsers(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	search := r.URL.Query().Get("search")

	var (
		dbRows *sql.Rows
		err    error
	)
	if search != "" {
		like := "%" + search + "%"
		dbRows, err = store.db.QueryContext(ctx,
			`SELECT id, email, display_name, role, created_at FROM users WHERE email LIKE ? OR display_name LIKE ? ORDER BY created_at DESC`,
			like, like)
	} else {
		dbRows, err = store.db.QueryContext(ctx,
			`SELECT id, email, display_name, role, created_at FROM users ORDER BY created_at DESC`)
	}
	if err != nil {
		log.Printf("admin users: %v", err)
		jsonErr(w, "could not load users", http.StatusInternalServerError)
		return
	}
	defer dbRows.Close()

	out := []adminUserRow{}
	for dbRows.Next() {
		var u adminUserRow
		if err := dbRows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Role, &u.CreatedAt); err == nil {
			out = append(out, u)
		}
	}
	if err := dbRows.Err(); err != nil {
		log.Printf("admin users rows: %v", err)
	}
	jsonOK(w, out)
}

func handleAdminDeleteUser(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		jsonErr(w, "userId required", http.StatusBadRequest)
		return
	}
	if req.UserID == actor.ID {
		jsonErr(w, "cannot delete yourself", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	var targetRole string
	if err := store.db.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, req.UserID).Scan(&targetRole); err != nil {
		jsonErr(w, "user not found", http.StatusNotFound)
		return
	}
	if targetRole == "admin" {
		jsonErr(w, "cannot delete another admin", http.StatusBadRequest)
		return
	}
	store.deleteSessionsForUser(ctx, req.UserID)
	for _, q := range []string{
		`DELETE FROM user_data WHERE user_id = ?`,
		`DELETE FROM split_memberships WHERE user_id = ?`,
		`DELETE FROM users WHERE id = ?`,
	} {
		if _, err := store.db.ExecContext(ctx, q, req.UserID); err != nil {
			log.Printf("admin delete user: %v", err)
			jsonErr(w, "could not delete user", http.StatusInternalServerError)
			return
		}
	}
	store.auditLog(ctx, actor.ID, "delete_user", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminBanUser(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		jsonErr(w, "userId required", http.StatusBadRequest)
		return
	}
	if req.UserID == actor.ID {
		jsonErr(w, "cannot ban yourself", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	var targetRole string
	if err := store.db.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, req.UserID).Scan(&targetRole); err != nil {
		jsonErr(w, "user not found", http.StatusNotFound)
		return
	}
	if targetRole == "admin" {
		jsonErr(w, "cannot ban another admin", http.StatusBadRequest)
		return
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET role = 'banned' WHERE id = ?`, req.UserID); err != nil {
		log.Printf("admin ban: %v", err)
		jsonErr(w, "could not ban user", http.StatusInternalServerError)
		return
	}
	store.deleteSessionsForUser(ctx, req.UserID)
	store.auditLog(ctx, actor.ID, "ban_user", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminUnbanUser(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		jsonErr(w, "userId required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET role = 'user' WHERE id = ? AND role = 'banned'`, req.UserID); err != nil {
		log.Printf("admin unban: %v", err)
		jsonErr(w, "could not unban user", http.StatusInternalServerError)
		return
	}
	store.auditLog(ctx, actor.ID, "unban_user", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminResetPassword(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID      string `json:"userId"`
		NewPassword string `json:"newPassword"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" || len(req.NewPassword) < minPasswordLen || len(req.NewPassword) > maxPasswordLen {
		jsonErr(w, fmt.Sprintf("userId and newPassword (%d-%d characters) required", minPasswordLen, maxPasswordLen), http.StatusBadRequest)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcryptCost)
	if err != nil {
		jsonErr(w, "could not hash password", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, string(hash), req.UserID); err != nil {
		log.Printf("admin reset password: %v", err)
		jsonErr(w, "could not reset password", http.StatusInternalServerError)
		return
	}
	if req.UserID != actor.ID {
		store.deleteSessionsForUser(ctx, req.UserID)
	}
	store.auditLog(ctx, actor.ID, "reset_password", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminExpireSessions(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		jsonErr(w, "userId required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	store.deleteSessionsForUser(ctx, req.UserID)
	store.auditLog(ctx, actor.ID, "expire_sessions", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

// ═══════════════════════════════════════
//  SPLIT GROUPS
// ═══════════════════════════════════════

func handleAdminGroups(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	dbRows, err := store.db.QueryContext(ctx,
		`SELECT g.code, g.updated_at, COUNT(DISTINCT m.user_id) as member_count
		 FROM split_groups g
		 LEFT JOIN split_memberships m ON m.code = g.code AND m.hidden = 0
		 GROUP BY g.code
		 ORDER BY g.updated_at DESC`)
	if err != nil {
		log.Printf("admin groups: %v", err)
		jsonErr(w, "could not load groups", http.StatusInternalServerError)
		return
	}
	defer dbRows.Close()
	type groupRow struct {
		Code        string `json:"code"`
		MemberCount int    `json:"memberCount"`
		UpdatedAt   int64  `json:"updatedAt"`
	}
	out := []groupRow{}
	for dbRows.Next() {
		var g groupRow
		if err := dbRows.Scan(&g.Code, &g.UpdatedAt, &g.MemberCount); err == nil {
			out = append(out, g)
		}
	}
	if err := dbRows.Err(); err != nil {
		log.Printf("admin groups rows: %v", err)
	}
	jsonOK(w, out)
}

func handleAdminGroup(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		jsonErr(w, "code required", http.StatusBadRequest)
		return
	}
	room, err := getSplitRoom(r.Context(), code)
	if err != nil {
		jsonErr(w, "group not found", http.StatusNotFound)
		return
	}
	room.mu.Lock()
	defer room.mu.Unlock()
	jsonOK(w, room.group)
}

// ═══════════════════════════════════════
//  BROADCAST
// ═══════════════════════════════════════

func handleAdminBroadcast(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Message       string `json:"message"`
		ExpiryMinutes int    `json:"expiryMinutes"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	expiry := req.ExpiryMinutes
	if expiry <= 0 {
		expiry = 60
	}
	broadcastMu.Lock()
	broadcastMsg = req.Message
	broadcastExpiry = time.Now().Add(time.Duration(expiry) * time.Minute)
	broadcastMu.Unlock()
	store.auditLog(r.Context(), actor.ID, "broadcast", "", req.Message)
	jsonOK(w, map[string]bool{"ok": true})
}

// ═══════════════════════════════════════
//  MAINTENANCE
// ═══════════════════════════════════════

func handleAdminMaintenance(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	maintenanceMu.Lock()
	maintenanceMode = req.Enabled
	maintenanceMu.Unlock()
	detail := "disabled"
	if req.Enabled {
		detail = "enabled"
	}
	store.auditLog(r.Context(), actor.ID, "maintenance", "", detail)
	jsonOK(w, map[string]bool{"ok": true})
}

// ═══════════════════════════════════════
//  AUDIT LOG
// ═══════════════════════════════════════

func handleAdminAuditLog(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	dbRows, err := store.db.QueryContext(ctx,
		`SELECT id, actor_id, action, COALESCE(target_id,''), COALESCE(detail,''), created_at
		 FROM admin_audit_log ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		log.Printf("admin audit log: %v", err)
		jsonErr(w, "could not load audit log", http.StatusInternalServerError)
		return
	}
	defer dbRows.Close()
	type logEntry struct {
		ID        string `json:"id"`
		ActorID   string `json:"actorId"`
		Action    string `json:"action"`
		TargetID  string `json:"targetId"`
		Detail    string `json:"detail"`
		CreatedAt int64  `json:"createdAt"`
	}
	out := []logEntry{}
	for dbRows.Next() {
		var e logEntry
		if err := dbRows.Scan(&e.ID, &e.ActorID, &e.Action, &e.TargetID, &e.Detail, &e.CreatedAt); err == nil {
			out = append(out, e)
		}
	}
	if err := dbRows.Err(); err != nil {
		log.Printf("admin audit log rows: %v", err)
	}
	jsonOK(w, out)
}

// ═══════════════════════════════════════
//  IMPERSONATE
// ═══════════════════════════════════════

func handleAdminImpersonate(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		jsonErr(w, "userId required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	target := &User{}
	err := store.db.QueryRowContext(ctx,
		`SELECT id, email, display_name, password_hash, created_at, role FROM users WHERE id = ?`, req.UserID).
		Scan(&target.ID, &target.Email, &target.DisplayName, &target.PasswordHash, &target.CreatedAt, &target.Role)
	if err != nil {
		jsonErr(w, "user not found", http.StatusNotFound)
		return
	}
	token, err := store.CreateSession(ctx, target)
	if err != nil {
		log.Printf("admin impersonate: %v", err)
		jsonErr(w, "could not create session", http.StatusInternalServerError)
		return
	}
	setSessionCookie(w, r, token)
	store.auditLog(ctx, actor.ID, "impersonate", target.ID, target.Email)
	jsonOK(w, target.public())
}

