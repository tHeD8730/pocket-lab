package main

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
)

// Spendly ↔ SplitEase links. An expense added from Spendly carries the transaction's ID. What is
// still owed on it is always derived from the group, so settling in either app updates both.

func (g *SplitGroup) expense(id string) *SplitExpense {
	for i := range g.Expenses {
		if g.Expenses[i].ID == id {
			return &g.Expenses[i]
		}
	}
	return nil
}

type debt struct {
	memberID string
	cents    int64
}

type receivable struct {
	debts    []debt // what each other member still owes on the expense
	received int64  // cents paid back through settlements
}

func (r *receivable) due() int64 {
	var n int64
	for _, d := range r.debts {
		n += d.cents
	}
	return n
}

func toCents(a float64) int64 { return int64(math.Round(a * 100)) }

// receivables works out what payer is still owed on each expense they paid, keyed by expense ID.
//
// Settlements for a specific expense go to it first. The rest pay off the oldest debts: first those
// of the person who paid, then anyone's, because "simplify debts" can route one member's debt
// through another. Finally the total is capped at the payer's balance, so an expense also clears
// when it was cancelled out by things others paid for.
func (g *SplitGroup) receivables(payer string) map[string]*receivable {
	byID := map[string]*receivable{}
	var oldestFirst []*receivable
	for _, e := range g.Expenses {
		if e.PaidBy != payer {
			continue
		}
		r := &receivable{}
		for _, s := range e.Shares {
			if s.MemberID != payer {
				r.debts = append(r.debts, debt{s.MemberID, toCents(s.Amount)})
			}
		}
		byID[e.ID] = r
		oldestFirst = append(oldestFirst, r)
	}

	// reduce takes up to amount off r's debts ("" = any member) and returns what is left of amount.
	reduce := func(r *receivable, member string, amount int64) int64 {
		for i := range r.debts {
			if d := &r.debts[i]; member == "" || d.memberID == member {
				n := min(d.cents, amount)
				d.cents -= n
				amount -= n
			}
		}
		return amount
	}
	pay := func(r *receivable, member string, amount int64) int64 {
		left := reduce(r, member, amount)
		r.received += amount - left
		return left
	}

	pool := map[string]int64{}
	for _, s := range g.Settlements {
		if s.ToID != payer {
			continue
		}
		amount := toCents(s.Amount)
		if r := byID[s.ExpenseID]; r != nil {
			amount = pay(r, s.FromID, amount)
		}
		pool[s.FromID] += amount
	}
	var rest int64
	for member, amount := range pool {
		for _, r := range oldestFirst {
			amount = pay(r, member, amount)
		}
		rest += amount
	}
	var total int64
	for _, r := range oldestFirst {
		rest = pay(r, "", rest)
		total += r.due()
	}
	excess := max(0, total-max(0, toCents(g.balanceOf(payer))))
	for _, r := range oldestFirst {
		excess = reduce(r, "", excess)
	}
	return byID
}

// splitRoomFor loads a group the user belongs to, with their member ID in it.
func splitRoomFor(ctx context.Context, code, userID string) (*SplitGroupRoom, string, error) {
	room, err := getSplitRoom(ctx, strings.ToUpper(strings.TrimSpace(code)))
	if err != nil {
		return nil, "", err
	}
	room.mu.Lock()
	defer room.mu.Unlock()
	memberID := room.userMembers[userID]
	if memberID == "" || !room.group.hasMember(memberID) {
		return nil, "", errGroupNotFound
	}
	return room, memberID, nil
}

func splitHTTPErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errGroupNotFound):
		jsonErr(w, "group not found", http.StatusNotFound)
	case errors.Is(err, errSplitSave):
		jsonErr(w, err.Error(), http.StatusInternalServerError)
	default:
		jsonErr(w, err.Error(), http.StatusBadRequest)
	}
}

type splitLinkMember struct {
	ID   string  `json:"id"`
	Name string  `json:"name"`
	Due  float64 `json:"due"`
}

type splitLink struct {
	TxnID       string            `json:"txnId"`
	Code        string            `json:"code"`
	GroupName   string            `json:"groupName"`
	ExpenseID   string            `json:"expenseId"`
	Description string            `json:"description"`
	Received    float64           `json:"received"`
	Due         float64           `json:"due"`
	Members     []splitLinkMember `json:"members"`
}

