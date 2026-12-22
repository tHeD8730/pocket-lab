package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func setupServer(t *testing.T) *httptest.Server {
	t.Helper()
	var err error
	store, err = newAuthStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	splitHub = &SplitHub{groups: make(map[string]*SplitGroupRoom)}
	authLimiter = newRateLimiter(1000, time.Minute)
	hub := newHub()
	go hub.run()
	srv := httptest.NewServer(newRouter(hub, t.TempDir()))
	t.Cleanup(func() { srv.Close(); store.Close() })
	return srv
}

func newUser(t *testing.T, srv *httptest.Server, email, name string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	body, _ := json.Marshal(map[string]string{"email": email, "displayName": name, "password": "password123"})
	resp, err := c.Post(srv.URL+"/auth/register", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("register %s: %v %v", email, err, resp.Status)
	}
	resp.Body.Close()
	return c
}

func postJSON(t *testing.T, c *http.Client, url string, v any, out any) int {
	t.Helper()
	body, _ := json.Marshal(v)
	resp, err := c.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func dialSplit(t *testing.T, srv *httptest.Server, c *http.Client) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/split/ws"
	req, _ := http.NewRequest("GET", srv.URL, nil)
	hdr := http.Header{}
	for _, ck := range c.Jar.Cookies(req.URL) {
		hdr.Add("Cookie", ck.String())
	}
	conn, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "") })
	return conn
}

func sendRecv(t *testing.T, conn *websocket.Conn, msg any) SplitOutMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	data, _ := json.Marshal(msg)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatal(err)
	}
	_, resp, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out SplitOutMsg
	json.Unmarshal(resp, &out)
	return out
}

func startedGame(rows int, innerCut bool) GameState {
	g := newGame("ABCDE", "p1", rows, innerCut)
	g.reset(0)
	return g
}

func TestNimRejectsBadMoves(t *testing.T) {
	g := startedGame(4, false)
	for _, m := range []Move{
		{RowIndex: -1, Count: 1}, {RowIndex: 4, Count: 1}, {RowIndex: 99, Count: 1},
		{RowIndex: 3, Start: -1, Count: 1}, {RowIndex: 3, Start: 7, Count: 1},
		{RowIndex: 3, Count: 0}, {RowIndex: 3, Count: 8}, {RowIndex: 3, Start: 1, Count: math.MaxInt},
		{RowIndex: 3, Start: 2, Count: 2}, // middle cut without innerCut
	} {
		if g.applyMove(m) {
			t.Fatalf("accepted %+v", m)
		}
	}
	if !g.applyMove(Move{RowIndex: 3, Count: 2}) || !g.applyMove(Move{RowIndex: 3, Start: 6, Count: 1}) || g.TotalSticks != 13 {
		t.Fatal("valid end moves rejected")
	}
}

func TestNimInnerCutLeavesGap(t *testing.T) {
	g := startedGame(4, true)
	if !g.applyMove(Move{RowIndex: 3, Start: 2, Count: 2}) {
		t.Fatal("inner cut rejected")
	}
	if g.applyMove(Move{RowIndex: 3, Start: 1, Count: 4}) {
		t.Fatal("move across a gap accepted")
	}
	if !g.applyMove(Move{RowIndex: 3, Start: 4, Count: 3}) || g.TotalSticks != 11 {
		t.Fatal("run beside the gap rejected")
	}
}

func TestNimRowConfig(t *testing.T) {
	for in, want := range map[int]int{0: 4, 4: 4, 11: 11, 500: 11} {
		g := startedGame(in, false)
		if len(g.Board) != want || g.TotalSticks != want*want {
			t.Fatalf("rows %d: got %d rows, %d sticks", in, len(g.Board), g.TotalSticks)
		}
	}
}

func TestOnlineGameUsesHostConfig(t *testing.T) {
	srv := setupServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(websocket.StatusNormalClosure, "") })
		return c
	}
	call := func(c *websocket.Conn, msg string) OutMessage {
		if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out OutMessage
		json.Unmarshal(data, &out)
		return out
	}
	host, guest := dial(), dial()
	created := call(host, `{"type":"create_room","playerName":"A","rows":6,"innerCut":true}`)
	joined := call(guest, `{"type":"join_room","playerName":"B","roomCode":"`+created.RoomCode+`"}`)
	if joined.State == nil || len(joined.State.Board) != 6 || !joined.State.InnerCut {
		t.Fatalf("guest state: %+v", joined)
	}
}

func TestAdminGuards(t *testing.T) {
	t.Setenv("ADMIN_EMAIL", "boss@example.com")
	srv := setupServer(t)
	t.Cleanup(func() { maintenanceMode = false })
	adminHub = newHub()
	go adminHub.run()
	newUser(t, srv, "boss@example.com", "Boss")
	user := newUser(t, srv, "user@example.com", "User")
	if err := store.promoteAdmin(context.Background(), "boss@example.com"); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	admin := &http.Client{Jar: jar}
	login := map[string]string{"email": "boss@example.com", "password": "password123"}
	if code := postJSON(t, admin, srv.URL+"/auth/login", login, nil); code != 200 {
		t.Fatalf("admin login: %d", code)
	}
	if code := postJSON(t, user, srv.URL+"/admin/maintenance", map[string]bool{"enabled": true}, nil); code != 403 {
		t.Fatalf("user reached admin route: %d", code)
	}

	var userID string
	store.db.QueryRow(`SELECT id FROM users WHERE email = 'user@example.com'`).Scan(&userID)
	reset := map[string]string{"userId": userID, "newPassword": "newpassword1"}
	if code := postJSON(t, admin, srv.URL+"/admin/users/reset-password", reset, nil); code != 200 {
		t.Fatalf("reset: %d", code)
	}
	resp, err := user.Get(srv.URL + "/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("old session survived password reset: %d", resp.StatusCode)
	}

	postJSON(t, admin, srv.URL+"/admin/maintenance", map[string]bool{"enabled": true}, nil)
	for path, want := range map[string]int{"/index.html": 503, "/login.html": 404} { // test frontend dir is empty
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("maintenance %s: %d", path, resp.StatusCode)
		}
	}
}

