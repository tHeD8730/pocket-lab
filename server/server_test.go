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

func getJSON(t *testing.T, c *http.Client, url string, out any) int {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(out)
	return resp.StatusCode
}

func TestAdminRolesAndBroadcasts(t *testing.T) {
	t.Setenv("ADMIN_EMAIL", "Boss@example.com")
	srv := setupServer(t)
	boss := newUser(t, srv, "boss@example.com", "Boss")
	asha := newUser(t, srv, "asha@example.com", "Asha")
	ben := newUser(t, srv, "ben@example.com", "Ben")
	store.promoteAdmin(context.Background(), store.primaryAdmin)
	id := func(email string) (id string) {
		store.db.QueryRow(`SELECT id FROM users WHERE email = ?`, email).Scan(&id)
		return
	}
	bossID, ashaID, benID := id("boss@example.com"), id("asha@example.com"), id("ben@example.com")
	store.forgetCachedSessions(bossID)
	role := func(c *http.Client, userID string, admin bool) int {
		return postJSON(t, c, srv.URL+"/admin/users/role", map[string]any{"userId": userID, "admin": admin}, nil)
	}
	if c := role(asha, ashaID, true); c != 403 {
		t.Fatalf("user promoted themselves: %d", c)
	}
	if c := role(boss, ashaID, true); c != 200 {
		t.Fatalf("promote: %d", c)
	}
	// The existing session picks up the new role, but the primary admin stays protected.
	if c := role(asha, bossID, false); c != 403 {
		t.Fatalf("primary admin demoted: %d", c)
	}
	for _, path := range []string{"/admin/users/reset-password", "/admin/impersonate"} {
		if c := postJSON(t, asha, srv.URL+path, map[string]string{"userId": bossID, "newPassword": "hijacked123"}, nil); c != 403 {
			t.Fatalf("%s on primary admin: %d", path, c)
		}
	}
	if c := role(boss, bossID, false); c != 400 {
		t.Fatalf("self demotion: %d", c)
	}

	send := func(v map[string]any) int { return postJSON(t, asha, srv.URL+"/admin/broadcast", v, nil) }
	if c := send(map[string]any{"message": "x", "audience": "selected"}); c != 400 {
		t.Fatalf("empty selection accepted: %d", c)
	}
	send(map[string]any{"message": "hello all", "audience": "all"})
	send(map[string]any{"message": "only ben", "audience": "selected", "userIds": []string{benID}})
	var forBen, forBoss []string
	getJSON(t, ben, srv.URL+"/api/broadcasts", &forBen)
	getJSON(t, boss, srv.URL+"/api/broadcasts", &forBoss)
	if len(forBen) != 2 || len(forBoss) != 1 || forBoss[0] != "hello all" {
		t.Fatalf("broadcasts: ben %v boss %v", forBen, forBoss)
	}

	if c := role(boss, ashaID, false); c != 200 {
		t.Fatalf("demote: %d", c)
	}
	if c := send(map[string]any{"message": "x", "audience": "all"}); c != 403 {
		t.Fatalf("demoted admin still has access: %d", c)
	}
}

func TestSpendlySplitLink(t *testing.T) {
	srv := setupServer(t)
	asha := newUser(t, srv, "asha@example.com", "Asha")
	ben := newUser(t, srv, "ben@example.com", "Ben")
	eve := newUser(t, srv, "eve@example.com", "Eve")
	var created struct{ Code, MemberId string }
	postJSON(t, asha, srv.URL+"/split/create", map[string]string{"groupName": "Goa"}, &created)
	bConn := dialSplit(t, srv, ben)
	benID := sendRecv(t, bConn, map[string]string{"type": "join", "groupCode": created.Code, "memberName": "Ben"}).MemberID

	add := func(c *http.Client, txn string, amount float64) int {
		return postJSON(t, c, srv.URL+"/api/split/expense", map[string]any{"code": created.Code, "txnId": txn, "expense": map[string]any{
			"description": txn, "amount": amount, "splitType": "equal",
			"shares": []map[string]any{{"memberId": created.MemberId, "amount": amount / 2}, {"memberId": benID, "amount": amount / 2}},
		}}, nil)
	}
	links := func() map[string]splitLink {
		var l []splitLink
		getJSON(t, asha, srv.URL+"/api/split/links", &l)
		m := map[string]splitLink{}
		for _, x := range l {
			m[x.TxnID] = x
		}
		return m
	}
	if c := add(eve, "t0", 100); c != 404 {
		t.Fatalf("non-member added an expense: %d", c)
	}
	add(asha, "t1", 100)
	add(asha, "t1", 100) // a retry must not duplicate
	add(asha, "t2", 60)
	if l := links(); len(l) != 2 || l["t1"].Due != 50 || l["t2"].Due != 30 {
		t.Fatalf("links: %+v", l)
	}

	// Marked received in Spendly: settles that expense, and SplitEase's balance follows.
	settle := map[string]string{"code": created.Code, "expenseId": links()["t2"].ExpenseID}
	postJSON(t, asha, srv.URL+"/api/split/expense/settle", settle, nil)
	postJSON(t, asha, srv.URL+"/api/split/expense/settle", settle, nil)
	if l := links(); l["t1"].Due != 50 || l["t2"].Due != 0 || l["t2"].Received != 30 {
		t.Fatalf("after Spendly settle: %+v", l)
	}
	var groups []splitGroupSummary
	getJSON(t, ben, srv.URL+"/api/split/groups", &groups)
	if groups[0].Balance != -50 {
		t.Fatalf("ben balance: %+v", groups)
	}

	// Settled in SplitEase: resolves the Spendly side.
	c2 := dialSplit(t, srv, ben)
	sendRecv(t, c2, map[string]string{"type": "join", "groupCode": created.Code})
	sendRecv(t, c2, map[string]any{"type": "settle", "settlement": map[string]any{"fromId": benID, "toId": created.MemberId, "amount": 50}})
	if l := links(); l["t1"].Due != 0 || l["t1"].Received != 50 {
		t.Fatalf("after SplitEase settle: %+v", l)
	}
}

