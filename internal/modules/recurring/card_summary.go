package recurring

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ppChub722/chubi-pocket-be/internal/shared"
)

// Card / PayLater summary (0.4.3): the debt is the wallet's balance. Its bill = what was spent on it
// in the last closed cycle (plan purchases left out: their installments are billed instead) + the
// card installment rounds due in that cycle; paid = what went into the card after the cycle closed,
// plus the confirmed rounds of the cycle whenever they were paid (owner 2026-12-04: a confirmed round
// is one more payment, "มันก็เหมือนกับการจ่ายหลายครั้ง"). A card bill reminder (amount asked) starts
// each round with what is left of that bill.

// CardBill — one statement cycle of a card.
type CardBill struct {
	CycleStart   string  `json:"cycle_start"`
	CycleEnd     string  `json:"cycle_end"` // the statement date
	DueDate      *string `json:"due_date"`  // the payment due date after it (null without payment_due_date)
	Spending     float64 `json:"spending"`
	Installments float64 `json:"installments"`
	Total        float64 `json:"total"`
	Paid         float64 `json:"paid"`
	Left         float64 `json:"left"`
	// Rounds — the installment rounds in it (the slip's rows).
	Rounds []BillRound `json:"rounds"`
}

// CardSummary — GET /card-summaries(/{account_id}).
type CardSummary struct {
	Account      shared.AccountRef `json:"account"`
	Owed         float64           `json:"owed"` // what the card holds now (its negative balance)
	CreditLimit  *float64          `json:"credit_limit"`
	StatementDay *int              `json:"statement_day"`
	DueDay       *int              `json:"due_day"`
	Bill         CardBill          `json:"bill"` // the last closed cycle
	// Current — the open cycle (owner 2026-12-03: the card page shows now, not the last bill):
	// spent so far + the installments due in it; its due date is the next bill's.
	Current      CardBill    `json:"current"`
	CurrentSpend []CardSpend `json:"current_spend"` // the open cycle's spending by category, largest first
	Upcoming     float64     `json:"upcoming"`      // recurring rounds still to come from the card in the open cycle
	Unbilled     float64     `json:"unbilled"`      // plan principal not billed yet (inside owed)
	// Plans — its plans with something left: an installment not billed yet, or one in the last
	// bill while that bill is not paid in full (a paid bill closes its installments, owner 2026-12-03).
	Plans []PlanView `json:"plans"`
	// History — the closed bills newest first, up to 12, from the card's first row (the card page's
	// บิล tab; one card only, empty in a list).
	History     []CardBill `json:"history"`
	RecurringID *uuid.UUID `json:"recurring_id"` // the item that pays its bill
}

// CardSpend — one category of a cycle's spending (category nil = none).
type CardSpend struct {
	Category *shared.CategoryRef `json:"category"`
	Amount   float64             `json:"amount"`
}

type CardSummaryList struct {
	Data []CardSummary `json:"data"`
}

type cardRow struct {
	id                uuid.UUID
	balance           float64
	limit             *float64
	statement, dueDay *int16
}

