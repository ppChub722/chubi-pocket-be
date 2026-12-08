package recurring

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/ppChub722/chubi-pocket-be/internal/shared"
)

// A card installment's round reads from the bill it falls in (owner 2026-12-08, by the money really
// paid): before its statement date it is upcoming; after it, due ("อยู่ในบิล") until that bill is paid
// in full, then paid. Nothing is stored: the bills say it every time.

// billRound — one installment round on a card, with its plan's name and round count (a bill's rows).
type billRound struct {
	Installment
	id    uuid.UUID
	name  string
	count int
}

// BillRound — a card bill's installment row.
type BillRound struct {
	RecurringID uuid.UUID `json:"recurring_id"`
	Name        string    `json:"name"`
	Seq         int       `json:"seq"`
	Count       int       `json:"count"`
	Amount      float64   `json:"amount"`
	DueDate     string    `json:"due_date"`
}

// cardBillState — whether each closed bill of a card is paid in full, by its statement date.
type cardBillState struct {
	statement *int16
	paid      map[string]bool
}

// paidOn — the closed bill that holds date is paid in full.
func (st *cardBillState) paidOn(date string) bool {
	if st == nil {
		return false
	}
	d, err := parseDate(date)
	if err != nil {
		return false
	}
	_, end := cardCycle(st.statement, d.AddDate(0, 0, 1))
	return st.paid[end.Format(dateLayout)]
}

// cardBillsKey — the per-call cache of cardBillState by card (a list loads many plans of one card).
type cardBillsKey struct{}

func withCardBills(ctx context.Context) context.Context {
	if _, ok := ctx.Value(cardBillsKey{}).(map[uuid.UUID]*cardBillState); ok {
		return ctx
	}
	return context.WithValue(ctx, cardBillsKey{}, map[uuid.UUID]*cardBillState{})
}

// cardBillStateOf — card's closed bills (those with an installment round) as of today.
func cardBillStateOf(ctx context.Context, q shared.Querier, userID, card uuid.UUID, today time.Time) (*cardBillState, error) {
	cache, _ := ctx.Value(cardBillsKey{}).(map[uuid.UUID]*cardBillState)
	if st := cache[card]; st != nil {
		return st, nil
	}
	st := &cardBillState{paid: map[string]bool{}}
	cards, err := loadCards(ctx, q, userID, &card)
	if err != nil {
		return nil, err
	}
	rq, ok := q.(rowQuerier)
	if len(cards) == 0 || !ok {
		return st, nil
	}
	c := cards[0]
	st.statement = c.statement
	rounds, _, err := cardPlanRounds(ctx, q, userID, card, today)
	if err != nil {
		return nil, err
	}
	_, last := cardCycle(c.statement, today.AddDate(0, 0, 1))
	seen := map[string]bool{}
	for _, x := range rounds {
		d, err := parseDate(x.DueDate)
		if err != nil || d.After(today) {
			continue
		}
		start, end := cardCycle(c.statement, d.AddDate(0, 0, 1))
		key := end.Format(dateLayout)
		if seen[key] {
			continue
		}
		seen[key] = true
		b, err := cardBillOf(ctx, rq, userID, c, start, end, billUntil(c.statement, end, last), rounds)
		if err != nil {
			return nil, err
		}
		st.paid[key] = b.Left <= 0
	}
	if cache != nil {
		cache[card] = st
	}
	return st, nil
}

// billUntil — the last day a payment counts for the bill closing on end (owner 2026-12-08: money in
// between this statement and the next pays this bill); the latest closed bill has no end (nil).
func billUntil(statement *int16, end, last time.Time) *time.Time {
	if !end.Before(last) {
		return nil
	}
	_, next := cardCycle(statement, end.AddDate(0, 0, 1).AddDate(0, 1, 0))
	if !next.After(end) {
		return nil
	}
	return &next
}
