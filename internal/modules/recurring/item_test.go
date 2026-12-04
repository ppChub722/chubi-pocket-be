package recurring

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/ppChub722/chubi-pocket-be/internal/apidoc/apitest"
	"github.com/ppChub722/chubi-pocket-be/internal/modules/categories"
	"github.com/ppChub722/chubi-pocket-be/internal/modules/personal_debts"
	"github.com/ppChub722/chubi-pocket-be/internal/platform/testdb"
)

// do — a call as is (no 0.4.2 shim).
func (f *recFix) do(method, path, op string, body any, want int, out any) []byte {
	f.t.Helper()
	if body != nil && op != "" && (method == "POST" || method == "PUT") {
		apitest.ConformRequest(f.t, op, body)
	}
	status, raw := apitest.Do(f.t, f.r, method, "/api/v1"+path, body)
	if status != want {
		f.t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, want, raw)
	}
	if op != "" {
		apitest.Conform(f.t, op, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			f.t.Fatal(err)
		}
	}
	return raw
}

// seedCategories — the user's starter + system categories (debt rows with a wallet need them).
func (f *recFix) seedCategories() {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := categories.NewService(categories.NewStore(f.pool)).SeedForUser(f.ctx, tx, f.me); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *recFix) monthly(day int, start string, end map[string]any) map[string]any {
	sc := map[string]any{"freq": "monthly", "interval": 1, "month_days": []int{day}, "start_date": start}
	if end != nil {
		sc["end"] = end
	}
	return sc
}

// expenseRule — an expense rule from the wallet in the food category.
func (f *recFix) expenseRule(amount float64, schedule map[string]any) map[string]any {
	return map[string]any{"type": "expense", "category_id": f.food, "amount": amount,
		"source": map[string]any{"account_id": f.wallet}, "schedule": schedule}
}

// A person-paid rule (คนจ่ายแทน): each round = my expense without wallet money + my debt to that
// person, through one จ่ายแทน paper; the debt row belongs to the recurring.
func TestRecurringPaidByLine(t *testing.T) {
	f := newRecFix(t)
	before := f.balance()
	rule := map[string]any{"type": "expense", "category_id": f.food, "amount": 6000,
		"source": map[string]any{"paid_by": map[string]any{"person_name": "แฟน"}}, "schedule": f.monthly(f.today.Day(), f.day(0), nil)}
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ค่าเช่า", "rules": []any{rule}}, http.StatusCreated, &p)
	if p.Lines[0].PaidBy == nil || p.Lines[0].PaidBy.Name != "แฟน" || p.Lines[0].Source.AccountID != nil {
		t.Fatalf("rule = %+v", p.Lines[0])
	}
	var res ItemWriteResult
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{}, 200, &res)
	if res.Item.Status != StatusDone || res.Item.Transaction == nil {
		t.Fatalf("round = %+v", res.Item)
	}
	var (
		cat     *uuid.UUID
		account *uuid.UUID
	)
	if err := f.pool.QueryRow(f.ctx, `SELECT category_id, account_id FROM transactions WHERE id = $1`, res.Item.Transaction.ID).Scan(&cat, &account); err != nil {
		t.Fatal(err)
	}
	if cat == nil || *cat != f.food || account != nil || f.balance() != before {
		t.Errorf("my tx category %v account %v, balance %v → %v", cat, account, before, f.balance())
	}
	var (
		amount float64
		dir    string
		rec    *uuid.UUID
	)
	if err := f.pool.QueryRow(f.ctx, `SELECT amount::float8, direction, recurring_id FROM personal_debts WHERE user_id = $1 AND kind = 'debt'`,
		f.me).Scan(&amount, &dir, &rec); err != nil {
		t.Fatal(err)
	}
	if amount != 6000 || dir != "received" || rec == nil || *rec != p.ID {
		t.Errorf("debt = %v %s recurring %v", amount, dir, rec)
	}

	// a person can't pay an income for me
	bad := map[string]any{"name": "x", "rules": []any{map[string]any{"type": "income", "amount": 1,
		"source": map[string]any{"paid_by": map[string]any{"person_name": "a"}}, "schedule": f.monthly(1, f.day(0), nil)}}}
	if raw := f.do("POST", "/recurring", "createRecurring", bad, 400, nil); !contains(raw, "RECURRING_SOURCE_INVALID") {
		t.Errorf("paid_by income: %s", raw)
	}

	// deleting the recurring keeps its debt rows as general debts
	f.do("DELETE", "/recurring/"+p.ID.String(), "deleteRecurring", nil, 200, nil)
	_ = f.pool.QueryRow(f.ctx, `SELECT recurring_id FROM personal_debts WHERE user_id = $1 AND kind = 'debt'`, f.me).Scan(&rec)
	if rec != nil {
		t.Errorf("debt still tied to a deleted recurring")
	}
}

