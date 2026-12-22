package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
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

	var totalUsers, activeUsers, bannedUsers, pendingUsers, activeSessions, splitGroups int
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&totalUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role IN ('user','admin')`).Scan(&activeUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'banned'`).Scan(&bannedUsers)
	store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'pending'`).Scan(&pendingUsers)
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
		"pendingUsers":   pendingUsers,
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
	Primary     bool   `json:"primary"`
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
			`SELECT id, email, display_name, role, created_at FROM users WHERE email LIKE ? OR display_name LIKE ? ORDER BY role = 'pending' DESC, created_at DESC`,
			like, like)
	} else {
		dbRows, err = store.db.QueryContext(ctx,
			`SELECT id, email, display_name, role, created_at FROM users ORDER BY role = 'pending' DESC, created_at DESC`)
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
			u.Primary = u.Email == store.primaryAdmin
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

// guardPrimaryAdmin stops other admins from taking over the primary admin account.
// It writes the error response and returns false when the action is not allowed.
func guardPrimaryAdmin(w http.ResponseWriter, r *http.Request, actor *User, targetID string) bool {
	var email string
	if err := store.db.QueryRowContext(r.Context(), `SELECT email FROM users WHERE id = ?`, targetID).Scan(&email); err != nil {
		jsonErr(w, "user not found", http.StatusNotFound)
		return false
	}
	if email == store.primaryAdmin && actor.ID != targetID {
		jsonErr(w, "the primary admin account is protected", http.StatusForbidden)
		return false
	}
	return true
}

func handleAdminSetRole(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		UserID string `json:"userId"`
		Admin  bool   `json:"admin"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == actor.ID {
		jsonErr(w, "cannot change your own role", http.StatusBadRequest)
		return
	}
	if !guardPrimaryAdmin(w, r, actor, req.UserID) {
		return
	}
	from, to, action := "admin", "user", "remove_admin"
	if req.Admin {
		from, to, action = "user", "admin", "make_admin"
	}
	ctx := r.Context()
	res, err := store.db.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ? AND role = ?`, to, req.UserID, from)
	if err != nil {
		log.Printf("admin set role: %v", err)
		jsonErr(w, "could not change role", http.StatusInternalServerError)
		return
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		jsonErr(w, "user is not currently a"+map[bool]string{true: " regular user", false: "n admin"}[req.Admin], http.StatusConflict)
		return
	}
	store.forgetCachedSessions(req.UserID)
	store.auditLog(ctx, actor.ID, action, req.UserID, "")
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
		jsonErr(w, "cannot block yourself", http.StatusBadRequest)
		return
	}
	if !guardPrimaryAdmin(w, r, actor, req.UserID) {
		return
	}
	ctx := r.Context()
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET role = 'banned' WHERE id = ?`, req.UserID); err != nil {
		log.Printf("admin ban: %v", err)
		jsonErr(w, "could not block user", http.StatusInternalServerError)
		return
	}
	store.deleteSessionsForUser(ctx, req.UserID)
	store.auditLog(ctx, actor.ID, "ban_user", req.UserID, "")
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminApproveUser(w http.ResponseWriter, r *http.Request, actor *User) {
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
	ctx := r.Context()
	res, err := store.db.ExecContext(ctx, `UPDATE users SET role = 'user' WHERE id = ? AND role = 'pending'`, req.UserID)
	if err != nil {
		log.Printf("admin approve: %v", err)
		jsonErr(w, "could not approve user", http.StatusInternalServerError)
		return
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		jsonErr(w, "user is not waiting for approval", http.StatusConflict)
		return
	}
	store.auditLog(ctx, actor.ID, "approve_user", req.UserID, "")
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
		jsonErr(w, "could not unblock user", http.StatusInternalServerError)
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
	if !guardPrimaryAdmin(w, r, actor, req.UserID) {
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

const maxBroadcast = 500

type broadcast struct {
	ID        string   `json:"id"`
	Message   string   `json:"message"`
	UserIDs   []string `json:"userIds"` // empty = everyone
	CreatedAt int64    `json:"createdAt"`
	ExpiresAt int64    `json:"expiresAt"`
}

func activeBroadcasts(ctx context.Context) ([]broadcast, error) {
	rows, err := store.db.QueryContext(ctx,
		`SELECT id, message, user_ids, created_at, expires_at FROM broadcasts WHERE expires_at > ? ORDER BY created_at DESC`,
		time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []broadcast{}
	for rows.Next() {
		var b broadcast
		var ids string
		if err := rows.Scan(&b.ID, &b.Message, &ids, &b.CreatedAt, &b.ExpiresAt); err != nil {
			return nil, err
		}
		if ids != "" {
			// Fail rather than skip: a targeted message must never be mistaken for one to everyone.
			if err := json.Unmarshal([]byte(ids), &b.UserIDs); err != nil {
				return nil, err
			}
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// handleBroadcasts returns the active messages addressed to the signed-in user.
func handleBroadcasts(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	all, err := activeBroadcasts(r.Context())
	if err != nil {
		log.Printf("broadcasts: %v", err)
		jsonErr(w, "could not load messages", http.StatusInternalServerError)
		return
	}
	out := []string{}
	for _, b := range all {
		if len(b.UserIDs) == 0 || slices.Contains(b.UserIDs, u.ID) {
			out = append(out, b.Message)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, out)
}

func handleAdminBroadcasts(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	out, err := activeBroadcasts(r.Context())
	if err != nil {
		log.Printf("admin broadcasts: %v", err)
		jsonErr(w, "could not load broadcasts", http.StatusInternalServerError)
		return
	}
	jsonOK(w, out)
}

func handleAdminBroadcast(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Message       string   `json:"message"`
		ExpiryMinutes int      `json:"expiryMinutes"`
		Audience      string   `json:"audience"` // all | selected
		UserIDs       []string `json:"userIds"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" || len([]rune(msg)) > maxBroadcast {
		jsonErr(w, fmt.Sprintf("message must be 1-%d characters", maxBroadcast), http.StatusBadRequest)
		return
	}
	ids, to := "", "everyone"
	switch req.Audience {
	case "all":
	case "selected":
		if len(req.UserIDs) == 0 {
			jsonErr(w, "select at least one user", http.StatusBadRequest)
			return
		}
		data, _ := json.Marshal(req.UserIDs)
		ids, to = string(data), fmt.Sprintf("%d selected user(s)", len(req.UserIDs))
	default:
		jsonErr(w, "audience must be all or selected", http.StatusBadRequest)
		return
	}
	expiry := req.ExpiryMinutes
	if expiry <= 0 {
		expiry = 60
	}
	ctx := r.Context()
	now := time.Now()
	if _, err := store.db.ExecContext(ctx, `DELETE FROM broadcasts WHERE expires_at <= ?`, now.Unix()); err != nil {
		log.Printf("purge broadcasts: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO broadcasts (id, message, user_ids, created_at, expires_at) VALUES (?,?,?,?,?)`,
		genHexID(8), msg, ids, now.Unix(), now.Add(time.Duration(expiry)*time.Minute).Unix()); err != nil {
		log.Printf("admin broadcast: %v", err)
		jsonErr(w, "could not send broadcast", http.StatusInternalServerError)
		return
	}
	store.auditLog(ctx, actor.ID, "broadcast", "", "to "+to+": "+msg)
	jsonOK(w, map[string]bool{"ok": true})
}

func handleAdminDeleteBroadcast(w http.ResponseWriter, r *http.Request, actor *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	if _, err := store.db.ExecContext(ctx, `DELETE FROM broadcasts WHERE id = ?`, req.ID); err != nil {
		log.Printf("admin delete broadcast: %v", err)
		jsonErr(w, "could not remove broadcast", http.StatusInternalServerError)
		return
	}
	store.auditLog(ctx, actor.ID, "remove_broadcast", req.ID, "")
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
//  SETTINGS
// ═══════════════════════════════════════

func handleAdminSettings(w http.ResponseWriter, r *http.Request, actor *User) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		// Only the settings that are present change.
		var req struct {
			LoginDays   *int64 `json:"loginDays"`
			SignupsOpen *bool  `json:"signupsOpen"`
			AutoApprove *bool  `json:"autoApprove"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if d := req.LoginDays; d != nil && (*d < 1 || *d > maxLoginDays) {
			jsonErr(w, fmt.Sprintf("login duration must be 1-%d days", maxLoginDays), http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		save := func(action, detail string, err error) bool {
			if err != nil {
				log.Printf("save setting %s: %v", action, err)
				jsonErr(w, "could not save settings", http.StatusInternalServerError)
				return false
			}
			store.auditLog(ctx, actor.ID, action, "", detail)
			return true
		}
		onOff := map[bool]string{true: "on", false: "off"}
		if d := req.LoginDays; d != nil && !save("login_duration", fmt.Sprintf("%d days", *d), store.setLoginDays(ctx, *d)) {
			return
		}
		if v := req.SignupsOpen; v != nil && !save("signups", onOff[*v], store.setFlag(ctx, "signups_closed", &store.signupsClosed, !*v)) {
			return
		}
		if v := req.AutoApprove; v != nil && !save("auto_approve", onOff[*v], store.setFlag(ctx, "approve_signups", &store.approveSignups, !*v)) {
			return
		}
	default:
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	jsonOK(w, map[string]any{
		"loginDays":   store.loginDays.Load(),
		"signupsOpen": !store.signupsClosed.Load(),
		"autoApprove": !store.approveSignups.Load(),
	})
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
	if !guardPrimaryAdmin(w, r, actor, req.UserID) {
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
	if target.Role == "pending" {
		jsonErr(w, "approve this user first", http.StatusBadRequest)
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