func TestReceivablesFollowGroupBalance(t *testing.T) {
	exp := func(id, payer, debtor string, amt float64) SplitExpense {
		return SplitExpense{ID: id, PaidBy: payer, Amount: amt, Shares: []SplitShare{{debtor, amt}}}
	}
	// A owes B, B owes C: simplified, A pays C directly and everyone is settled.
	g := SplitGroup{Expenses: []SplitExpense{exp("e1", "B", "A", 10), exp("e2", "C", "B", 10)}}
	if d := g.receivables("C")["e2"].due(); d != 1000 {
		t.Fatalf("C is owed %d", d)
	}
	g.Settlements = []Settlement{{FromID: "A", ToID: "C", Amount: 10}}
	if r := g.receivables("C")["e2"]; r.due() != 0 || r.received != 1000 {
		t.Fatalf("simplified settlement did not clear the expense: %+v", r)
	}
	if d := g.receivables("B")["e1"].due(); d != 0 {
		t.Fatalf("B is still owed %d", d)
	}
	// Debts that cancel out are cleared without counting as money received.
	g = SplitGroup{Expenses: []SplitExpense{exp("e1", "A", "B", 40), exp("e2", "B", "A", 100)}}
	if r := g.receivables("A")["e1"]; r.due() != 0 || r.received != 0 {
		t.Fatalf("offset debt: %+v", r)
	}
}

func TestSplitBeforeFriendJoins(t *testing.T) {
	srv := setupServer(t)
	asha := newUser(t, srv, "asha@example.com", "Asha")
	ben := newUser(t, srv, "ben@example.com", "Ben")
	for _, typ := range []string{"group", "1on1"} {
		var made struct{ Code, MemberId string }
		postJSON(t, asha, srv.URL+"/split/create", map[string]string{"groupName": "Trip", "type": typ}, &made)
		var m SplitMember
		add := map[string]string{"code": made.Code, "name": "Benny"}
		if c := postJSON(t, ben, srv.URL+"/api/split/member", add, nil); c != 404 {
			t.Fatalf("outsider added a member: %d", c)
		}
		if c := postJSON(t, asha, srv.URL+"/api/split/member", add, &m); c != 200 || !m.Pending {
			t.Fatalf("add member: %d %+v", c, m)
		}
		if c := postJSON(t, asha, srv.URL+"/api/split/member", add, nil); c != 400 {
			t.Fatalf("duplicate name accepted: %d", c)
		}
		if c := postJSON(t, asha, srv.URL+"/api/split/expense", map[string]any{"code": made.Code, "txnId": typ, "expense": map[string]any{
			"description": "Cab", "amount": 40, "shares": []map[string]any{{"memberId": m.ID, "amount": 40}}}}, nil); c != 200 {
			t.Fatalf("split with pending member: %d", c)
		}
		// The friend takes over the balance: by name in a group, under any free name in a 1-on-1.
		name := map[string]string{"group": "benny", "1on1": "Ben"}[typ]
		st := sendRecv(t, dialSplit(t, srv, ben), map[string]string{"type": "join", "groupCode": made.Code, "memberName": name})
		if st.MemberID != m.ID || len(st.Group.Members) != 2 || st.Group.Members[1].Pending || st.Group.balanceOf(m.ID) != -40 {
			t.Fatalf("%s: friend did not take over: %+v", typ, st)
		}
		// Once claimed, nobody else can take that identity.
		eve := newUser(t, srv, typ+"-eve@example.com", "Eve")
		if st := sendRecv(t, dialSplit(t, srv, eve), map[string]string{"type": "join", "groupCode": made.Code, "memberName": name}); st.Type != "error" {
			t.Fatalf("claimed member taken again: %+v", st)
		}
	}
}