// planRule — an installment line: monthly on start's day, count rounds, with a plan.
// cardRule — a card installment line: a debt repayment to the card.
func (f *recFix) cardRule(card uuid.UUID) map[string]any {
	return map[string]any{"type": "debt", "debt_kind": "repayment", "debt_direction": "received", "category_id": f.food,
		"counterparty": map[string]any{"account_id": card}}
}

func (f *recFix) planRule(line map[string]any, start string, count int, plan map[string]any) map[string]any {
	day := f.today.Day()
	if d, err := parseDate(start); err == nil {
		day = d.Day()
	}
	line["schedule"] = f.monthly(day, start, map[string]any{"kind": "count", "count": count})
	line["plan"] = plan
	return line
}

// The plan preview: the installments of a plan, nothing saved.
func TestPlanPreview(t *testing.T) {
	f := newRecFix(t)
	var prev InstallmentList
	f.do("POST", "/recurring/plan-preview", "previewRecurringPlan", map[string]any{"principal": 10000, "count": 3,
		"start_date": f.day(0), "interest_method": "none"}, 200, &prev)
	if len(prev.Data) != 3 || prev.Data[0].Principal != 3333.33 || prev.Data[2].Principal != 3333.34 {
		t.Fatalf("preview = %+v", prev.Data)
	}
	var red InstallmentList
	f.do("POST", "/recurring/plan-preview", "previewRecurringPlan", map[string]any{"principal": 12000, "count": 12,
		"start_date": f.day(0), "interest_method": "reducing", "interest_rate": 12}, 200, &red)
	sum := 0.0
	for _, x := range red.Data {
		sum += x.Principal
	}
	if len(red.Data) != 12 || red.Data[0].Interest != 120 || round2(sum) != 12000 || red.Data[11].Interest >= red.Data[0].Interest {
		t.Errorf("reducing = %+v (principal %v)", red.Data, sum)
	}
	if raw := f.do("POST", "/recurring/plan-preview", "previewRecurringPlan", map[string]any{"principal": 1, "count": 0,
		"start_date": f.day(0), "interest_method": "none"}, 400, nil); !contains(raw, "PLAN_INVALID") {
		t.Errorf("bad plan: %s", raw)
	}
}

// A loan plan (2026-12-04: a plan on a recurring): a cash loan to a person — the opening row counts at
// once; each round collects its installment; a skipped round moves to the end; archiving closes it.
func TestLoanPlan(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	before := f.balance()
	start := f.today.AddDate(0, -1, 0)
	if start.Day() != f.today.Day() {
		t.Skip("month-end day clamps: the rounds would not line up with today")
	}
	rule := f.planRule(map[string]any{"type": "debt", "debt_kind": "repayment", "debt_direction": "paid",
		"counterparty": map[string]any{"person_name": "บอย"}, "source": map[string]any{"account_id": f.wallet}},
		start.Format(dateLayout), 5, map[string]any{"principal": 10000, "interest_method": "none", "origin": "cash",
			"opening_account_id": f.wallet})
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ให้ยืม", "rules": []any{rule}}, http.StatusCreated, &p)
	pl, ln := p.Plan, p.Lines[0]
	if pl == nil || pl.Count != 5 || pl.Done != 0 || len(pl.Due) != 2 || pl.LeftTotal != 10000 || pl.Creditor.Kind != "person" ||
		pl.Origin != "cash" || pl.Direction != "paid" || ln.AmountMode != "schedule" || ln.Action != ActionCollect {
		t.Fatalf("plan = %+v line %+v", pl, ln)
	}
	if f.balance() != before-10000 || ln.Counterparty == nil || ln.Counterparty.Net != 10000 {
		t.Errorf("the opening row: balance %v → %v, net %+v", before, f.balance(), ln.Counterparty)
	}
	// a round collects its installment (principal 2000 back)
	before = f.balance()
	var res ItemWriteResult
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+start.Format(dateLayout)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{}, 200, &res)
	f.do("GET", "/recurring/"+p.ID.String(), "getRecurring", nil, 200, &p)
	if p.Plan.Done != 1 || p.Plan.Chain[0].Status != "paid" || p.Lines[0].Counterparty.Net != 8000 || f.balance() != before+2000 {
		t.Errorf("after a round: chain %+v net %v balance %v → %v", p.Plan.Chain, p.Lines[0].Counterparty.Net, before, f.balance())
	}
	// ข้าม: round 2 moves to the end (a 6th round), the plan still adds up to its principal
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/skip", "skipRecurringOccurrence", nil, 200, nil)
	f.do("GET", "/recurring/"+p.ID.String(), "getRecurring", nil, 200, &p)
	left := 0.0
	for _, x := range p.Plan.Installments {
		if x.Status != "skipped" {
			left += x.Principal
		}
	}
	if len(p.Plan.Installments) != 6 || p.Plan.Chain[1].Status != "skipped" || p.Plan.Count != 5 || round2(left) != 10000 {
		t.Errorf("after skip: %+v", p.Plan.Installments)
	}
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/restore", "restoreRecurringOccurrence", nil, 200, nil)
	f.do("GET", "/recurring/"+p.ID.String(), "getRecurring", nil, 200, &p)
	if len(p.Plan.Installments) != 5 {
		t.Errorf("after restore: %d rounds", len(p.Plan.Installments))
	}
	// ปิดก่อนกำหนด = archive: nothing is left to pay
	f.do("POST", "/recurring/"+p.ID.String()+"/archive", "archiveRecurring", nil, 200, &p)
	if !p.Plan.Closed || p.Plan.LeftCount != 0 || p.Plan.Done != 1 {
		t.Errorf("closed plan = %+v", p.Plan)
	}
	// the debts page lists it
	var ov DebtsOverview
	f.do("GET", "/debts/overview", "getDebtsOverview", nil, 200, &ov)
	if len(ov.Plans) != 1 || ov.Plans[0].ID != p.ID || ov.Plans[0].RecurringID == nil {
		t.Errorf("overview plans = %+v", ov.Plans)
	}
}

