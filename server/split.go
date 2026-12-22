package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"nhooyr.io/websocket"
)

const (
	maxGroupName   = 60
	maxMemberName  = 40
	maxDescription = 120
	maxComment     = 500
	maxActivity    = 500
	maxAmount      = 1e10
)

// ═══════════════════════════════════════
//  DATA TYPES
// ═══════════════════════════════════════

type SplitMember struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Pending bool   `json:"pending,omitempty"` // added by name; no account has joined as them yet
}

type SplitShare struct {
	MemberID string  `json:"memberId"`
	Amount   float64 `json:"amount"`
}

type SplitExpense struct {
	ID          string         `json:"id"`
	Description string         `json:"description"`
	Amount      float64        `json:"amount"`
	PaidBy      string         `json:"paidBy"`
	SplitType   string         `json:"splitType"`
	Shares      []SplitShare   `json:"shares"`
	Date        string         `json:"date"`
	CreatedAt   int64          `json:"createdAt"`
	Comments    []SplitComment `json:"comments"`
	TxnID       string         `json:"txnId,omitempty"` // Spendly transaction of the payer, when added from Spendly
}

type SplitComment struct {
	ID        string `json:"id"`
	MemberID  string `json:"memberId"`
	Text      string `json:"text"`
	CreatedAt int64  `json:"createdAt"`
}

type Settlement struct {
	ID        string  `json:"id"`
	FromID    string  `json:"fromId"`
	ToID      string  `json:"toId"`
	Amount    float64 `json:"amount"`
	Date      string  `json:"date"`
	CreatedAt int64   `json:"createdAt"`
	ExpenseID string  `json:"expenseId,omitempty"` // set when it pays off one specific expense
}