// handleSplitLinks lists every expense the user added from Spendly, including in groups they have
// since left, because money can still be owed there.
func handleSplitLinks(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodGet {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	codes, err := splitCodesOf(ctx, u.ID)
	if err != nil {
		log.Printf("split links: %v", err)
		jsonErr(w, "could not load splits", http.StatusInternalServerError)
		return
	}
	out := []splitLink{}
	for _, code := range codes {
		room, memberID, err := splitRoomFor(ctx, code, u.ID)
		if errors.Is(err, errGroupNotFound) {
			continue
		}
		if err != nil {
			log.Printf("split links %s: %v", code, err)
			jsonErr(w, "could not load splits", http.StatusInternalServerError)
			return
		}
		room.mu.Lock()
		g := &room.group
		owed := g.receivables(memberID)
		for _, e := range g.Expenses {
			if e.TxnID == "" || e.PaidBy != memberID {
				continue
			}
			rec := owed[e.ID]
			l := splitLink{
				TxnID: e.TxnID, Code: g.Code, GroupName: g.Name, ExpenseID: e.ID, Description: e.Description,
				Received: float64(rec.received) / 100, Due: float64(rec.due()) / 100, Members: []splitLinkMember{},
			}
			for _, d := range rec.debts {
				if d.cents > 0 {
					l.Members = append(l.Members, splitLinkMember{d.memberID, g.memberName(d.memberID), float64(d.cents) / 100})
				}
			}
			out = append(out, l)
		}
		room.mu.Unlock()
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, out)
}

func splitCodesOf(ctx context.Context, userID string) ([]string, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT code FROM split_memberships WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		codes = append(codes, c)
	}
	return codes, rows.Err()
}

// handleSplitAddLinked adds a Spendly transaction to a group, paid by the caller.
// Retrying with the same transaction and group does not add it twice.
func handleSplitAddLinked(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Code    string        `json:"code"`
		TxnID   string        `json:"txnId"`
		Expense *SplitExpense `json:"expense"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.TxnID == "" || len(req.TxnID) > 64 || req.Expense == nil {
		jsonErr(w, "txnId and expense required", http.StatusBadRequest)
		return
	}
	room, memberID, err := splitRoomFor(r.Context(), req.Code, u.ID)
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	err = room.mutate(r.Context(), func() string {
		for _, e := range room.group.Expenses {
			if e.TxnID == req.TxnID && e.PaidBy == memberID {
				return ""
			}
		}
		req.Expense.PaidBy = memberID
		if msg := applyAddExpense(room, memberID, req.Expense); msg != "" {
			return msg
		}
		room.group.Expenses[len(room.group.Expenses)-1].TxnID = req.TxnID
		return ""
	})
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	jsonOK(w, map[string]bool{"ok": true})
}

// handleSplitSettleLinked records that everyone has paid the caller back for one expense.
func handleSplitSettleLinked(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Code      string `json:"code"`
		ExpenseID string `json:"expenseId"`
		Date      string `json:"date"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	room, memberID, err := splitRoomFor(r.Context(), req.Code, u.ID)
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	err = room.mutate(r.Context(), func() string {
		rec := room.group.receivables(memberID)[req.ExpenseID]
		if rec == nil {
			return "expense not found"
		}
		for _, d := range rec.debts {
			if d.cents == 0 {
				continue
			}
			if msg := applySettle(room, memberID, &Settlement{
				FromID: d.memberID, ToID: memberID, Amount: float64(d.cents) / 100, Date: req.Date, ExpenseID: req.ExpenseID,
			}); msg != "" {
				return msg
			}
		}
		return ""
	})
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	jsonOK(w, map[string]bool{"ok": true})
}

// handleSplitAddMember adds someone by name, so expenses can be split with them before they join.
func handleSplitAddMember(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	room, memberID, err := splitRoomFor(r.Context(), req.Code, u.ID)
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	var added SplitMember
	err = room.mutate(r.Context(), func() string {
		if msg := applyAddMember(room, memberID, req.Name); msg != "" {
			return msg
		}
		added = room.group.Members[len(room.group.Members)-1]
		return ""
	})
	if err != nil {
		splitHTTPErr(w, err)
		return
	}
	jsonOK(w, added)
}