// A purchase on credit from an institution, with interest: the full price is my expense today (a
// ledger-only debt row); a round books the principal back + ดอกเบี้ย as my expense.
func TestLoanPlanInterest(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	inst := uuid.New()
	f.exec(`INSERT INTO institutions (id, user_id, name, kind) VALUES ($1, $2, 'Toyota Leasing', 'finance')`, inst, f.me)
	before := f.balance()
	rule := f.planRule(map[string]any{"type": "debt", "debt_kind": "repayment", "debt_direction": "received", "category_id": f.food,
		"counterparty": map[string]any{"institution_id": inst}, "source": map[string]any{"account_id": f.wallet}},
		f.day(0), 12, map[string]any{"principal": 12000, "interest_method": "flat", "interest_rate": 10})
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ผ่อนรถ", "rules": []any{rule}}, http.StatusCreated, &p)
	pl := p.Plan
	if pl == nil || pl.Direction != "received" || pl.Origin != "purchase" || pl.Purchase == nil || pl.Purchase.Amount != 12000 ||
		pl.Creditor.Kind != "institution" || pl.Installments[0].Amount != 1100 || pl.Installments[0].Interest != 100 {
		t.Fatalf("plan = %+v", pl)
	}
	if f.balance() != before {
		t.Errorf("a purchase on credit moved my wallet: %v → %v", before, f.balance())
	}
	var res ItemWriteResult
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{}, 200, &res)
	var interest float64
	_ = f.pool.QueryRow(f.ctx, `SELECT COALESCE(SUM(t.amount), 0)::float8 FROM transactions t JOIN categories c ON c.id = t.category_id
		WHERE t.user_id = $1 AND c.system_kind = 'INTEREST_PAID'`, f.me).Scan(&interest)
	f.do("GET", "/recurring/"+p.ID.String(), "getRecurring", nil, 200, &p)
	if p.Plan.Done != 1 || interest != 100 || f.balance() != before-1100 || p.Plan.LeftPrincipal != 11000 {
		t.Errorf("after a round: done %d interest %v balance %v → %v left %v", p.Plan.Done, interest, before, f.balance(), p.Plan.LeftPrincipal)
	}
	// a plan is monthly with an end count
	bad := map[string]any{"type": "debt", "debt_kind": "repayment", "debt_direction": "received",
		"counterparty": map[string]any{"institution_id": inst}, "schedule": f.monthly(1, f.day(0), nil),
		"plan": map[string]any{"principal": 100, "interest_method": "none"}}
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "x", "rules": []any{bad}}, 400, nil)
}

