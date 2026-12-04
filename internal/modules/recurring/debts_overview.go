package recurring

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// DebtsOverview — GET /debts/overview, the debts page's one call (2026-12-03): the installment
// plans (installment recurrings since 2026-12-04), the card bills, and the recurrings that touch each
// card or person (the page's rule chips), keyed "card:<account id>" (into the card) | "key:<debt key>"
// (a person's debt lines that are not a plan, as GET /recurring?debt_key). The people come from the
// sync dataset.
type DebtsOverview struct {
	Plans      []PlanView                    `json:"plans"`
	Cards      []CardSummary                 `json:"cards"`
	Recurrings map[string][]RecurringSummary `json:"recurrings"`
}

func (s *Service) DebtsOverview(ctx context.Context, userID uuid.UUID, tz string) (*DebtsOverview, error) {
	today, err := s.today(ctx, userID, tz)
	if err != nil {
		return nil, err
	}
	rules, err := s.planRules(ctx, userID, nil)
	if err != nil {
		return nil, err
	}
	plans, err := s.planViews(ctx, userID, rules, today)
	if err != nil {
		return nil, err
	}
	cards, err := s.cardSummaries(ctx, userID, nil, tz)
	if err != nil {
		return nil, err
	}
	list, err := s.listRecurring(ctx, userID, "current", "", "", "", PickerHint{}, 1, unlimitedPerPage, tz)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT r.id, r.to_account_id,
			CASE WHEN r.type = 'debt' AND r.principal IS NULL THEN `+ruleKeySQL+` END
		FROM recurrings r WHERE r.user_id = $1 AND r.status <> 'archived'`, userID)
	if err != nil {
		return nil, err
	}
	keys := map[uuid.UUID][]string{}
	for rows.Next() {
		var (
			id      uuid.UUID
			to      *uuid.UUID
			debtKey *string
		)
		if err := rows.Scan(&id, &to, &debtKey); err != nil {
			rows.Close()
			return nil, err
		}
		if to != nil {
			keys[id] = append(keys[id], "card:"+to.String())
		}
		if debtKey != nil {
			keys[id] = append(keys[id], "key:"+*debtKey)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := &DebtsOverview{Plans: plans, Cards: cards, Recurrings: map[string][]RecurringSummary{}}
	if out.Plans == nil {
		out.Plans = []PlanView{}
	}
	if out.Cards == nil {
		out.Cards = []CardSummary{}
	}
	for _, r := range list.Data { // the list's order
		for _, k := range keys[r.ID] {
			out.Recurrings[k] = append(out.Recurrings[k], r)
		}
	}
	return out, nil
}

func (h *Handler) DebtsOverview(c *gin.Context) {
	uid, ok := user(c)
	if !ok {
		return
	}
	out, err := h.service.DebtsOverview(c.Request.Context(), uid, tz(c))
	reply(c, http.StatusOK, out, err)
}