type ActivityEntry struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	ActorID   string `json:"actorId"`
	ActorName string `json:"actorName"`
	RefID     string `json:"refId"`
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"createdAt"`
}

type SplitGroup struct {
	Code        string          `json:"code"`
	Name        string          `json:"name"`
	Type        string          `json:"type,omitempty"` // group | 1on1
	Members     []SplitMember   `json:"members"`
	Expenses    []SplitExpense  `json:"expenses"`
	Settlements []Settlement    `json:"settlements"`
	Activity    []ActivityEntry `json:"activity"`
	CreatedAt   int64           `json:"createdAt"`
}

func (g *SplitGroup) hasMember(id string) bool {
	for _, m := range g.Members {
		if m.ID == id {
			return true
		}
	}
	return false
}

func (g *SplitGroup) memberName(id string) string {
	for _, m := range g.Members {
		if m.ID == id {
			return m.Name
		}
	}
	return "Someone"
}

func (g *SplitGroup) nameTaken(name string) bool {
	for _, m := range g.Members {
		if strings.EqualFold(m.Name, name) {
			return true
		}
	}
	return false
}

// claimable finds the pending member a joining person should take over: the one with their name or,
// in a 1-on-1, the friend being waited for whatever name they were given.
func (g *SplitGroup) claimable(name string) *SplitMember {
	for i := range g.Members {
		if m := &g.Members[i]; m.Pending && strings.EqualFold(m.Name, name) {
			return m
		}
	}
	if g.Type == "1on1" && !g.nameTaken(name) {
		for i := range g.Members {
			if g.Members[i].Pending {
				return &g.Members[i]
			}
		}
	}
	return nil
}

func (g *SplitGroup) balanceOf(id string) float64 {
	b := 0.0
	for _, e := range g.Expenses {
		if e.PaidBy == id {
			b += e.Amount
		}
		for _, s := range e.Shares {
			if s.MemberID == id {
				b -= s.Amount
			}
		}
	}
	for _, s := range g.Settlements {
		if s.FromID == id {
			b += s.Amount
		}
		if s.ToID == id {
			b -= s.Amount
		}
	}
	return math.Round(b*100) / 100
}

// ═══════════════════════════════════════
//  WS MESSAGES
// ═══════════════════════════════════════

type SplitInMsg struct {
	Type       string        `json:"type"`
	GroupCode  string        `json:"groupCode,omitempty"`
	MemberName string        `json:"memberName,omitempty"`
	Expense    *SplitExpense `json:"expense,omitempty"`
	ExpenseID  string        `json:"expenseId,omitempty"`
	Settlement *Settlement   `json:"settlement,omitempty"`
	Comment    *SplitComment `json:"comment,omitempty"`
}

type SplitOutMsg struct {
	Type     string      `json:"type"`
	Group    *SplitGroup `json:"group,omitempty"`
	Code     string      `json:"code,omitempty"`
	MemberID string      `json:"memberId,omitempty"`
	Error    string      `json:"error,omitempty"`
}

// ═══════════════════════════════════════
//  HUB + PERSISTENCE
// ═══════════════════════════════════════

type SplitConn struct {
	conn     *websocket.Conn
	send     chan []byte
	userID   string
	room     *SplitGroupRoom
	memberID string
}

// splitConns tracks every open connection, so ending someone's sessions also cuts off open tabs.
var splitConns = struct {
	sync.Mutex
	open map[*SplitConn]bool
}{open: make(map[*SplitConn]bool)}

func closeSplitConns(userID string) {
	splitConns.Lock()
	defer splitConns.Unlock()
	for c := range splitConns.open {
		if c.userID == userID {
			go c.conn.CloseNow()
		}
	}
}

func (c *SplitConn) trySend(data []byte) {
	select {
	case c.send <- data:
	default:
	}
}

type SplitGroupRoom struct {
	mu          sync.Mutex
	group       SplitGroup
	conns       map[*SplitConn]bool
	userMembers map[string]string // account userID → memberID
}

type SplitHub struct {
	mu     sync.Mutex
	groups map[string]*SplitGroupRoom
}

var splitHub = &SplitHub{groups: make(map[string]*SplitGroupRoom)}

var errGroupNotFound = errors.New("group not found")

func getSplitRoom(ctx context.Context, code string) (*SplitGroupRoom, error) {
	splitHub.mu.Lock()
	defer splitHub.mu.Unlock()
	if r, ok := splitHub.groups[code]; ok {
		return r, nil
	}

	var data string
	err := store.db.QueryRowContext(ctx, `SELECT data FROM split_groups WHERE code = ?`, code).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	r := &SplitGroupRoom{conns: make(map[*SplitConn]bool), userMembers: make(map[string]string)}
	if err := json.Unmarshal([]byte(data), &r.group); err != nil {
		return nil, err
	}

	rows, err := store.db.QueryContext(ctx, `SELECT user_id, member_id FROM split_memberships WHERE code = ?`, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid, mid string
		if err := rows.Scan(&uid, &mid); err != nil {
			return nil, err
		}
		r.userMembers[uid] = mid
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	splitHub.groups[code] = r
	return r, nil
}

// persistLocked writes the group to the DB. Caller must hold r.mu.
func (r *SplitGroupRoom) persistLocked(ctx context.Context) error {
	data, err := json.Marshal(r.group)
	if err != nil {
		return err
	}
	_, err = store.db.ExecContext(ctx,
		`INSERT INTO split_groups (code, data, updated_at) VALUES (?,?,?)
		 ON CONFLICT(code) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		r.group.Code, string(data), time.Now().UnixMilli())
	return err
}

func saveMembership(ctx context.Context, userID, code, memberID string) error {
	_, err := store.db.ExecContext(ctx,
		`INSERT INTO split_memberships (user_id, code, member_id, hidden, joined_at) VALUES (?,?,?,0,?)
		 ON CONFLICT(user_id, code) DO UPDATE SET hidden = 0`,
		userID, code, memberID, time.Now().UnixMilli())
	return err
}

// broadcastLocked sends the current state to every connection. Caller must hold r.mu.
func (r *SplitGroupRoom) broadcastLocked() {
	data, _ := json.Marshal(SplitOutMsg{Type: "state", Group: &r.group})
	for c := range r.conns {
		c.trySend(data)
	}
}