// A card plan: a debt repayment to the card, no debt row; confirming a round is a transfer into
// the card (2026-12-04); the card's bill: a transfer rule into the card each round, asking its amount.
func TestCardPlanAndBill(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	card := testdb.Account(t, f.pool, f.me)
	f.exec(`UPDATE accounts SET type = 'credit_card', credit_limit = 50000, balance = 0 WHERE id = $1`, card)
	rule := f.planRule(f.cardRule(card), f.day(10), 12, map[string]any{"principal": 42000, "interest_method": "none"})
	var plan ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ผ่อนคอม", "rules": []any{rule}}, http.StatusCreated, &plan)
	if plan.Plan == nil || plan.Plan.Creditor.Kind != "card" || plan.Plan.Creditor.Account == nil || plan.Plan.Purchase != nil ||
		plan.Lines[0].Amount == nil || *plan.Lines[0].Amount != 3500 {
		t.Fatalf("card plan = %+v", plan.Plan)
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM personal_debts WHERE user_id = $1`, f.me).Scan(&n)
	if n != 0 {
		t.Errorf("a card plan wrote %d debt rows", n)
	}
	if len(plan.Touches) != 1 || plan.Touches[0].Kind != "card" || plan.Touches[0].ID != card {
		t.Errorf("touches = %+v", plan.Touches)
	}
	// a round confirmed from a wallet: a transfer into the card, the round paid
	var res ItemWriteResult
	before := f.balance()
	f.do("POST", "/recurring/"+plan.ID.String()+"/occurrences/"+f.day(10)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"account_id": f.wallet}, 200, &res)
	var cardIn float64
	_ = f.pool.QueryRow(f.ctx, `SELECT balance::float8 FROM accounts WHERE id = $1`, card).Scan(&cardIn)
	f.do("GET", "/recurring/"+plan.ID.String(), "getRecurring", nil, 200, &plan)
	if f.balance() != before-3500 || cardIn != 3500 || plan.Plan.Done != 1 || plan.Plan.LeftCount != 11 {
		t.Errorf("round paid: wallet %v → %v, card %v, done %d left %d", before, f.balance(), cardIn, plan.Plan.Done, plan.Plan.LeftCount)
	}
	// a plan on an expense line, or to a wallet that is not a card, is refused
	bad := f.planRule(map[string]any{"type": "expense", "category_id": f.food, "source": map[string]any{"account_id": card}},
		f.day(0), 3, map[string]any{"principal": 300, "interest_method": "none"})
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "x", "rules": []any{bad}}, 400, nil)
	bad = f.planRule(f.cardRule(f.wallet), f.day(0), 3, map[string]any{"principal": 300, "interest_method": "none"})
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "x", "rules": []any{bad}}, 400, nil)
	// the card's bill
	sched := f.monthly(f.today.Day(), f.day(0), nil)
	bill := map[string]any{"type": "transfer", "to_account_id": card, "amount_mode": "ask", "source": map[string]any{"account_id": f.wallet},
		"schedule": sched}
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "บิล KTC", "tracking_type": "credit_card", "rules": []any{bill}},
		http.StatusCreated, &p)
	if p.Lines[0].Action != ActionTransfer || p.Lines[0].AmountMode != AmountAsk || len(p.Touches) != 1 || p.Touches[0].Kind != "card" ||
		p.Lines[0].AutoAcceptOn {
		t.Fatalf("card bill = %+v lines %+v", p, p.Lines)
	}
	f.exec(`UPDATE accounts SET balance = 0 WHERE id = $1`, card)
	before = f.balance()
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"amount": 5595}, 200, &res)
	var cardBal float64
	_ = f.pool.QueryRow(f.ctx, `SELECT balance::float8 FROM accounts WHERE id = $1`, card).Scan(&cardBal)
	if f.balance() != before-5595 || cardBal != 5595 {
		t.Errorf("bill paid: wallet %v → %v, card %v", before, f.balance(), cardBal)
	}
}

// The card summary: last cycle's spending (a plan purchase left out) + the plan installments due in
// it; a bill rule round starts with what is left.
func TestCardSummaryAndPrefill(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	card := testdb.Account(t, f.pool, f.me)
	day := f.today.AddDate(0, 0, -1).Day() // the statement closed yesterday
	if day > 28 {
		t.Skip("month-end statement days clamp: covered by cardCycle")
	}
	f.exec(`UPDATE accounts SET type = 'credit_card', credit_limit = 50000, statement_date = $2 WHERE id = $1`, card, day)
	spend := map[string]any{"type": "expense", "account_id": card, "amount": 2095, "category_id": f.food, "date": f.day(-3)}
	f.do("POST", "/transactions", "createTransaction", spend, http.StatusCreated, nil)
	// rounds locked to the statement day: the first one on the statement that closed yesterday
	rule := f.planRule(f.cardRule(card), f.day(-2), 12, map[string]any{"principal": 42000, "interest_method": "none"})
	var plan ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ผ่อนคอม", "rules": []any{rule}}, http.StatusCreated, &plan)
	if plan.Plan == nil || plan.Plan.StartDate != f.day(-1) {
		t.Fatalf("plan start = %+v (want the statement day %s)", plan.Plan, f.day(-1))
	}
	var sm CardSummary
	f.do("GET", "/card-summaries/"+card.String(), "getCardSummary", nil, 200, &sm)
	if sm.Bill.Spending != 2095 || sm.Bill.Installments != 3500 || sm.Bill.Left != 5595 || len(sm.Plans) != 1 || sm.Unbilled != 38500 {
		t.Fatalf("summary = %+v bill %+v", sm, sm.Bill)
	}
	// the open cycle (today .. the next statement date): today's spending + the plan's 2nd installment
	now := map[string]any{"type": "expense", "account_id": card, "amount": 300, "category_id": f.food, "date": f.day(0)}
	f.do("POST", "/transactions", "createTransaction", now, http.StatusCreated, nil)
	f.do("GET", "/card-summaries/"+card.String(), "getCardSummary", nil, 200, &sm)
	if sm.Current.CycleStart != f.day(0) || sm.Current.Spending != 300 || sm.Current.Installments != 3500 || sm.Current.Total != 3800 ||
		len(sm.CurrentSpend) != 1 || sm.CurrentSpend[0].Amount != 300 || sm.CurrentSpend[0].Category == nil ||
		sm.CurrentSpend[0].Category.ID != f.food || sm.Upcoming != 0 {
		t.Fatalf("current = %+v spend %+v upcoming %v", sm.Current, sm.CurrentSpend, sm.Upcoming)
	}
	// the billed round confirmed today: one more payment of the closed bill (counted by its round)
	var paid ItemWriteResult
	f.do("POST", "/recurring/"+plan.ID.String()+"/occurrences/"+f.day(-1)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"account_id": f.wallet, "date": f.day(-1)}, 200, &paid)
	f.do("GET", "/card-summaries/"+card.String(), "getCardSummary", nil, 200, &sm)
	if sm.Bill.Paid != 3500 || sm.Bill.Left != 2095 || sm.Current.Paid != 0 {
		t.Fatalf("after the round: bill %+v current %+v", sm.Bill, sm.Current)
	}
	var list CardSummaryList
	f.do("GET", "/card-summaries", "listCardSummaries", nil, 200, &list)
	if len(list.Data) != 1 {
		t.Errorf("cards = %+v", list.Data)
	}
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "บิล KTC", "rules": []any{map[string]any{"type": "transfer",
		"to_account_id": card, "amount_mode": "ask", "source": map[string]any{"account_id": f.wallet},
		"schedule": f.monthly(f.today.Day(), f.day(0), nil)}}}, http.StatusCreated, &p)
	var res ItemWriteResult
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"bill_diff": map[string]any{"amount": 0, "category": "other"}}, 400, nil)
	// the actual bill was ฿200 more: booked on the card (asked, never automatic), the transfer as typed
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"amount": 2295, "bill_diff": map[string]any{"amount": 200, "category": "other"}}, 200, &res)
	var diffs int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM transactions WHERE account_id = $1 AND type = 'expense' AND amount = 200 AND date = $2`,
		card, f.day(0)).Scan(&diffs)
	if diffs != 1 {
		t.Errorf("bill difference expenses = %d, want 1", diffs)
	}
	f.do("GET", "/card-summaries/"+card.String(), "getCardSummary", nil, 200, &sm)
	if sm.Bill.Paid != 5795 || sm.Bill.Left != 0 || sm.RecurringID == nil || *sm.RecurringID != p.ID {
		t.Errorf("after paying the bill: %+v", sm.Bill)
	}
}

