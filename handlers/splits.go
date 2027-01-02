package handlers

import (
	"fmt"
	"html/template"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"expense-matrix/db"
	"expense-matrix/middleware"
	"expense-matrix/models"
	"expense-matrix/services"
)

type SplitsHandler struct {
	DB              *db.DB
	Templates       *template.Template
	CurrencyService *services.CurrencyService
}

func NewSplitsHandler(database *db.DB, tmpl *template.Template, cs *services.CurrencyService) *SplitsHandler {
	return &SplitsHandler{DB: database, Templates: tmpl, CurrencyService: cs}
}

func (h *SplitsHandler) Show(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	username, _ := r.Context().Value(middleware.UsernameKey).(string)

	viewCtx := GetBaseContext(h.DB, h.CurrencyService, userID, username)

	rows, err := h.DB.Query(`
		SELECT id, person_name, COALESCE(group_name, ''), description, amount, currency, direction, status, due_date, strftime('%Y-%m-%d', created_at)
		FROM split_expenses
		WHERE user_id = ?
		ORDER BY CASE WHEN status = 'pending' THEN 0 ELSE 1 END, id DESC`, userID)

	type PersonBalance struct {
		Name    string
		Net     float64
		Pending int
		Items   []models.SplitExpense
	}
	type GroupSummary struct {
		Name    string
		Net     float64
		Pending int
		Items   []models.SplitExpense
	}

	var splits []models.SplitExpense
	var owedToMe, iOwe float64
	var pendingCount, settledCount int
	personMap := make(map[string]*PersonBalance)
	var personOrder []string
	groupMap := make(map[string]*GroupSummary)
	var groupOrder []string

	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sp models.SplitExpense
			if err := rows.Scan(&sp.ID, &sp.PersonName, &sp.GroupName, &sp.Description, &sp.Amount, &sp.Currency, &sp.Direction, &sp.Status, &sp.DueDate, &sp.CreatedAt); err == nil {
				splits = append(splits, sp)

				pKey := strings.ToLower(strings.TrimSpace(sp.PersonName))
				pb, ok := personMap[pKey]
				if !ok {
					pb = &PersonBalance{Name: sp.PersonName}
					personMap[pKey] = pb
					personOrder = append(personOrder, pKey)
				}
				pb.Items = append(pb.Items, sp)

				gLabel := strings.TrimSpace(sp.GroupName)
				if gLabel == "" {
					gLabel = "Non-group expenses"
				}
				gKey := strings.ToLower(gLabel)
				gs, gOk := groupMap[gKey]
				if !gOk {
					gs = &GroupSummary{Name: gLabel}
					groupMap[gKey] = gs
					groupOrder = append(groupOrder, gKey)
				}
				gs.Items = append(gs.Items, sp)

				if sp.Status == "pending" {
					pendingCount++
					pb.Pending++
					gs.Pending++
					if sp.Direction == "owed_to_me" {
						owedToMe += sp.Amount
						pb.Net += sp.Amount
						gs.Net += sp.Amount
					} else {
						iOwe += sp.Amount
						pb.Net -= sp.Amount
						gs.Net -= sp.Amount
					}
				} else {
					settledCount++
				}
			}
		}
	}

	var people []PersonBalance
	for _, k := range personOrder {
		people = append(people, *personMap[k])
	}
	var groups []GroupSummary
	for _, k := range groupOrder {
		groups = append(groups, *groupMap[k])
	}

	viewCtx["Title"] = "Splitwise Bills"
	viewCtx["ActivePage"] = "splits"
	viewCtx["Splits"] = splits
	viewCtx["People"] = people
	viewCtx["Groups"] = groups
	viewCtx["OwedToMe"] = owedToMe
	viewCtx["IOwe"] = iOwe
	viewCtx["NetSplitBalance"] = owedToMe - iOwe
	viewCtx["PendingCount"] = pendingCount
	viewCtx["SettledCount"] = settledCount
	viewCtx["FlashSuccess"] = r.URL.Query().Get("success")
	viewCtx["Error"] = r.URL.Query().Get("error")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = h.Templates.Execute(w, viewCtx)
}