func (r *SplitGroupRoom) logLocked(typ, actorID, refID, detail string) {
	r.group.Activity = append(r.group.Activity, ActivityEntry{
		ID: genID(), Type: typ, ActorID: actorID, ActorName: r.group.memberName(actorID),
		RefID: refID, Detail: detail, CreatedAt: time.Now().UnixMilli(),
	})
	if n := len(r.group.Activity); n > maxActivity {
		r.group.Activity = append([]ActivityEntry(nil), r.group.Activity[n-maxActivity:]...)
	}
}

func genSplitCode(ctx context.Context) (string, error) {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	for {
		b := make([]byte, 6)
		for i := range b {
			b[i] = letters[rand.IntN(len(letters))]
		}
		code := string(b)
		var one int
		err := store.db.QueryRowContext(ctx, `SELECT 1 FROM split_groups WHERE code = ?`, code).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return code, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func genID() string { return genHexID(8) }

// ═══════════════════════════════════════
//  VALIDATION HELPERS
// ═══════════════════════════════════════

func cleanText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

func validAmount(a float64) bool {
	return !math.IsNaN(a) && !math.IsInf(a, 0) && a > 0 && a < maxAmount
}

func cleanDate(d string) string {
	if _, err := time.Parse("2006-01-02", d); err == nil {
		return d
	}
	return time.Now().Format("2006-01-02")
}

func round2(a float64) float64 { return math.Round(a*100) / 100 }

// ═══════════════════════════════════════
//  HTTP HANDLERS
// ═══════════════════════════════════════

func handleSplitCreate(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		GroupName  string `json:"groupName"`
		MemberName string `json:"memberName"`
		Type       string `json:"type"`
		FriendName string `json:"friendName"` // 1-on-1 only: added right away so expenses can be split before they join
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	groupName := cleanText(req.GroupName, maxGroupName)
	memberName := cleanText(req.MemberName, maxMemberName)
	if memberName == "" {
		memberName = u.DisplayName
	}
	if groupName == "" {
		jsonErr(w, "group name required", http.StatusBadRequest)
		return
	}
	typ := "group"
	if req.Type == "1on1" {
		typ = "1on1"
	}

	friendName := cleanText(req.FriendName, maxMemberName)
	if typ == "1on1" && strings.EqualFold(friendName, memberName) {
		jsonErr(w, "use a different name for your friend", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	code, err := genSplitCode(ctx)
	if err != nil {
		log.Printf("split code: %v", err)
		jsonErr(w, "could not create group", http.StatusInternalServerError)
		return
	}
	now := time.Now().UnixMilli()
	memberID := genID()
	room := &SplitGroupRoom{
		conns:       make(map[*SplitConn]bool),
		userMembers: map[string]string{u.ID: memberID},
		group: SplitGroup{
			Code:        code,
			Name:        groupName,
			Type:        typ,
			Members:     []SplitMember{{ID: memberID, Name: memberName}},
			Expenses:    []SplitExpense{},
			Settlements: []Settlement{},
			Activity:    []ActivityEntry{},
			CreatedAt:   now,
		},
	}
	if typ == "1on1" && friendName != "" {
		room.group.Members = append(room.group.Members, SplitMember{ID: genID(), Name: friendName, Pending: true})
	}
	room.logLocked("member_joined", memberID, "", memberName+" created the group")

	if err := room.persistLocked(ctx); err != nil {
		log.Printf("split create: %v", err)
		jsonErr(w, "could not create group", http.StatusInternalServerError)
		return
	}
	if err := saveMembership(ctx, u.ID, room.group.Code, memberID); err != nil {
		log.Printf("split membership: %v", err)
		jsonErr(w, "could not create group", http.StatusInternalServerError)
		return
	}
	splitHub.mu.Lock()
	splitHub.groups[room.group.Code] = room
	splitHub.mu.Unlock()

	jsonOK(w, map[string]string{"code": room.group.Code, "memberId": memberID})
}

type splitGroupSummary struct {
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	MemberID    string  `json:"memberId"`
	MemberName  string  `json:"memberName"`
	MemberCount int     `json:"memberCount"`
	Balance     float64 `json:"balance"`
	UpdatedAt   int64   `json:"updatedAt"`

	Members []SplitMember `json:"members"`
}

func handleSplitGroups(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	rows, err := store.db.QueryContext(ctx,
		`SELECT m.code, m.member_id, g.updated_at FROM split_memberships m
		 JOIN split_groups g ON g.code = m.code
		 WHERE m.user_id = ? AND m.hidden = 0`, u.ID)
	if err != nil {
		log.Printf("split groups: %v", err)
		jsonErr(w, "could not load groups", http.StatusInternalServerError)
		return
	}
	type ref struct {
		code, memberID string
		updated        int64
	}
	var refs []ref
	for rows.Next() {
		var x ref
		if err := rows.Scan(&x.code, &x.memberID, &x.updated); err == nil {
			refs = append(refs, x)
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		log.Printf("split groups rows: %v", rowsErr)
	}

	out := make([]splitGroupSummary, 0, len(refs))
	for _, x := range refs {
		room, err := getSplitRoom(ctx, x.code)
		if err != nil {
			continue
		}
		room.mu.Lock()
		out = append(out, splitGroupSummary{
			Code: room.group.Code, Name: room.group.Name, Type: room.group.Type,
			MemberID: x.memberID, MemberName: room.group.memberName(x.memberID),
			MemberCount: len(room.group.Members), Balance: room.group.balanceOf(x.memberID),
			UpdatedAt: x.updated, Members: append([]SplitMember(nil), room.group.Members...),
		})
		room.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, out)
}

func handleSplitLeave(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	// Hide rather than delete so the account keeps its member identity if it rejoins.
	_, err := store.db.ExecContext(r.Context(),
		`UPDATE split_memberships SET hidden = 1 WHERE user_id = ? AND code = ?`,
		u.ID, strings.ToUpper(strings.TrimSpace(req.Code)))
	if err != nil {
		log.Printf("split leave: %v", err)
		jsonErr(w, "could not leave group", http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]bool{"ok": true})
}

// ═══════════════════════════════════════
//  WS HANDLER
// ═══════════════════════════════════════

func handleSplitWS(w http.ResponseWriter, r *http.Request) {
	u := sessionFromReq(r)
	if u == nil {
		jsonErr(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		log.Printf("split ws accept: %v", err)
		return
	}
	conn.SetReadLimit(256 << 10)
	c := &SplitConn{conn: conn, send: make(chan []byte, 128), userID: u.ID}
	splitConns.Lock()
	splitConns.open[c] = true
	splitConns.Unlock()
	defer func() {
		splitConns.Lock()
		delete(splitConns.open, c)
		splitConns.Unlock()
	}()
	if sessionFromReq(r) == nil { // signed out while connecting
		conn.CloseNow()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go splitWritePump(ctx, c)
	splitReadPump(ctx, c)
}

func splitWritePump(ctx context.Context, c *SplitConn) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-c.send:
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.conn.Write(wctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				return
			}
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

func splitSendError(c *SplitConn, msg string) {
	d, _ := json.Marshal(SplitOutMsg{Type: "error", Error: msg})
	c.trySend(d)
}

func splitLeaveRoom(c *SplitConn) {
	if c.room == nil {
		return
	}
	c.room.mu.Lock()
	delete(c.room.conns, c)
	c.room.mu.Unlock()
	c.room = nil
}

func splitReadPump(ctx context.Context, c *SplitConn) {
	defer func() {
		splitLeaveRoom(c)
		c.conn.Close(websocket.StatusNormalClosure, "")
	}()
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			return
		}
		var msg SplitInMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			splitSendError(c, "invalid message")
			continue
		}
		handleSplitMsg(ctx, c, msg)
	}
}

func handleSplitMsg(ctx context.Context, c *SplitConn, msg SplitInMsg) {
	if msg.Type == "join" {
		splitJoin(ctx, c, msg)
		return
	}
	room := c.room
	if room == nil {
		splitSendError(c, "join a group first")
		return
	}

	err := room.mutate(ctx, func() string {
		switch msg.Type {
		case "add_expense":
			return applyAddExpense(room, c.memberID, msg.Expense)
		case "delete_expense":
			return applyDeleteExpense(room, c.memberID, msg.ExpenseID)
		case "settle":
			return applySettle(room, c.memberID, msg.Settlement)
		case "add_comment":
			return applyComment(room, c.memberID, msg.ExpenseID, msg.Comment)
		}
		return "unknown action"
	})
	if err != nil {
		splitSendError(c, err.Error())
	}
}

var errSplitSave = errors.New("could not save, please try again")

// mutate runs apply under the room lock, then saves the group and pushes it to everyone connected.
// apply returns a user-facing message when it rejects the change; it must not modify the group in that case.
func (room *SplitGroupRoom) mutate(ctx context.Context, apply func() string) error {
	room.mu.Lock()
	defer room.mu.Unlock()
	before, _ := json.Marshal(&room.group)
	if msg := apply(); msg != "" {
		return errors.New(msg)
	}
	if err := room.persistLocked(ctx); err != nil {
		log.Printf("split persist %s: %v", room.group.Code, err)
		// Roll back so memory never diverges from what is stored.
		var restored SplitGroup
		if json.Unmarshal(before, &restored) == nil {
			room.group = restored
		}
		return errSplitSave
	}
	room.broadcastLocked()
	return nil
}

func splitJoin(ctx context.Context, c *SplitConn, msg SplitInMsg) {
	code := strings.ToUpper(strings.TrimSpace(msg.GroupCode))
	name := cleanText(msg.MemberName, maxMemberName)
	if code == "" {
		splitSendError(c, "group code required")
		return
	}
	room, err := getSplitRoom(ctx, code)
	if err != nil {
		if !errors.Is(err, errGroupNotFound) {
			log.Printf("split load %s: %v", code, err)
			splitSendError(c, "could not load group, please retry")
			return
		}
		splitSendError(c, "group not found")
		return
	}
	if c.room != room {
		splitLeaveRoom(c)
	}

	room.mu.Lock()
	defer room.mu.Unlock()

	memberID := room.userMembers[c.userID]
	isNew := memberID == "" || !room.group.hasMember(memberID)
	if isNew {
		if name == "" {
			splitSendError(c, "enter your name to join")
			return
		}
		membersBefore := append([]SplitMember(nil), room.group.Members...)
		claim := room.group.claimable(name)
		if claim == nil && room.group.nameTaken(name) {
			splitSendError(c, "“"+name+"” is already in this group — use a different name")
			return
		}
		if claim != nil {
			memberID = claim.ID
			claim.Name, claim.Pending = name, false
		} else {
			memberID = genID()
			room.group.Members = append(room.group.Members, SplitMember{ID: memberID, Name: name})
		}
		room.logLocked("member_joined", memberID, "", name+" joined the group")
		if err := room.persistLocked(ctx); err != nil {
			log.Printf("split join persist: %v", err)
			room.group.Members = membersBefore
			splitSendError(c, "could not join, please retry")
			return
		}
		room.userMembers[c.userID] = memberID
	}
	if err := saveMembership(ctx, c.userID, code, memberID); err != nil {
		log.Printf("split membership: %v", err)
	}

	c.room = room
	c.memberID = memberID
	room.conns[c] = true

	d, _ := json.Marshal(SplitOutMsg{Type: "state", Group: &room.group, MemberID: memberID})
	c.trySend(d)
	if isNew {
		data, _ := json.Marshal(SplitOutMsg{Type: "state", Group: &room.group})
		for other := range room.conns {
			if other != c {
				other.trySend(data)
			}
		}
	}
}

func applyAddMember(room *SplitGroupRoom, actor, name string) string {
	g := &room.group
	name = cleanText(name, maxMemberName)
	switch {
	case name == "":
		return "enter a name"
	case g.nameTaken(name):
		return "“" + name + "” is already in this group"
	case g.Type == "1on1" && len(g.Members) >= 2:
		return "a 1-on-1 can only have two people"
	}
	m := SplitMember{ID: genID(), Name: name, Pending: true}
	g.Members = append(g.Members, m)
	room.logLocked("member_joined", actor, m.ID, fmt.Sprintf("%s added %s", g.memberName(actor), name))
	return ""
}

func applyAddExpense(room *SplitGroupRoom, actor string, in *SplitExpense) string {
	if in == nil {
		return "invalid expense"
	}
	g := &room.group
	desc := cleanText(in.Description, maxDescription)
	if desc == "" {
		return "description required"
	}
	if !validAmount(in.Amount) {
		return "invalid amount"
	}
	if !g.hasMember(in.PaidBy) {
		return "payer is not in this group"
	}
	if len(in.Shares) == 0 {
		return "select who to split with"
	}
	shares := make([]SplitShare, 0, len(in.Shares))
	seen := map[string]bool{}
	total := 0.0
	for _, s := range in.Shares {
		if !g.hasMember(s.MemberID) || seen[s.MemberID] {
			return "invalid split member"
		}
		if math.IsNaN(s.Amount) || math.IsInf(s.Amount, 0) || s.Amount < 0 {
			return "invalid split amount"
		}
		seen[s.MemberID] = true
		total += s.Amount
		shares = append(shares, SplitShare{MemberID: s.MemberID, Amount: round2(s.Amount)})
	}
	if math.Abs(total-in.Amount) > 0.1+0.01*float64(len(shares)) {
		return "split amounts must add up to the total"
	}
	switch in.SplitType {
	case "equal", "exact", "percent", "shares":
	default:
		in.SplitType = "equal"
	}

	exp := SplitExpense{
		ID: genID(), Description: desc, Amount: round2(in.Amount), PaidBy: in.PaidBy,
		SplitType: in.SplitType, Shares: shares, Date: cleanDate(in.Date),
		CreatedAt: time.Now().UnixMilli(), Comments: []SplitComment{},
	}
	g.Expenses = append(g.Expenses, exp)
	room.logLocked("expense_added", actor, exp.ID, fmt.Sprintf("%s added “%s”", g.memberName(actor), desc))
	return ""
}

func applyDeleteExpense(room *SplitGroupRoom, actor, id string) string {
	g := &room.group
	for i, e := range g.Expenses {
		if e.ID == id {
			g.Expenses = append(g.Expenses[:i:i], g.Expenses[i+1:]...)
			room.logLocked("expense_deleted", actor, id, fmt.Sprintf("%s deleted “%s”", g.memberName(actor), e.Description))
			return ""
		}
	}
	return "expense not found"
}

func applySettle(room *SplitGroupRoom, actor string, in *Settlement) string {
	if in == nil {
		return "invalid settlement"
	}
	g := &room.group
	if !g.hasMember(in.FromID) || !g.hasMember(in.ToID) || in.FromID == in.ToID {
		return "invalid settlement members"
	}
	if !validAmount(in.Amount) {
		return "invalid amount"
	}
	if in.ExpenseID != "" {
		e := g.expense(in.ExpenseID)
		if e == nil || e.PaidBy != in.ToID {
			return "expense not found"
		}
	}
	s := Settlement{
		ID: genID(), FromID: in.FromID, ToID: in.ToID, Amount: round2(in.Amount),
		Date: cleanDate(in.Date), CreatedAt: time.Now().UnixMilli(), ExpenseID: in.ExpenseID,
	}
	g.Settlements = append(g.Settlements, s)
	room.logLocked("settled", actor, s.ID, fmt.Sprintf("%s paid %s", g.memberName(s.FromID), g.memberName(s.ToID)))
	return ""
}

func applyComment(room *SplitGroupRoom, actor, expenseID string, in *SplitComment) string {
	if in == nil {
		return "invalid comment"
	}
	text := strings.TrimSpace(in.Text)
	if r := []rune(text); len(r) > maxComment {
		text = string(r[:maxComment])
	}
	if text == "" {
		return "comment is empty"
	}
	g := &room.group
	for i := range g.Expenses {
		if g.Expenses[i].ID == expenseID {
			g.Expenses[i].Comments = append(g.Expenses[i].Comments, SplitComment{
				ID: genID(), MemberID: actor, Text: text, CreatedAt: time.Now().UnixMilli(),
			})
			room.logLocked("comment_added", actor, expenseID, g.memberName(actor)+" commented on an expense")
			return ""
		}
	}
	return "expense not found"
}