// A card plan shows while it has an installment not billed yet, or one in the last bill while that
// bill is not paid in full (a confirmed round has nothing left).
func TestPlanLeft(t *testing.T) {
	bill := CardBill{CycleStart: "2026-10-26", CycleEnd: "2026-11-25", Left: 26161.31}
	last := PlanView{Installments: []Installment{{Seq: 1, DueDate: "2026-11-25", Status: "due"}}} // billed
	more := PlanView{Installments: []Installment{{Seq: 1, DueDate: "2026-11-25", Status: "paid"}, {Seq: 2, DueDate: "2026-12-25", Status: "upcoming"}}}
	older := PlanView{Installments: []Installment{{Seq: 1, DueDate: "2026-10-25", Status: "due"}}}
	confirmed := PlanView{Installments: []Installment{{Seq: 1, DueDate: "2026-11-25", Status: "paid"}}}
	if planLeft(confirmed, bill) {
		t.Errorf("a confirmed round is left")
	}
	skipped := PlanView{Installments: []Installment{{Seq: 1, DueDate: "2026-11-25", Status: "skipped"}}}
	if !planLeft(last, bill) || !planLeft(more, bill) || planLeft(older, bill) || planLeft(skipped, bill) {
		t.Errorf("bill unpaid: last %v more %v older %v skipped %v", planLeft(last, bill), planLeft(more, bill),
			planLeft(older, bill), planLeft(skipped, bill))
	}
	bill.Left = 0
	if planLeft(last, bill) || !planLeft(more, bill) {
		t.Errorf("bill paid: last %v more %v", planLeft(last, bill), planLeft(more, bill))
	}
}

