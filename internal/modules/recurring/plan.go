package recurring

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ppChub722/chubi-pocket-be/internal/modules/categories"
	"github.com/ppChub722/chubi-pocket-be/internal/modules/personal_debts"
	"github.com/ppChub722/chubi-pocket-be/internal/modules/transactions"
	"github.com/ppChub722/chubi-pocket-be/internal/platform/apierr"
	"github.com/ppChub722/chubi-pocket-be/internal/shared"
)

// Installment plans (2026-12-04: the debt plans of 0.4.3 merged into recurrings, owner "recurrings
// เดิมทีมันก็คือเรื่องการ plan อยู่แล้ว"). An installment is a recurring carrying a plan: Principal,
// InterestMethod (none / flat / reducing / fixed) and InterestRate. Its rounds are the recurring's
// own rounds (monthly, end = count); each round's principal and interest are worked out from the
// plan, a skipped round moves to the end (the end grows by one).
//
// A card plan is a debt repayment to the card / PayLater wallet (owner 2026-12-04: "การผ่อนบัตร มันก็คือ
// recurring จ่ายหนี้"): the card holds the debt (its purchase is an expense on it), the rounds fall on
// its statement day and feed its bill; confirming a round is a transfer into the card, counted as paid
// like any payment ("มันก็เหมือนกับการจ่ายหลายครั้ง"). A loan is a debt repayment to its institution /
// person: confirming a round books the repayment (the principal) and the interest (an expense in the
// system category ดอกเบี้ย).

var (
	ErrPlanInvalid         = errors.New("the plan is invalid")
	ErrInstallmentNotFound = errors.New("no such installment on this plan")
)