func loadCards(ctx context.Context, q shared.Querier, userID uuid.UUID, only *uuid.UUID) ([]cardRow, error) {
	rows, err := q.Query(ctx, `SELECT a.id, a.balance::float8, a.credit_limit::float8, a.statement_date, a.payment_due_date
		FROM accounts a WHERE a.type IN ('credit_card', 'pay_later') AND a.status = 'active'
		AND ($2::uuid IS NULL OR a.id = $2) AND `+shared.ActiveMembershipPredicate("a.id", "$1")+`
		ORDER BY a.sort_order, a.created_at`, userID, only)
	if err != nil {
		return nil, fmt.Errorf("cards: %w", err)
	}
	defer rows.Close()
	var out []cardRow
	for rows.Next() {
		var c cardRow
		if err := rows.Scan(&c.id, &c.balance, &c.limit, &c.statement, &c.dueDay); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// cardCycle — the last cycle that closed before ref (its statement date < ref): with no statement
// day, the calendar month before ref's.
func cardCycle(statement *int16, ref time.Time) (time.Time, time.Time) {
	if statement == nil {
		first := time.Date(ref.Year(), ref.Month(), 1, 0, 0, 0, 0, time.UTC)
		return first.AddDate(0, -1, 0), first.AddDate(0, 0, -1)
	}
	s := int(*statement)
	end := clampDay(ref.Year(), ref.Month(), s)
	if !end.Before(ref) {
		end = clampDay(ref.Year(), ref.Month()-1, s)
	}
	prev := clampDay(end.Year(), end.Month()-1, s)
	return prev.AddDate(0, 0, 1), end
}

// cardOpenCycle — the cycle running on today: the day after the last closed one to the next
// statement date (no statement day: today's calendar month).
func cardOpenCycle(statement *int16, today time.Time) (time.Time, time.Time) {
	if statement == nil {
		first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
		return first, first.AddDate(0, 1, -1)
	}
	_, closed := cardCycle(statement, today.AddDate(0, 0, 1))
	return closed.AddDate(0, 0, 1), nextDay(closed, int(*statement))
}

// cardBill — the bill of card c for the cycle that closed before ref.
func cardBill(ctx context.Context, q rowQuerier, userID uuid.UUID, c cardRow, ref time.Time, rounds []billRound) (CardBill, error) {
	start, end := cardCycle(c.statement, ref)
	return cardBillOf(ctx, q, userID, c, start, end, nil, rounds)
}

// cardBillOf — card c's bill for the cycle start..end: its spending (plan purchases left out: their
// rounds are billed instead), the plan rounds due in it (rounds: the card's, cardPlanRounds), and
// what was paid into the card: after it closed (until the next statement for an older bill, owner
// 2026-12-08: money in between this statement and the next pays this bill), or a round of it
// confirmed (counted by its round, not its date).
func cardBillOf(ctx context.Context, q rowQuerier, userID uuid.UUID, c cardRow, start, end time.Time, until *time.Time,
	rounds []billRound) (CardBill, error) {
	b := CardBill{CycleStart: start.Format(dateLayout), CycleEnd: end.Format(dateLayout), Rounds: []BillRound{}}
	if c.dueDay != nil {
		d := nextDay(end, int(*c.dueDay))
		s := d.Format(dateLayout)
		b.DueDate = &s
	}
	err := q.QueryRow(ctx, `SELECT
		COALESCE((SELECT SUM(t.amount) FROM transactions t WHERE t.account_id = $1 AND t.type = 'expense'
			AND t.date BETWEEN $2 AND $3 AND NOT EXISTS (SELECT 1 FROM recurrings p WHERE p.purchase_transaction_id = t.id)
			AND NOT EXISTS (SELECT 1 FROM categories c WHERE c.id = t.category_id AND c.system_kind IN ('TRANSFER_OUT', 'WITHDRAW'))), 0)::float8,
		COALESCE((SELECT SUM(t.amount) FROM transactions t JOIN categories c ON c.id = t.category_id
			LEFT JOIN LATERAL (SELECT COALESCE(i.slot, i.date) AS slot FROM recurring_items i
				JOIN transactions o ON o.id = i.transaction_id JOIN recurrings r ON r.id = i.recurring_id
				WHERE o.transfer_group_id = t.transfer_group_id AND r.type = 'debt' AND r.to_account_id = $1 LIMIT 1) rd ON TRUE
			WHERE t.account_id = $1 AND t.type IN ('transfer', 'income') AND c.system_kind IN ('TRANSFER_IN', 'DEPOSIT')
			AND (CASE WHEN rd.slot IS NULL THEN t.date > $3 AND ($4::date IS NULL OR t.date <= $4)
				ELSE rd.slot BETWEEN $2 AND $3 END)), 0)::float8`,
		c.id, start, end, until).Scan(&b.Spending, &b.Paid)
	if err != nil {
		return b, fmt.Errorf("card bill: %w", err)
	}
	from, to := start.Format(dateLayout), end.Format(dateLayout)
	for _, x := range rounds {
		if x.DueDate >= from && x.DueDate <= to {
			b.Installments += x.Amount
			b.Rounds = append(b.Rounds, BillRound{RecurringID: x.id, Name: x.name, Seq: x.Seq, Count: x.count,
				Amount: x.Amount, DueDate: x.DueDate})
		}
	}
	b.Spending, b.Installments, b.Paid = round2(b.Spending), round2(b.Installments), round2(b.Paid)
	b.Total = round2(b.Spending + b.Installments)
	if b.Left = round2(b.Total - b.Paid); b.Left < 0 {
		b.Left = 0
	}
	return b, nil
}

// cardSpendOf — card c's spending in start..end by category (the bill's spending rows), largest first.
func cardSpendOf(ctx context.Context, q shared.Querier, c cardRow, start, end time.Time) ([]CardSpend, error) {
	rows, err := q.Query(ctx, `SELECT t.category_id, SUM(t.amount)::float8 FROM transactions t
		WHERE t.account_id = $1 AND t.type = 'expense' AND t.date BETWEEN $2 AND $3
		AND NOT EXISTS (SELECT 1 FROM recurrings p WHERE p.purchase_transaction_id = t.id)
		AND NOT EXISTS (SELECT 1 FROM categories c WHERE c.id = t.category_id AND c.system_kind IN ('TRANSFER_OUT', 'WITHDRAW'))
		GROUP BY t.category_id ORDER BY SUM(t.amount) DESC`, c.id, start, end)
	if err != nil {
		return nil, fmt.Errorf("card spend: %w", err)
	}
	defer rows.Close()
	type row struct {
		id     *uuid.UUID
		amount float64
	}
	var list []row
	var ids []uuid.UUID
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.amount); err != nil {
			return nil, err
		}
		list = append(list, r)
		if r.id != nil {
			ids = append(ids, *r.id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	refs, err := shared.LoadCategoryRefs(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	out := make([]CardSpend, 0, len(list))
	for _, r := range list {
		sp := CardSpend{Amount: round2(r.amount)}
		if r.id != nil {
			if ref, ok := refs[*r.id]; ok {
				sp.Category = &ref
			}
		}
		out = append(out, sp)
	}
	return out, nil
}

// cardUpcoming — what the card's own recurrings (expenses from it; installments are billed by
// their plans) still have to record in start..end.
func (s *Service) cardUpcoming(ctx context.Context, userID uuid.UUID, c cardRow, start, end, today time.Time) (float64, error) {
	rows, err := s.db.Query(ctx, `SELECT `+ruleColumns+` FROM recurrings WHERE user_id = $1 AND account_id = $2
		AND type = 'expense' AND kind <> 'installment'`, userID, c.id)
	if err != nil {
		return 0, err
	}
	var rules []*Rule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		rules = append(rules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	occs, err := s.occsInRange(ctx, s.db, userID, activeOnly(rules), start, end, today, true)
	if err != nil {
		return 0, err
	}
	sum := 0.0
	for _, o := range occs {
		if o.expected() && o.draft.Amount != nil {
			sum += *o.draft.Amount
		}
	}
	return round2(sum), nil
}

// planLeft — a card plan still has something to pay: a round not billed yet, or one in the last bill
// while that bill is not paid in full.
func planLeft(p PlanView, bill CardBill) bool {
	for _, x := range p.Installments {
		if x.Status == "skipped" || x.Status == "paid" {
			continue
		}
		if x.DueDate > bill.CycleEnd || (bill.Left > 0 && x.DueDate >= bill.CycleStart) {
			return true
		}
	}
	return false
}

func (s *Service) cardSummaries(ctx context.Context, userID uuid.UUID, only *uuid.UUID, tz string) ([]CardSummary, error) {
	ctx = withCardBills(ctx)
	today, err := s.today(ctx, userID, tz)
	if err != nil {
		return nil, err
	}
	cards, err := loadCards(ctx, s.db, userID, only)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(cards))
	for i, c := range cards {
		ids[i] = c.id
	}
	refs, err := shared.LoadAccountRefs(ctx, s.db, ids)
	if err != nil {
		return nil, err
	}
	out := []CardSummary{}
	for _, c := range cards {
		sm := CardSummary{Account: refs[c.id], CreditLimit: c.limit, Plans: []PlanView{}, History: []CardBill{}}
		if c.balance < 0 {
			sm.Owed = round2(-c.balance)
		}
		if c.statement != nil {
			v := int(*c.statement)
			sm.StatementDay = &v
		}
		if c.dueDay != nil {
			v := int(*c.dueDay)
			sm.DueDay = &v
		}
		rounds, plans, err := cardPlanRounds(ctx, s.db, userID, c.id, today)
		if err != nil {
			return nil, err
		}
		if sm.Bill, err = cardBill(ctx, s.db, userID, c, today.AddDate(0, 0, 1), rounds); err != nil {
			return nil, err
		}
		start, end := cardOpenCycle(c.statement, today)
		if sm.Current, err = cardBillOf(ctx, s.db, userID, c, start, end, nil, rounds); err != nil {
			return nil, err
		}
		if c.dueDay != nil {
			d := nextDay(end, int(*c.dueDay)).Format(dateLayout)
			sm.Current.DueDate = &d
		}
		if sm.CurrentSpend, err = cardSpendOf(ctx, s.db, c, start, end); err != nil {
			return nil, err
		}
		if sm.Upcoming, err = s.cardUpcoming(ctx, userID, c, start, end, today); err != nil {
			return nil, err
		}
		for _, x := range rounds {
			if x.DueDate > sm.Bill.CycleEnd {
				sm.Unbilled += x.Principal
			}
		}
		sm.Unbilled = round2(sm.Unbilled)
		if only != nil { // the card page's บิล tab
			if sm.History, err = cardHistory(ctx, s.db, userID, c, sm.Bill, rounds); err != nil {
				return nil, err
			}
		}
		views, err := s.planViews(ctx, userID, plans, today)
		if err != nil {
			return nil, err
		}
		for _, p := range views {
			if !p.Closed && planLeft(p, sm.Bill) {
				sm.Plans = append(sm.Plans, p)
			}
		}
		var item uuid.UUID
		err = s.db.QueryRow(ctx, `SELECT r.id FROM recurrings r WHERE r.user_id = $1 AND r.type = 'transfer'
			AND r.to_account_id = $2 AND r.status <> 'archived' ORDER BY r.created_at LIMIT 1`, userID, c.id).Scan(&item)
		switch {
		case err == nil:
			sm.RecurringID = &item
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, err
		}
		out = append(out, sm)
	}
	return out, nil
}

// CardSummaries — GET /card-summaries: every card / PayLater wallet of mine.
func (s *Service) CardSummaries(ctx context.Context, userID uuid.UUID, tz string) (*CardSummaryList, error) {
	list, err := s.cardSummaries(ctx, userID, nil, tz)
	if err != nil {
		return nil, err
	}
	return &CardSummaryList{Data: list}, nil
}

// CardSummaryOf — GET /card-summaries/{account_id}.
func (s *Service) CardSummaryOf(ctx context.Context, userID, accountID uuid.UUID, tz string) (*CardSummary, error) {
	list, err := s.cardSummaries(ctx, userID, &accountID, tz)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrAccountNotFound
	}
	return &list[0], nil
}

// cardBillPrefill — what is left of the card's bill for a bill round on date (nil: not a card,
// nothing left).
func cardBillPrefill(ctx context.Context, q shared.Querier, userID, card uuid.UUID, date time.Time) (*float64, error) {
	cards, err := loadCards(ctx, q, userID, &card)
	if err != nil || len(cards) == 0 {
		return nil, err
	}
	rq, ok := q.(rowQuerier)
	if !ok {
		return nil, nil
	}
	rounds, _, err := cardPlanRounds(ctx, q, userID, card, date)
	if err != nil {
		return nil, err
	}
	b, err := cardBill(ctx, rq, userID, cards[0], date, rounds)
	if err != nil || b.Left <= 0 {
		return nil, err
	}
	return &b.Left, nil
}

// cardHistory — card c's closed bills newest first, up to 12, back to the cycle of its first row (a
// transaction or an installment round); the first is latest (the last closed bill, paid counted with no
// end), an older one counts the money in until the next statement.
func cardHistory(ctx context.Context, q rowQuerier, userID uuid.UUID, c cardRow, latest CardBill, rounds []billRound) ([]CardBill, error) {
	var first *time.Time
	if err := q.QueryRow(ctx, `SELECT MIN(date) FROM transactions WHERE account_id = $1`, c.id).Scan(&first); err != nil {
		return nil, fmt.Errorf("card history: %w", err)
	}
	for _, x := range rounds {
		if d, err := parseDate(x.DueDate); err == nil && (first == nil || d.Before(*first)) {
			first = &d
		}
	}
	out := []CardBill{}
	last, err := parseDate(latest.CycleEnd)
	if err != nil || first == nil {
		return out, nil
	}
	end := last
	for i := 0; i < 12 && !end.Before(*first); i++ {
		start, _ := cardCycle(c.statement, end.AddDate(0, 0, 1))
		b := latest
		if i > 0 {
			if b, err = cardBillOf(ctx, q, userID, c, start, end, billUntil(c.statement, end, last), rounds); err != nil {
				return nil, err
			}
		}
		out = append(out, b)
		end = start.AddDate(0, 0, -1)
	}
	return out, nil
}