// ค่าไฟ as two recurrings (one template each since 2026-12-01): the partner pays the bill
// (paid_by: my expense + my debt) and "คืนแฟน" pays them back on the 1st (repay_paid_by via
// repays_id: a debt repayment of that round's amount, not an expense).
func TestRepayPaidBy(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	var p, back ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ค่าไฟ", "rules": []any{map[string]any{"type": "expense",
		"category_id": f.food, "amount_mode": "ask", "source": map[string]any{"paid_by": map[string]any{"person_name": "แฟน"}},
		"schedule": f.monthly(f.today.Day(), f.day(0), nil)}}}, http.StatusCreated, &p)
	partner := p.Lines[0].ID
	if p.Lines[0].Action != ActionPaidBy {
		t.Fatalf("paid_by rule = %+v", p.Lines[0])
	}
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "คืนแฟน", "rules": []any{map[string]any{"type": "expense",
		"repays_id": partner, "source": map[string]any{"account_id": f.wallet},
		"schedule": f.monthly(f.today.Day(), f.day(0), nil)}}}, http.StatusCreated, &back)
	if back.Lines[0].Action != ActionRepayPaidBy || back.Lines[0].RepaysRuleID == nil || back.Lines[0].AmountMode != "follow" {
		t.Fatalf("payback = %+v", back.Lines)
	}
	var res ItemWriteResult
	f.do("POST", "/recurring/"+p.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{"amount": 1150}, 200, &res)
	before := f.balance()
	f.do("POST", "/recurring/"+back.ID.String()+"/occurrences/"+f.day(0)+"/confirm", "confirmRecurringOccurrence",
		map[string]any{}, 200, &res)
	var expenses float64
	_ = f.pool.QueryRow(f.ctx, `SELECT COALESCE(SUM(t.amount), 0)::float8 FROM transactions t JOIN categories c ON c.id = t.category_id
		WHERE t.user_id = $1 AND t.type = 'expense' AND NOT c.is_system`, f.me).Scan(&expenses)
	if f.balance() != before-1150 || expenses != 1150 {
		t.Errorf("payback: wallet %v → %v, expenses %v (want 1150 once)", before, f.balance(), expenses)
	}
	// a payback needs a person-paid recurring
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "x", "rules": []any{map[string]any{"type": "expense",
		"repays_id": back.ID, "source": map[string]any{"account_id": f.wallet},
		"schedule": f.monthly(f.today.Day(), f.day(0), nil)}}}, 400, nil)
}