func planInvalid(field, code string) error {
	return apierr.Wrap(ErrPlanInvalid, "invalid plan", apierr.Field("plan."+field, code))
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// addMonths — the same day n months on (31 = the month's last day).
func addMonths(d time.Time, n int) time.Time {
	first := time.Date(d.Year(), d.Month()+time.Month(n), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	day := d.Day()
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// PlanInput — POST /recurring/plan-preview: a plan worked out, nothing saved.
type PlanInput struct {
	Principal         float64  `json:"principal"`
	Count             int      `json:"count"`
	StartDate         string   `json:"start_date"`
	InterestMethod    string   `json:"interest_method"`
	InterestRate      *float64 `json:"interest_rate"`
	InstallmentAmount *float64 `json:"installment_amount"` // fixed: the lender's installment
}

// LinePlanInput — the plan of an installment line (rules[].plan); the round count is the schedule's
// end count, the first round its start date, the installment amount its amount (fixed only).
type LinePlanInput struct {
	Principal      float64  `json:"principal"`
	InterestMethod string   `json:"interest_method"`
	InterestRate   *float64 `json:"interest_rate"`
	Origin         *string  `json:"origin"` // purchase (default) | cash
	// OpeningAccountID / OpeningDate — on create, a loan's opening debt: a cash loan's money in that
	// wallet (absent = ledger only); a purchase's full price as an expense from it. Date default today.
	OpeningAccountID *uuid.UUID `json:"opening_account_id"`
	OpeningDate      *string    `json:"opening_date"`
}

// computeInstallments — the installments of a plan input (validated).
func computeInstallments(in *PlanInput) ([]Installment, time.Time, error) {
	if in.Principal <= 0 {
		return nil, time.Time{}, planInvalid("principal", apierr.FieldInvalid)
	}
	if in.Count < 1 || in.Count > 600 {
		return nil, time.Time{}, planInvalid("count", apierr.FieldInvalid)
	}
	start, err := parseDate(in.StartDate)
	if err != nil {
		return nil, time.Time{}, planInvalid("start_date", apierr.FieldInvalid)
	}
	rate := 0.0
	if in.InterestRate != nil {
		if *in.InterestRate < 0 || *in.InterestRate > 1000 {
			return nil, time.Time{}, planInvalid("interest_rate", apierr.FieldInvalid)
		}
		rate = *in.InterestRate
	}
	n, p := in.Count, round2(in.Principal)
	out := make([]Installment, n)
	for i := range out {
		out[i] = Installment{Seq: i + 1, DueDate: addMonths(start, i).Format(dateLayout), Status: "upcoming"}
	}
	// principal split evenly, the last one takes the rounding
	even := func() {
		per := round2(p / float64(n))
		for i := range out {
			out[i].Principal = per
		}
		out[n-1].Principal = round2(p - per*float64(n-1))
	}
	switch in.InterestMethod {
	case "none":
		even()
	case "flat": // annual flat rate on the full principal
		if in.InterestRate == nil {
			return nil, time.Time{}, planInvalid("interest_rate", apierr.FieldRequired)
		}
		even()
		total := round2(p * rate / 100 * float64(n) / 12)
		per := round2(total / float64(n))
		for i := range out {
			out[i].Interest = per
		}
		out[n-1].Interest = round2(total - per*float64(n-1))
	case "reducing": // annual rate on the balance left, equal payments
		if in.InterestRate == nil {
			return nil, time.Time{}, planInvalid("interest_rate", apierr.FieldRequired)
		}
		r := rate / 100 / 12
		pay := p / float64(n)
		if r > 0 {
			pay = p * r / (1 - math.Pow(1+r, -float64(n)))
		}
		pay = round2(pay)
		bal := p
		for i := range out {
			in := round2(bal * r)
			pr := round2(pay - in)
			if i == n-1 || pr > bal {
				pr = round2(bal)
			}
			out[i].Interest, out[i].Principal = in, pr
			bal = round2(bal - pr)
		}
	case "fixed": // the lender's installment: what is above the principal is interest
		if in.InstallmentAmount == nil || *in.InstallmentAmount <= 0 {
			return nil, time.Time{}, planInvalid("installment_amount", apierr.FieldRequired)
		}
		amt := round2(*in.InstallmentAmount)
		total := round2(amt*float64(n) - p)
		if total < 0 {
			return nil, time.Time{}, planInvalid("installment_amount", apierr.FieldInvalid)
		}
		even()
		for i := range out {
			out[i].Interest = round2(amt - out[i].Principal)
		}
		if out[n-1].Interest < 0 {
			out[n-1].Interest = 0
		}
	default:
		return nil, time.Time{}, planInvalid("interest_method", apierr.FieldInvalid)
	}
	for i := range out {
		out[i].Amount = round2(out[i].Principal + out[i].Interest)
	}
	return out, start, nil
}

// PlanPreview — POST /recurring/plan-preview: the installments of a plan, nothing saved.
func (s *Service) PlanPreview(in PlanInput) (*InstallmentList, error) {
	rows, _, err := computeInstallments(&in)
	if err != nil {
		return nil, err
	}
	return &InstallmentList{Data: rows}, nil
}

type InstallmentList struct {
	Data []Installment `json:"data"`
}

// ---- the plan on a rule ----

// isPlan — an installment recurring with a plan.
func (r *Rule) isPlan() bool { return r.Principal != nil && r.InterestMethod != nil }

// debtSide — the plan debt's side: received = I owe (a loan rule stores its repayment's way back).
func (r *Rule) debtSide() string {
	if r.DebtDirection != nil && *r.DebtDirection == "received" {
		return "paid"
	}
	return "received"
}

// isCardRepay — a debt repayment to a card / PayLater wallet (to_account_id): a card installment.
func (r *Rule) isCardRepay() bool { return r.Type == typeDebt && r.ToAccountID != nil }

// isCardPlan — a card / PayLater installment with its plan.
func (r *Rule) isCardPlan() bool { return r.isPlan() && r.isCardRepay() }

// lockCardScheduleTx — a card installment's rounds fall on the card's statement day: monthly on it,
// from the first statement date on or after the start (a card without one keeps the schedule).
func lockCardScheduleTx(ctx context.Context, tx pgx.Tx, r *Rule) error {
	var st *int16
	if err := tx.QueryRow(ctx, `SELECT statement_date FROM accounts WHERE id = $1`, *r.ToAccountID).Scan(&st); err != nil {
		return err
	}
	if st == nil {
		return nil
	}
	day := int(*st)
	first := clampDay(r.StartDate.Year(), r.StartDate.Month(), day)
	if first.Before(r.StartDate) {
		first = clampDay(r.StartDate.Year(), r.StartDate.Month()+1, day)
	}
	if r.Freq == "monthly" && r.Interval == 1 && r.StartDate.Equal(first) && len(r.MonthDays) == 1 && r.MonthDays[0] == day {
		return nil
	}
	r.StartDate, r.Freq, r.Interval, r.MonthlyMode, r.MonthDays = first, "monthly", 1, ptr("day"), []int{day}
	r.Weekdays, r.Months, r.MonthNth, r.MonthWeekday, r.Dates = nil, nil, nil, nil, nil
	r.GeneratedUntil, r.TotalCount = nil, nil
	return nil
}

func (r *Rule) planInput(count int) *PlanInput {
	in := &PlanInput{Principal: *r.Principal, Count: count, StartDate: r.StartDate.Format(dateLayout),
		InterestMethod: *r.InterestMethod, InterestRate: r.InterestRate}
	if *r.InterestMethod == "fixed" {
		in.InstallmentAmount = &r.Amount
	}
	return in
}

// applyPlanInputTx — a line's plan onto r (after its schedule, kind and wallet are set): checked,
// its first installment becomes the rule's amount (fixed: the amount sent is the installment).
func applyPlanInputTx(ctx context.Context, tx pgx.Tx, r *Rule, in *LinePlanInput) error {
	r.Principal, r.InterestMethod, r.InterestRate, r.Origin = nil, nil, nil, nil
	if in == nil {
		return nil
	}
	if r.Freq != "monthly" || r.EndKind != "count" || r.EndCount == nil {
		return planInvalid("schedule", apierr.FieldInvalid) // a plan is monthly, so many rounds
	}
	// a repayment: a loan to its institution / person, a card installment to its card
	if r.Type != TypeDebt {
		return planInvalid("type", apierr.FieldInvalid)
	}
	if r.DebtKind == nil || *r.DebtKind != DebtKindRepayment {
		return planInvalid("debt_kind", apierr.FieldInvalid)
	}
	origin := "purchase"
	if in.Origin != nil {
		if *in.Origin != "purchase" && *in.Origin != "cash" {
			return planInvalid("origin", apierr.FieldInvalid)
		}
		origin = *in.Origin
	}
	method := in.InterestMethod
	r.Principal, r.InterestMethod, r.InterestRate, r.Origin = ptr(round2(in.Principal)), &method, in.InterestRate, &origin
	rows, _, err := computeInstallments(r.planInput(*r.EndCount))
	if err != nil {
		r.Principal, r.InterestMethod, r.InterestRate, r.Origin = nil, nil, nil, nil
		return err
	}
	if method != "fixed" {
		r.Amount = rows[0].Amount
	}
	r.AmountMode = AmountFixed
	if r.StartDate.Before(r.TrackedFrom) { // a plan's rounds are owed from its first one
		r.TrackedFrom = r.StartDate
	}
	return nil
}

// loadPlan — r's rounds as installments (in order) and r.planRounds by slot: the plan worked out over
// the rounds not skipped, each round's status from its stored row. Nothing for a rule without a plan.
func (s *Service) loadPlan(ctx context.Context, q shared.Querier, userID uuid.UUID, r *Rule, today time.Time) ([]Installment, error) {
	return loadPlan(ctx, q, userID, r, today)
}

func loadPlan(ctx context.Context, q shared.Querier, userID uuid.UUID, r *Rule, today time.Time) ([]Installment, error) {
	rows, err := loadPlanRaw(ctx, q, userID, r, today)
	if err != nil || !r.isCardPlan() {
		return rows, err
	}
	// a card installment: a round on or before today is paid once the bill holding it is paid in full
	st, err := cardBillStateOf(ctx, q, userID, *r.ToAccountID, today)
	if err != nil {
		return nil, err
	}
	for i, x := range rows {
		if x.Status == "due" && st.paidOn(x.DueDate) {
			rows[i].Status = "paid"
			r.planRounds[x.DueDate] = rows[i]
		}
	}
	return rows, nil
}

// loadPlanRaw — loadPlan without the card bills (a stored row's status, else the date's).
func loadPlanRaw(ctx context.Context, q shared.Querier, userID uuid.UUID, r *Rule, today time.Time) ([]Installment, error) {
	if !r.isPlan() {
		return nil, nil
	}
	if r.GeneratedUntil == nil {
		_ = r.Spec.Limits(r.StartDate)
	}
	r.planRounds = map[string]Installment{}
	if r.GeneratedUntil == nil {
		return []Installment{}, nil
	}
	stored, err := storedRowsOf(ctx, q, userID, []uuid.UUID{r.ID}, nil, nil)
	if err != nil {
		return nil, err
	}
	bySlot := map[string]*itemRow{}
	for _, it := range stored {
		k := it.Date
		if it.Slot != nil {
			k = *it.Slot
		}
		bySlot[k.Format(dateLayout)] = it
	}
	slots := r.Spec.Between(r.StartDate, *r.GeneratedUntil)
	open := 0
	for _, d := range slots {
		if it := bySlot[d.Format(dateLayout)]; it == nil || !it.Archived {
			open++
		}
	}
	var plan []Installment
	if open > 0 {
		if plan, _, err = computeInstallments(r.planInput(open)); err != nil {
			return nil, err
		}
	}
	out := make([]Installment, 0, len(slots))
	k := 0
	for i, d := range slots {
		key := d.Format(dateLayout)
		x := Installment{Seq: i + 1, DueDate: key}
		it := bySlot[key]
		switch {
		case it != nil && it.Archived:
			x.Status = "skipped"
		default:
			p := plan[k]
			k++
			x.Amount, x.Principal, x.Interest = p.Amount, p.Principal, p.Interest
			if it != nil && it.Edited && it.Draft.Amount != nil { // an edited round: the interest stays
				x.Amount, x.Edited = round2(*it.Draft.Amount), true
				if x.Interest > x.Amount {
					x.Interest = x.Amount
				}
				x.Principal = round2(x.Amount - x.Interest)
			}
			switch {
			case it != nil && (it.filled() || it.ClearedAt != nil):
				x.Status = "paid"
				if it.ProducedAt != nil {
					x.PaidAt = it.ProducedAt
				} else {
					x.PaidAt = it.ClearedAt
				}
				x.PersonalDebtID = it.DebtEntryID
			case !d.After(today):
				x.Status = "due"
			default:
				x.Status = "upcoming"
			}
		}
		r.planRounds[key] = x
		out = append(out, x)
	}
	return out, nil
}

// planCreditor — the plan's creditor, page-ready: the card of a card plan, else the line's
// institution / person.
func planCreditor(ctx context.Context, q shared.Querier, userID uuid.UUID, r *Rule) (Counterparty, error) {
	c := Counterparty{}
	switch {
	case r.isCardRepay():
		c.Kind, c.Name = "card", derefStr(r.PersonName)
		refs, err := shared.LoadAccountRefs(ctx, q, []uuid.UUID{*r.ToAccountID})
		if err != nil {
			return c, err
		}
		if a, ok := refs[*r.ToAccountID]; ok {
			c.Account, c.Name = &a, a.Name
		}
	case r.InstitutionID != nil:
		c.Kind, c.Key = "institution", shared.InstitutionKey(*r.InstitutionID)
		refs, err := shared.LoadInstitutionRefs(ctx, q, []uuid.UUID{*r.InstitutionID})
		if err != nil {
			return c, err
		}
		if x, ok := refs[*r.InstitutionID]; ok {
			c.Institution, c.Name = &x, x.Name
		}
	default:
		name := derefStr(r.PersonName)
		c.Kind, c.Key = "person", shared.DebtKey(r.ContactID, name)
		pr := shared.NamePerson(name)
		if r.ContactID != nil {
			persons, err := shared.LoadPersons(ctx, q, userID, []uuid.UUID{*r.ContactID})
			if err != nil {
				return c, err
			}
			pr = shared.ResolvePerson(persons, shared.PersonKey{ContactID: r.ContactID, Snapshot: name})
		}
		c.Person, c.Name = &pr, pr.Name
	}
	return c, nil
}

// planView — r's plan, page-ready: its numbers over the rounds, its creditor and purchase, every
// round. nil for a rule without a plan.
func (s *Service) planView(ctx context.Context, q shared.Querier, userID uuid.UUID, r *Rule, today time.Time) (*PlanView, error) {
	if !r.isPlan() {
		return nil, nil
	}
	rows, err := s.loadPlan(ctx, q, userID, r, today)
	if err != nil {
		return nil, err
	}
	dir := r.debtSide()
	origin := "purchase"
	if r.Origin != nil {
		origin = *r.Origin
	}
	v := &PlanView{ID: r.ID, Name: r.Name, Description: r.Description, Note: r.Note, Direction: dir, Origin: origin,
		Principal: *r.Principal, StartDate: r.StartDate.Format(dateLayout), InterestMethod: *r.InterestMethod,
		InterestRate: r.InterestRate, Closed: r.Status == "archived", RecurringID: &r.ID, Due: []Installment{},
		Chain: []InstallmentStatus{}, Installments: rows, CreatedAt: r.CreatedAt}
	if *r.InterestMethod == "fixed" {
		v.InstallmentAmount = ptr(r.Amount)
	}
	if v.Creditor, err = planCreditor(ctx, q, userID, r); err != nil {
		return nil, err
	}
	if r.isCardPlan() && r.CategoryID != nil {
		v.CategoryID = r.CategoryID
		refs, err := shared.LoadCategoryRefs(ctx, q, []uuid.UUID{*r.CategoryID})
		if err != nil {
			return nil, err
		}
		if c, ok := refs[*r.CategoryID]; ok {
			v.Category = &c
		}
	}
	if r.PurchaseTransactionID != nil {
		if v.Purchase, err = loadPurchase(ctx, q, userID, *r.PurchaseTransactionID); err != nil {
			return nil, err
		}
	}
	for i := range rows {
		x := rows[i]
		v.Chain = append(v.Chain, InstallmentStatus{Seq: x.Seq, Status: x.Status})
		v.LastDate = x.DueDate
		switch x.Status {
		case "paid":
			v.Count++
			v.Done++
			v.PaidPrincipal += x.Principal
			v.PaidTotal += x.Amount
		case "skipped":
		default:
			v.Count++
			v.LeftCount++
			v.LeftPrincipal += x.Principal
			v.LeftInterest += x.Interest
			if x.Status == "due" {
				v.Due = append(v.Due, x)
			} else if v.Next == nil {
				n := x
				v.Next = &n
			}
		}
	}
	if v.Closed { // ปิดก่อนกำหนด: what was not paid is left out
		v.LeftCount, v.LeftPrincipal, v.LeftInterest, v.Due, v.Next = 0, 0, 0, []Installment{}, nil
	}
	if len(v.Due) > 0 {
		n := v.Due[0]
		v.Next = &n
	}
	v.PaidPrincipal, v.LeftPrincipal, v.LeftInterest = round2(v.PaidPrincipal), round2(v.LeftPrincipal), round2(v.LeftInterest)
	v.LeftTotal, v.PaidTotal = round2(v.LeftPrincipal+v.LeftInterest), round2(v.PaidTotal)
	return v, nil
}

// planViews — the plan of each rule with one (open first, then newest).
func (s *Service) planViews(ctx context.Context, userID uuid.UUID, rules []*Rule, today time.Time) ([]PlanView, error) {
	ctx = withCardBills(ctx)
	out := []PlanView{}
	for _, r := range rules {
		v, err := s.planView(ctx, s.db, userID, r, today)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

// planRules — my installment recurrings with a plan (card nil = all; else the plans on that card).
func (s *Service) planRules(ctx context.Context, userID uuid.UUID, card *uuid.UUID) ([]*Rule, error) {
	return planRulesOf(ctx, s.db, userID, card)
}

func planRulesOf(ctx context.Context, q shared.Querier, userID uuid.UUID, card *uuid.UUID) ([]*Rule, error) {
	rows, err := q.Query(ctx, `SELECT `+ruleColumns+` FROM recurrings WHERE user_id = $1 AND principal IS NOT NULL
		AND ($2::uuid IS NULL OR (type = 'debt' AND to_account_id = $2))
		ORDER BY status = 'archived', created_at DESC, id`, userID, card)
	if err != nil {
		return nil, fmt.Errorf("plans: %w", err)
	}
	defer rows.Close()
	var out []*Rule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// cardPlanRounds — the rounds of the live plans on card (skipped ones aside), with their plan, as of
// today (their amounts and dates: a bill's rows; statuses as stored, not from the bills).
func cardPlanRounds(ctx context.Context, q shared.Querier, userID, card uuid.UUID, today time.Time) ([]billRound, []*Rule, error) {
	rules, err := planRulesOf(ctx, q, userID, &card)
	if err != nil {
		return nil, nil, err
	}
	var out []billRound
	for _, r := range rules {
		if r.Status == "archived" {
			continue
		}
		rows, err := loadPlanRaw(ctx, q, userID, r, today)
		if err != nil {
			return nil, nil, err
		}
		for _, x := range rows {
			if x.Status != "skipped" {
				out = append(out, billRound{Installment: x, id: r.ID, name: r.Name, count: len(rows)})
			}
		}
	}
	return out, rules, nil
}

// ---- opening ----

// planOpeningTx — a new loan's opening debt (a card plan has none: the card holds it): the debt row
// of the principal; a cash loan with its wallet transaction, a purchase on credit with its
// full-price expense.
func (s *Service) planOpeningTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID, r *Rule, in *LinePlanInput, today time.Time) ([]uuid.UUID, error) {
	if in == nil || r.isCardPlan() || s.debts == nil {
		return nil, nil
	}
	date := today.Format(dateLayout)
	if in.OpeningDate != nil {
		if _, err := parseDate(*in.OpeningDate); err != nil {
			return nil, planInvalid("opening_date", apierr.FieldInvalid)
		}
		date = *in.OpeningDate
	}
	entry := personal_debts.EntryInput{Kind: personal_debts.KindDebt, Direction: r.debtSide(), ContactID: r.ContactID,
		PersonName: derefStr(r.PersonName), InstitutionID: r.InstitutionID, Amount: *r.Principal, Date: date,
		Description: &r.Name, RecurringID: &r.ID}
	var touched []uuid.UUID
	switch {
	case r.Origin != nil && *r.Origin == "cash":
		if in.OpeningAccountID != nil {
			entry.CreateTransaction, entry.AccountID = true, in.OpeningAccountID
			touched = append(touched, *in.OpeningAccountID)
		}
	case in.OpeningAccountID != nil:
		return nil, planInvalid("opening_account_id", apierr.FieldInvalid) // the lender paid: no wallet of mine moves
	default:
		res, err := s.txs.CreateInTx(ctx, tx, userID, transactions.CreateRequest{Type: transactions.TypeExpense,
			Amount: *r.Principal, CategoryID: r.CategoryID, Date: date, Description: &r.Name})
		if err != nil {
			return nil, err
		}
		if d, ok := res.(*transactions.TransactionDetail); ok {
			r.PurchaseTransactionID = &d.ID
			if _, err := tx.Exec(ctx, `UPDATE recurrings SET purchase_transaction_id = $2 WHERE id = $1`, r.ID, d.ID); err != nil {
				return nil, err
			}
		}
	}
	if _, _, err := s.debts.CreateEntryTx(ctx, tx, userID, entry); err != nil {
		return nil, err
	}
	return touched, nil
}

// ---- skip ----

// planSkipTx — a plan round skipped (or its skip undone): the end moves by one so the plan still
// counts its rounds (a skipped round moves to the end, owner 2026-11-23).
func planSkipTx(ctx context.Context, tx pgx.Tx, r *Rule, by int, today time.Time) error {
	if !r.isPlan() || r.EndCount == nil {
		return nil
	}
	n := *r.EndCount + by
	if n < 1 {
		return ErrInvalidTransition
	}
	r.EndCount, r.GeneratedUntil, r.TotalCount = &n, nil, nil
	if err := r.limits(today); err != nil {
		return err
	}
	return saveRuleTx(ctx, tx, r)
}

// ---- paying ----

// planPayment — what paying one installment booked.
type planPayment struct {
	Seq      int
	EntryID  *uuid.UUID // the repayment row (nil when the installment had no principal)
	Amount   float64    // principal + interest
	Interest float64
	Touched  []uuid.UUID
}

// payPlanRoundTx — the loan round at slot paid: a repayment row of its principal (with its wallet
// transaction when accountID is set) and, with a wallet, its interest as a ดอกเบี้ย transaction (an
// expense when I owe, an income when they owe me). amount — the round's amount when typed.
func (s *Service) payPlanRoundTx(ctx context.Context, tx pgx.Tx, r *Rule, slot time.Time, amount *float64, accountID *uuid.UUID,
	when time.Time, desc *string, today time.Time) (*planPayment, error) {
	if r.isCardPlan() || s.debts == nil {
		return nil, ErrInvalidTransition
	}
	if r.planRounds == nil {
		if _, err := s.loadPlan(ctx, tx, r.UserID, r, today); err != nil {
			return nil, err
		}
	}
	x, ok := r.planRounds[slot.Format(dateLayout)]
	if !ok || x.Status == "skipped" {
		return nil, ErrInstallmentNotFound
	}
	if x.Status == "paid" {
		return nil, ErrAlreadyRecorded
	}
	pay := planPayment{Seq: x.Seq, Amount: x.Amount, Interest: x.Interest}
	if amount != nil && round2(*amount) != x.Amount {
		pay.Amount = round2(*amount)
		if pay.Interest > pay.Amount {
			pay.Interest = pay.Amount
		}
	}
	principal := round2(pay.Amount - pay.Interest)
	if desc == nil {
		desc = ptr(fmt.Sprintf("%s %d/%d", r.Name, x.Seq, len(r.planRounds)))
	}
	name := derefStr(r.PersonName)
	if r.InstitutionID != nil {
		if err := tx.QueryRow(ctx, `SELECT name FROM institutions WHERE id = $1`, *r.InstitutionID).Scan(&name); err != nil {
			return nil, err
		}
	}
	dir := r.debtSide()
	back := "paid" // a repayment books the way back: I pay them back = paid
	if dir == "paid" {
		back = "received"
	}
	if principal > 0 {
		in := personal_debts.EntryInput{Kind: personal_debts.KindRepayment, Direction: back, ContactID: r.ContactID,
			PersonName: name, InstitutionID: r.InstitutionID, Amount: principal, Date: when.Format(dateLayout),
			Description: truncRunes(desc, 200), RecurringID: &r.ID}
		if accountID != nil {
			in.CreateTransaction, in.AccountID = true, accountID
		}
		e, _, err := s.debts.CreateEntryTx(ctx, tx, r.UserID, in)
		if err != nil {
			return nil, err
		}
		pay.EntryID = &e.ID
	}
	if accountID != nil {
		pay.Touched = append(pay.Touched, *accountID)
		if pay.Interest > 0 {
			kind := categories.SystemInterestPaid
			if dir == "paid" {
				kind = categories.SystemInterestReceived
			}
			if _, _, err := s.txs.CreateSystemInTx(ctx, tx, r.UserID, *accountID, kind, pay.Interest, when.Format(dateLayout),
				truncRunes(desc, 200), nil); err != nil {
				return nil, err
			}
		}
	}
	return &pay, nil
}

// loadPurchase — a plan's purchase transaction (nil when it was deleted).
func loadPurchase(ctx context.Context, q shared.Querier, userID, txID uuid.UUID) (*PlanPurchase, error) {
	rows, err := q.Query(ctx, `SELECT t.id, t.amount::float8, t.date, t.description, t.category_id
		FROM transactions t WHERE t.id = $1 AND t.user_id = $2`, txID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var (
		x    PlanPurchase
		date time.Time
		cat  *uuid.UUID
	)
	if err := rows.Scan(&x.ID, &x.Amount, &date, &x.Description, &cat); err != nil {
		return nil, err
	}
	rows.Close()
	x.Date = date.Format(dateLayout)
	if cat != nil {
		refs, err := shared.LoadCategoryRefs(ctx, q, []uuid.UUID{*cat})
		if err != nil {
			return nil, err
		}
		if c, ok := refs[*cat]; ok {
			x.Category = &c
		}
	}
	return &x, nil
}

// planName — "ผ่อน" when nothing better: a purchase's description, else its category's name.
func planName(desc *string, cat *shared.CategoryRef) string {
	name := "ผ่อน"
	switch {
	case desc != nil && strings.TrimSpace(*desc) != "":
		name = strings.TrimSpace(*desc)
	case cat != nil:
		name = cat.Name
	}
	if r := []rune(name); len(r) > 100 {
		name = string(r[:100])
	}
	return name
}