// Add supports Splitwise-style single or multi-person splitting in one submission.
// Users can enter comma-separated friends (e.g. "Aarav, Priya, Rohan") and either split the total bill equally
// (with optional "include_me=1") or enter each person's exact share directly.
func (h *SplitsHandler) Add(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)

	rawPeople := strings.TrimSpace(r.FormValue("person_name"))
	groupName := strings.TrimSpace(r.FormValue("group_name"))
	desc := strings.TrimSpace(r.FormValue("description"))
	amt, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("amount")), 64)
	curr := strings.ToUpper(strings.TrimSpace(r.FormValue("currency")))
	dir := strings.TrimSpace(r.FormValue("direction"))
	due := strings.TrimSpace(r.FormValue("due_date"))
	splitMode := strings.TrimSpace(r.FormValue("split_mode")) // "equal" | "exact"
	includeMe := r.FormValue("include_me") == "1"

	// Parse comma-separated friend list
	var friends []string
	for _, part := range strings.Split(rawPeople, ",") {
		name := strings.TrimSpace(part)
		if name != "" {
			friends = append(friends, name)
		}
	}

	if len(friends) == 0 || desc == "" || err != nil || amt <= 0 {
		http.Redirect(w, r, "/splits?error=Please+enter+at+least+one+friend,+description,+and+positive+amount", http.StatusSeeOther)
		return
	}
	if curr == "" {
		curr = "INR"
	}
	if dir != "owed_to_me" && dir != "i_owe" {
		dir = "owed_to_me"
	}
	if due == "" {
		due = time.Now().AddDate(0, 0, 7).Format("2006-01-02")
	}

	baseTotal, _, _ := h.CurrencyService.Convert(amt, curr, "INR")

	perPersonAmt := baseTotal
	if splitMode == "equal" {
		divisor := float64(len(friends))
		if includeMe {
			divisor += 1.0
		}
		if divisor > 0 {
			perPersonAmt = math.Round((baseTotal/divisor)*100) / 100
		}
	}

	inserted := 0
	for _, friend := range friends {
		if _, dbErr := h.DB.Exec(`
			INSERT INTO split_expenses (user_id, person_name, group_name, description, amount, currency, direction, status, due_date)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
			userID, friend, groupName, desc, perPersonAmt, curr, dir, due,
		); dbErr == nil {
			inserted++
		}
	}

	if inserted == 0 {
		http.Redirect(w, r, "/splits?error=Failed+to+record+split+expense", http.StatusSeeOther)
		return
	}

	msg := "Split expense added"
	if inserted > 1 {
		msg = fmt.Sprintf("Split across %d friends (₹%.2f each)", inserted, perPersonAmt)
	}
	http.Redirect(w, r, "/splits?success="+strings.ReplaceAll(msg, " ", "+"), http.StatusSeeOther)
}

func (h *SplitsHandler) Settle(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	splitID, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil || splitID <= 0 {
		http.Redirect(w, r, "/splits?error=Invalid+split+ID", http.StatusSeeOther)
		return
	}

	var person, desc, dir string
	var amt float64
	if err := h.DB.QueryRow(`SELECT person_name, description, amount, direction FROM split_expenses WHERE id = ? AND user_id = ? AND status = 'pending'`, splitID, userID).Scan(&person, &desc, &amt, &dir); err == nil {
		_, _ = h.DB.Exec(`UPDATE split_expenses SET status = 'settled' WHERE id = ? AND user_id = ?`, splitID, userID)

		if r.FormValue("log_ledger") == "1" {
			h.logSettlementToLedger(userID, person, fmt.Sprintf("Split Settled: %s", desc), amt, dir)
		}
	}

	http.Redirect(w, r, "/splits?success=Split+marked+as+settled", http.StatusSeeOther)
}

// SettlePerson settles ALL open splits with a specific friend in 1 tap (Splitwise "Settle Up").
func (h *SplitsHandler) SettlePerson(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	person := strings.TrimSpace(r.FormValue("person_name"))
	if person == "" {
		http.Redirect(w, r, "/splits?error=Missing+friend+name", http.StatusSeeOther)
		return
	}

	rows, err := h.DB.Query(`SELECT amount, direction FROM split_expenses WHERE user_id = ? AND lower(person_name) = lower(?) AND status = 'pending'`, userID, person)
	var net float64
	var count int
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var amt float64
			var dir string
			if rows.Scan(&amt, &dir) == nil {
				count++
				if dir == "owed_to_me" {
					net += amt
				} else {
					net -= amt
				}
			}
		}
	}

	if count == 0 {
		http.Redirect(w, r, "/splits?success=Already+settled+up+with+"+strings.ReplaceAll(person, " ", "+"), http.StatusSeeOther)
		return
	}

	_, _ = h.DB.Exec(`UPDATE split_expenses SET status = 'settled' WHERE user_id = ? AND lower(person_name) = lower(?) AND status = 'pending'`, userID, person)

	if r.FormValue("log_ledger") == "1" && math.Abs(net) > 0.01 {
		dir := "owed_to_me"
		if net < 0 {
			dir = "i_owe"
		}
		h.logSettlementToLedger(userID, person, fmt.Sprintf("Settled %d shared bill(s) with %s", count, person), math.Abs(net), dir)
	}

	http.Redirect(w, r, fmt.Sprintf("/splits?success=Settled+up+with+%s", strings.ReplaceAll(person, " ", "+")), http.StatusSeeOther)
}

func (h *SplitsHandler) logSettlementToLedger(userID int64, person, desc string, amt float64, dir string) {
	catName := "Miscellaneous"
	if dir == "owed_to_me" {
		catName = "Salary & Income"
	}
	var catID int64
	_ = h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND name = ?`, userID, catName).Scan(&catID)
	if catID == 0 && dir == "owed_to_me" {
		_ = h.DB.QueryRow(`SELECT id FROM categories WHERE user_id = ? AND type = 'income' LIMIT 1`, userID).Scan(&catID)
	}
	var catPtr *int64
	if catID > 0 {
		catPtr = &catID
	}
	_, _ = h.DB.Exec(`
		INSERT INTO transactions (user_id, category_id, amount, original_amount, original_currency, exchange_rate, vendor, description, date, source, payment_method)
		VALUES (?, ?, ?, ?, 'INR', 1.0, ?, ?, ?, 'split_settle', 'UPI')`,
		userID, catPtr, amt, amt, person, desc, time.Now().Format("2006-01-02"),
	)
}

func (h *SplitsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	userID := r.Context().Value(middleware.UserIDKey).(int64)
	_, _ = h.DB.Exec(`DELETE FROM split_expenses WHERE id = ? AND user_id = ?`, r.FormValue("id"), userID)
	http.Redirect(w, r, "/splits?success=Split+entry+removed", http.StatusSeeOther)
}