// The switches: a recurring without its own takes the user's defaults (the settings page's
// รายการประจำ row); an asked amount never auto-accepts.
func TestRuleSwitchDefaults(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	f.exec(`UPDATE users SET recurring_auto_accept_default = TRUE, recurring_notify_default = FALSE WHERE id = $1`, f.me)
	before := f.balance()
	var p, q ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ค่าน้ำ", "rules": []any{
		f.expenseRule(150, f.monthly(f.today.Day(), f.day(0), nil))}}, http.StatusCreated, &p)
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ค่าไฟ", "rules": []any{
		map[string]any{"type": "expense", "category_id": f.food, "amount_mode": "ask", "auto_accept": true, "notify": true,
			"source": map[string]any{"account_id": f.wallet}, "schedule": f.monthly(f.today.Day(), f.day(0), nil)}}}, http.StatusCreated, &q)
	if !p.Lines[0].AutoAcceptOn || p.Lines[0].NotifyOn || q.Lines[0].AutoAcceptOn || q.Lines[0].AutoAccept != nil || !q.Lines[0].NotifyOn {
		t.Fatalf("switches = %+v / %+v", p.Lines[0], q.Lines[0])
	}
	if f.balance() != before-150 || q.DueCount != 1 {
		t.Errorf("auto-accepted by default: balance %v → %v, due %d (the asked one waits)", before, f.balance(), q.DueCount)
	}
	// a round coming due later: one notice, from the asked one only (the other's notify is off)
	f.exec(`UPDATE recurrings SET due_notified_until = start_date - 1, auto_accepted_until = start_date WHERE id IN ($1, $2)`, p.ID, q.ID)
	if err := f.svc.DueCheck(f.ctx, f.me, ""); err != nil {
		t.Fatal(err)
	}
	if _, count := f.notices("recurring_due"); count != 1 {
		t.Errorf("notice count = %d, want 1 (the asked one's round)", count)
	}
}

// An asked person repayment fills the net only when it is the person's only rule; next to a fixed
// rule it shows the net as a hint (spec §2.1).
func TestPersonAskPrefill(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	day := f.day(-5)
	if _, err := f.debts.CreateEntry(f.ctx, f.me, "n:แฟน", personal_debts.CreateEntryRequest{Direction: "received", Amount: 3100,
		Date: &day}); err != nil {
		t.Fatal(err)
	}
	ask := map[string]any{"type": "debt", "counterparty": map[string]any{"person_name": "แฟน"}, "debt_direction": "received",
		"amount_mode": "ask", "source": map[string]any{"account_id": f.wallet}, "schedule": f.monthly(f.today.Day(), f.day(0), nil)}
	var p ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ค่าหาร", "rules": []any{ask}}, http.StatusCreated, &p)
	due := func() *float64 {
		var occ OccurrencesResult
		f.do("GET", "/recurring/"+p.ID.String()+"/occurrences", "listRecurringOccurrences", nil, 200, &occ)
		for _, o := range occ.Data {
			if o.Status == StatusDue {
				return o.Amount
			}
		}
		t.Fatalf("no due round: %+v", occ.Data)
		return nil
	}
	if a := due(); a == nil || *a != 3100 || p.Lines[0].PrefillHint != nil {
		t.Errorf("only rule: round %v hint %v", a, p.Lines[0].PrefillHint)
	}
	fixed := map[string]any{"type": "debt", "counterparty": map[string]any{"person_name": "แฟน"}, "debt_direction": "received",
		"amount": 1000, "source": map[string]any{"account_id": f.wallet}, "schedule": f.monthly(1, f.day(1), nil)}
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ผ่อนเงินยืม", "rules": []any{fixed}}, http.StatusCreated, nil)
	f.do("GET", "/recurring/"+p.ID.String(), "getRecurring", nil, 200, &p)
	if a := due(); a != nil || p.Lines[0].PrefillHint == nil || *p.Lines[0].PrefillHint != 3100 {
		t.Errorf("next to a fixed rule: round %v hint %v", a, p.Lines[0].PrefillHint)
	}
}