func TestBlockAndLoginDuration(t *testing.T) {
	t.Setenv("ADMIN_EMAIL", "boss@example.com")
	srv := setupServer(t)
	boss := newUser(t, srv, "boss@example.com", "Boss")
	ben := newUser(t, srv, "ben@example.com", "Ben")
	id := func(email string) (id string) {
		store.db.QueryRow(`SELECT id FROM users WHERE email = ?`, email).Scan(&id)
		return
	}
	bossID, benID := id("boss@example.com"), id("ben@example.com")
	store.db.Exec(`UPDATE users SET role = 'admin'`)
	store.forgetCachedSessions(bossID)
	store.forgetCachedSessions(benID)
	me := func(c *http.Client) int { var v any; return getJSON(t, c, srv.URL+"/auth/me", &v) }

	// Block another admin: signed out, open SplitEase tab cut off, login refused until unblocked.
	if c := postJSON(t, ben, srv.URL+"/admin/users/ban", map[string]string{"userId": bossID}, nil); c != 403 {
		t.Fatalf("primary admin blocked: %d", c)
	}
	var made struct{ Code string }
	postJSON(t, ben, srv.URL+"/split/create", map[string]string{"groupName": "Trip"}, &made)
	conn := dialSplit(t, srv, ben)
	sendRecv(t, conn, map[string]string{"type": "join", "groupCode": made.Code})
	if c := postJSON(t, boss, srv.URL+"/admin/users/ban", map[string]string{"userId": benID}, nil); c != 200 {
		t.Fatalf("block: %d", c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("blocked user's connection stayed open: %v", err)
	}
	login := func() int {
		return postJSON(t, ben, srv.URL+"/auth/login", map[string]string{"email": "ben@example.com", "password": "password123"}, nil)
	}
	if me(ben) != 401 || login() != 401 {
		t.Fatal("blocked user still has access")
	}
	postJSON(t, boss, srv.URL+"/admin/users/unban", map[string]string{"userId": benID}, nil)
	if c := login(); c != 200 {
		t.Fatalf("login after unblock: %d", c)
	}

	// Ben logged in 10 days ago; cutting the limit to 7 days ends his session but not the admin's.
	store.db.Exec(`UPDATE sessions SET expires_at = expires_at - 10*86400 WHERE user_id = ?`, benID)
	set := func(days int) int {
		return postJSON(t, boss, srv.URL+"/admin/settings", map[string]int{"loginDays": days}, nil)
	}
	if set(0) != 400 || set(366) != 400 || set(7) != 200 {
		t.Fatal("login duration validation")
	}
	if me(ben) != 401 || me(boss) != 200 {
		t.Fatal("new limit not applied to existing sessions")
	}
	body := strings.NewReader(`{"email":"ben@example.com","password":"password123"}`)
	resp, err := http.Post(srv.URL+"/auth/login", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ck := resp.Cookies(); len(ck) != 1 || ck[0].MaxAge != 7*86400 {
		t.Fatalf("cookie: %+v", ck)
	}
	store.loginDays.Store(0)
	if err := store.loadSettings(context.Background()); err != nil || store.loginDays.Load() != 7 {
		t.Fatalf("setting not persisted: %v %d", err, store.loginDays.Load())
	}
}

func TestSignupControls(t *testing.T) {
	t.Setenv("ADMIN_EMAIL", "boss@example.com")
	srv := setupServer(t)
	boss := newUser(t, srv, "boss@example.com", "Boss")
	store.db.Exec(`UPDATE users SET role = 'admin'`)
	var me UserPublic
	getJSON(t, boss, srv.URL+"/auth/me", &me)
	store.forgetCachedSessions(me.ID)
	set := func(key string, on bool) {
		t.Helper()
		if c := postJSON(t, boss, srv.URL+"/admin/settings", map[string]bool{key: on}, nil); c != 200 {
			t.Fatalf("set %s: %d", key, c)
		}
	}
	jar, _ := cookiejar.New(nil)
	ben := &http.Client{Jar: jar}
	cred := map[string]string{"email": "ben@example.com", "displayName": "Ben", "password": "password123"}

	set("signupsOpen", false)
	if c := postJSON(t, ben, srv.URL+"/auth/register", cred, nil); c != 403 {
		t.Fatalf("registered while closed: %d", c)
	}
	set("signupsOpen", true)
	set("autoApprove", false)
	if err := store.loadSettings(context.Background()); err != nil || !store.approveSignups.Load() || store.signupsClosed.Load() {
		t.Fatal("settings not persisted")
	}
	var reg struct{ Pending bool }
	if c := postJSON(t, ben, srv.URL+"/auth/register", cred, &reg); c != 200 || !reg.Pending {
		t.Fatalf("register: %d %+v", c, reg)
	}
	var v any
	if getJSON(t, ben, srv.URL+"/auth/me", &v) != 401 || postJSON(t, ben, srv.URL+"/auth/login", cred, nil) != 401 {
		t.Fatal("pending user got in")
	}
	var id string
	store.db.QueryRow(`SELECT id FROM users WHERE email = 'ben@example.com'`).Scan(&id)
	if c := postJSON(t, boss, srv.URL+"/admin/users/approve", map[string]string{"userId": id}, nil); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	if c := postJSON(t, ben, srv.URL+"/auth/login", cred, nil); c != 200 {
		t.Fatalf("login after approval: %d", c)
	}
}