func TestSplitGroupLifecycle(t *testing.T) {
	srv := setupServer(t)
	asha := newUser(t, srv, "asha@example.com", "Asha")
	ben := newUser(t, srv, "ben@example.com", "Ben")

	var created struct{ Code, MemberId string }
	if code := postJSON(t, asha, srv.URL+"/split/create", map[string]string{"groupName": "Goa", "memberName": "Asha"}, &created); code != 200 {
		t.Fatalf("create: %d", code)
	}

	aConn := dialSplit(t, srv, asha)
	st := sendRecv(t, aConn, map[string]string{"type": "join", "groupCode": created.Code})
	if st.Type != "state" || st.MemberID != created.MemberId {
		t.Fatalf("creator rejoin: %+v", st)
	}

	bConn := dialSplit(t, srv, ben)
	if st := sendRecv(t, bConn, map[string]string{"type": "join", "groupCode": created.Code, "memberName": "asha"}); st.Type != "error" {
		t.Fatalf("impersonation by name allowed: %+v", st)
	}
	st = sendRecv(t, bConn, map[string]string{"type": "join", "groupCode": strings.ToLower(created.Code), "memberName": "Ben"})
	if st.Type != "state" || st.MemberID == "" {
		t.Fatalf("ben join: %+v", st)
	}
	benID := st.MemberID
	// Asha receives Ben's join broadcast.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := aConn.Read(ctx); err != nil {
		t.Fatal(err)
	}

	bad := map[string]any{"type": "add_expense", "expense": map[string]any{
		"description": "Dinner", "amount": 100, "paidBy": created.MemberId, "splitType": "equal",
		"shares": []map[string]any{{"memberId": created.MemberId, "amount": 10}, {"memberId": benID, "amount": 10}},
	}}
	if st := sendRecv(t, aConn, bad); st.Type != "error" {
		t.Fatalf("mismatched shares accepted: %+v", st)
	}
	good := map[string]any{"type": "add_expense", "expense": map[string]any{
		"description": "<b>Dinner</b>", "amount": 100, "paidBy": created.MemberId, "splitType": "equal", "date": "2026-12-20",
		"shares": []map[string]any{{"memberId": created.MemberId, "amount": 50}, {"memberId": benID, "amount": 50}},
	}}
	if st := sendRecv(t, aConn, good); st.Type != "state" || len(st.Group.Expenses) != 1 {
		t.Fatalf("add expense: %+v", st)
	}

	// Simulate a server restart: drop in-memory state and reload from the DB.
	splitHub = &SplitHub{groups: make(map[string]*SplitGroupRoom)}
	b2 := dialSplit(t, srv, ben)
	st = sendRecv(t, b2, map[string]string{"type": "join", "groupCode": created.Code})
	if st.Type != "state" || st.MemberID != benID || len(st.Group.Expenses) != 1 {
		t.Fatalf("state lost after reload: %+v", st)
	}

	var groups []splitGroupSummary
	resp, _ := ben.Get(srv.URL + "/api/split/groups")
	json.NewDecoder(resp.Body).Decode(&groups)
	resp.Body.Close()
	if len(groups) != 1 || groups[0].Balance != -50 {
		t.Fatalf("ben groups: %+v", groups)
	}

	postJSON(t, ben, srv.URL+"/api/split/leave", map[string]string{"code": created.Code}, nil)
	resp, _ = ben.Get(srv.URL + "/api/split/groups")
	groups = nil
	json.NewDecoder(resp.Body).Decode(&groups)
	resp.Body.Close()
	if len(groups) != 0 {
		t.Fatalf("leave did not hide group: %+v", groups)
	}
}

func TestSpendlyDataIsPerUser(t *testing.T) {
	srv := setupServer(t)
	a := newUser(t, srv, "a@example.com", "Aa")
	b := newUser(t, srv, "b@example.com", "Bb")

	if code := postJSON(t, a, srv.URL+"/api/spendly/expenses", []map[string]any{{"id": "1", "amount": 5}}, nil); code != 200 {
		t.Fatalf("save: %d", code)
	}
	resp, _ := b.Get(srv.URL + "/api/spendly/expenses")
	var got any
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got != nil {
		t.Fatalf("user b sees user a's data: %v", got)
	}
	resp, _ = http.Get(srv.URL + "/api/spendly/expenses")
	if resp.StatusCode != 401 {
		t.Fatalf("anonymous access: %d", resp.StatusCode)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	srv := setupServer(t)
	newUser(t, srv, "c@example.com", "Cc")
	c := &http.Client{}
	if code := postJSON(t, c, srv.URL+"/auth/login", map[string]string{"email": "c@example.com", "password": "nope-nope"}, nil); code != 401 {
		t.Fatalf("wrong password: %d", code)
	}
	if code := postJSON(t, c, srv.URL+"/auth/login", map[string]string{"email": "C@Example.com ", "password": "password123"}, nil); code != 200 {
		t.Fatalf("case-insensitive login: %d", code)
	}
}