// Quick create "ผ่อน": an expense on a card + its installment recurring (a repayment to the card: the
// card is the creditor, no debt row) in one write.
func TestQuickCreateInstallment(t *testing.T) {
	f := newRecFix(t)
	card := f.wallet
	f.exec(`UPDATE accounts SET type = 'credit_card', credit_limit = 50000, statement_date = 25 WHERE id = $1`, card)
	body := map[string]any{"type": "expense", "account_id": card, "amount": 9000, "category_id": f.food, "date": f.day(0),
		"description": "ทีวี", "installment": map[string]any{"count": 3}}
	var res struct {
		InstallmentID *uuid.UUID `json:"installment_id"`
		Rows       []struct {
			Amount float64 `json:"amount"`
		} `json:"rows"`
	}
	f.do("POST", "/transactions", "createTransaction", body, http.StatusCreated, &res)
	if res.InstallmentID == nil || len(res.Rows) != 1 || res.Rows[0].Amount != 9000 {
		t.Fatalf("create = %+v", res)
	}
	var p ItemPage
	f.do("GET", "/recurring/"+res.InstallmentID.String(), "getRecurring", nil, 200, &p)
	pl := p.Plan
	if pl == nil || pl.Name != "ทีวี" || pl.Count != 3 || pl.Creditor.Kind != "card" || pl.Purchase == nil || pl.StartDate[8:] != "25" ||
		p.TrackingType != "installment" || p.Lines[0].Type != TypeDebt {
		t.Fatalf("plan = %+v", pl)
	}
	// the card bill leaves the purchase out: its rounds are billed instead
	var sm CardSummary
	f.do("GET", "/card-summaries/"+card.String(), "getCardSummary", nil, 200, &sm)
	if sm.Current.Spending != 0 || len(sm.Plans) != 1 || sm.Plans[0].ID != p.ID {
		t.Errorf("card summary = current %+v plans %d", sm.Current, len(sm.Plans))
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT COUNT(*) FROM personal_debts WHERE user_id = $1`, f.me).Scan(&n)
	if n != 0 {
		t.Errorf("%d debt rows: the card holds the debt", n)
	}
	body["installment"] = map[string]any{"count": 0}
	if raw := f.do("POST", "/transactions", "createTransaction", body, 400, nil); !contains(raw, "PLAN_INVALID") {
		t.Errorf("bad count: %s", raw)
	}
}

// One call per page (2026-12-03): the debts page's overview keys each recurring by the card it
// touches and lists the plans; the recurring page's month list carries the due rows with with_due=true.
func TestPageBoxes(t *testing.T) {
	f := newRecFix(t)
	f.seedCategories()
	card := testdb.Account(t, f.pool, f.me)
	f.exec(`UPDATE accounts SET type = 'credit_card', credit_limit = 50000, statement_date = 1 WHERE id = $1`, card)
	rule := f.planRule(f.cardRule(card), f.day(-2), 12, map[string]any{"principal": 12000, "interest_method": "none"})
	var pl ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "ผ่อนคอม", "rules": []any{rule}}, http.StatusCreated, &pl)
	var bill ItemPage
	f.do("POST", "/recurring", "createRecurring", map[string]any{"name": "บิล KTC", "rules": []any{map[string]any{"type": "transfer",
		"to_account_id": card, "amount": 500, "source": map[string]any{"account_id": f.wallet},
		"schedule": f.monthly(f.today.Day(), f.day(-31), nil)}}}, http.StatusCreated, &bill)

	var ov DebtsOverview
	f.do("GET", "/debts/overview", "getDebtsOverview", nil, 200, &ov)
	if len(ov.Plans) != 1 || len(ov.Cards) != 1 {
		t.Fatalf("overview plans %d cards %d", len(ov.Plans), len(ov.Cards))
	}
	found := false
	for _, r := range ov.Recurrings["card:"+card.String()] {
		if r.ID == bill.ID {
			found = true
			// the row carries its kind (it read as an expense without it, 2026-12-03)
			if r.Type != "transfer" {
				t.Errorf("row type = %q", r.Type)
			}
		}
	}
	if !found {
		t.Errorf("card key misses the bill recurring: %+v", ov.Recurrings)
	}

	if ov.Plans[0].ID != pl.ID {
		t.Errorf("overview plan = %+v", ov.Plans[0])
	}

	// the wallet page's boxes (wired into GET /accounts/:id?include=boxes in main)
	box, cardSum, err := f.svc.WalletBoxes(f.ctx, f.me, card, true, "")
	if err != nil || cardSum == nil {
		t.Fatalf("wallet boxes: card %v err %v", cardSum, err)
	}
	if b := box.(*Box); len(b.Recurrings) == 0 || b.Recurrings[0].ID != bill.ID {
		t.Errorf("wallet box = %+v", b.Recurrings)
	}
	if _, cardSum, _ = f.svc.WalletBoxes(f.ctx, f.me, f.wallet, false, ""); cardSum != nil {
		t.Errorf("a cash wallet got a card bill")
	}
	plans, _, err := f.svc.PersonBoxes(f.ctx, f.me, "c:"+uuid.NewString(), "")
	if err != nil || len(plans.([]PlanView)) != 0 {
		t.Errorf("a stranger's plans = %v err %v", plans, err)
	}

	var month ItemList
	f.do("GET", "/recurring-items?month="+f.today.Format("2006-01")+"&with_due=true", "listRecurringItems", nil, 200, &month)
	dueOnly := 0
	for _, it := range month.Due {
		if it.Status == StatusDue {
			dueOnly++
		}
	}
	if dueOnly == 0 {
		t.Errorf("with_due: no due row (the bill round of last month is due): %+v", month.Due)
	}
}
