package recurring

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// Box — a page's recurring box, carried in that page's own answer (one call per page, owner
// 2026-12-03): the recurrings whose own columns touch the page (RuleFilter, as GET /recurring's
// page filter) and their due rounds (the ต้องจัดการ rows of GET /recurring/items?status=due).
type Box struct {
	Recurrings []RecurringSummary `json:"recurrings"`
	Due        []Item             `json:"due"`
}

// BoxFunc — Box, handed to the modules this one imports (they can't import it back).
type BoxFunc func(ctx context.Context, userID uuid.UUID, f RuleFilter, tz string) (*Box, error)

func (s *Service) Box(ctx context.Context, userID uuid.UUID, f RuleFilter, tz string) (*Box, error) {
	out := &Box{Recurrings: []RecurringSummary{}, Due: []Item{}}
	if f.empty() {
		return out, nil
	}
	list, err := s.listRecurring(ctx, userID, "current", "", "", "", PickerHint{Page: &f}, 1, unlimitedPerPage, tz)
	if err != nil {
		return nil, err
	}
	out.Recurrings = list.Data
	due, err := s.items(ctx, userID, StatusDue, "", &f, nil, nil, 1, unlimitedPerPage, tz)
	if err != nil {
		return nil, err
	}
	out.Due = due.Data
	return out, nil
}

// The boxes other modules' pages carry (wired in main: those modules can't import this one).

// WalletBoxes — a wallet page: the recurrings from or into it, and a liability wallet's card bill.
func (s *Service) WalletBoxes(ctx context.Context, userID, accountID uuid.UUID, liability bool, tz string) (any, any, error) {
	box, err := s.Box(ctx, userID, RuleFilter{AccountID: &accountID, ToAccountID: &accountID}, tz)
	if err != nil || !liability {
		return box, nil, err
	}
	card, err := s.CardSummaryOf(ctx, userID, accountID, tz)
	if errors.Is(err, ErrAccountNotFound) {
		return box, nil, nil
	}
	return box, card, err
}

// GoalBox — a goal page: the recurrings into the goal.
func (s *Service) GoalBox(ctx context.Context, userID, goalID uuid.UUID, tz string) (any, error) {
	return s.Box(ctx, userID, RuleFilter{GoalID: &goalID}, tz)
}

// PersonBoxes — a debt person page: their installment plans, and the recurrings of their debt key.
func (s *Service) PersonBoxes(ctx context.Context, userID uuid.UUID, key, tz string) (any, any, error) {
	today, err := s.today(ctx, userID, tz)
	if err != nil {
		return nil, nil, err
	}
	rules, err := s.planRules(ctx, userID, nil)
	if err != nil {
		return nil, nil, err
	}
	all, err := s.planViews(ctx, userID, rules, today)
	if err != nil {
		return nil, nil, err
	}
	plans := []PlanView{}
	for _, p := range all {
		if p.Creditor.Key == key {
			plans = append(plans, p)
		}
	}
	box, err := s.Box(ctx, userID, RuleFilter{DebtKey: key}, tz)
	return plans, box, err
}
