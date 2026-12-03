package saving_goals

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ppChub722/chubi-pocket-be/internal/shared"
)

const (
	defaultTimezone = "Asia/Bangkok"
	daysPerMonth    = 30.44
	paceMonths      = 3
	entriesPerPage  = 20
)

type Service struct {
	store *Store
	boxes PageBox
}

// PageBox — a goal page's recurring box from the recurring module (set in main; that module
// imports this one): the recurrings into the goal and their due rounds. One call per page.
type PageBox func(ctx context.Context, userID, goalID uuid.UUID, tz string) (any, error)

func (s *Service) WithPageBox(f PageBox) { s.boxes = f }

// RecurringBox — the goal page's box (nil when not wired).
func (s *Service) RecurringBox(ctx context.Context, userID, goalID uuid.UUID, tz string) (any, error) {
	if s.boxes == nil {
		return nil, nil
	}
	return s.boxes(ctx, userID, goalID, tz)
}

func NewService(store *Store) *Service { return &Service{store: store} }

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func fptr(f float64) *float64 { return &f }

func dstr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := t.Format(dateLayout)
	return &v
}

func days(a, b time.Time) int { return int(math.Round(b.Sub(a).Hours() / 24)) }

func (s *Service) today(ctx context.Context, userID uuid.UUID) (time.Time, error) {
	prefs, err := shared.UserPrefs(ctx, s.store.db, userID)
	if err != nil {
		return time.Time{}, err
	}
	loc := time.UTC
	for _, n := range []string{prefs.Timezone, defaultTimezone} {
		if n == "" {
			continue
		}
		if l, err := time.LoadLocation(n); err == nil {
			loc = l
			break
		}
	}
	now := time.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), nil
}

func (s *Service) monthlyNets(ctx context.Context, q shared.Querier, userID uuid.UUID, goalIDs []uuid.UUID, spare bool) (map[uuid.UUID]map[string]float64, error) {
	months, _, err := s.nets(ctx, q, userID, goalIDs, spare)
	return months, err
}

// nets is the net per month ("YYYY-MM") and per day ("YYYY-MM-DD") into each goal (the
// spare pot = uuid.Nil), in one query.
func (s *Service) nets(ctx context.Context, q shared.Querier, userID uuid.UUID, goalIDs []uuid.UUID, spare bool) (map[uuid.UUID]map[string]float64, map[uuid.UUID]map[string]float64, error) {
	if goalIDs == nil {
		goalIDs = []uuid.UUID{}
	}
	rows, err := q.Query(ctx, `SELECT COALESCE(x.k, '00000000-0000-0000-0000-000000000000'::uuid), to_char(x.date, 'YYYY-MM-DD'),
			SUM(x.v)::float8
		FROM (
			SELECT CASE WHEN to_bucket = 'spare' THEN NULL ELSE to_goal_id END AS k, to_bucket AS b, date, amount AS v
			FROM saving_entries WHERE user_id = $1 AND to_bucket <> 'available'
			UNION ALL
			SELECT CASE WHEN from_bucket = 'spare' THEN NULL ELSE from_goal_id END, from_bucket, date, -amount
			FROM saving_entries WHERE user_id = $1 AND from_bucket <> 'available'
		) x
		WHERE (x.b = 'spare' AND $3) OR (x.b = 'goal' AND x.k = ANY($2))
		GROUP BY 1, 2`, userID, goalIDs, spare)
	if err != nil {
		return nil, nil, fmt.Errorf("nets: %w", err)
	}
	defer rows.Close()
	months := map[uuid.UUID]map[string]float64{}
	byDay := map[uuid.UUID]map[string]float64{}
	for rows.Next() {
		var (
			k uuid.UUID
			d string
			v float64
		)
		if err := rows.Scan(&k, &d, &v); err != nil {
			return nil, nil, err
		}
		if months[k] == nil {
			months[k], byDay[k] = map[string]float64{}, map[string]float64{}
		}
		months[k][d[:7]] += v
		byDay[k][d] = v
	}
	return months, byDay, rows.Err()
}

func monthKey(t time.Time) string { return t.Format("2006-01") }

func firstMonth(nets map[string]float64, fallback time.Time) time.Time {
	first := time.Date(fallback.Year(), fallback.Month(), 1, 0, 0, 0, 0, time.UTC)
	for m := range nets {
		if t, err := time.Parse("2006-01", m); err == nil && t.Before(first) {
			first = t
		}
	}
	return first
}

func history(nets map[string]float64, since, today time.Time, plan *float64, target float64) []HistoryPoint {
	out := []HistoryPoint{}
	cur := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	var cum float64
	for m := firstMonth(nets, since); !m.After(cur) && len(out) < 600; m = m.AddDate(0, 1, 0) {
		cum += nets[monthKey(m)]
		p := HistoryPoint{Month: monthKey(m), Cumulative: round2(cum)}
		if plan != nil {
			p.Plan = fptr(round2(math.Min(target, *plan*float64(len(out)+1))))
		}
		out = append(out, p)
	}
	return out
}

func paceOf(nets map[string]float64, since, today time.Time) *float64 {
	first := firstMonth(nets, since)
	cur := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	var (
		sum float64
		n   int
	)
	for i := 0; i < paceMonths; i++ {
		m := cur.AddDate(0, -i, 0)
		if m.Before(first) {
			break
		}
		sum += nets[monthKey(m)]
		n++
	}
	if n == 0 || sum <= 0 {
		return nil
	}
	return fptr(round2(sum / float64(n)))
}

func monthsBetween(a, b time.Time) int {
	return (b.Year()-a.Year())*12 + int(b.Month()) - int(a.Month())
}

// addMonths keeps the day of month, or the last day of the target month when that is shorter
// (31 Oct + 8 months is 30 Jun, where AddDate would roll over to 1 Jul).
func addMonths(t time.Time, n int) time.Time {
	first := time.Date(t.Year(), t.Month()+time.Month(n), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(t.Day(), last), 0, 0, 0, 0, time.UTC)
}

func goalView(g *Goal, saved float64, nets map[string]float64, today time.Time, currency string) GoalView {
	v := GoalView{
		ID: g.ID, Name: g.Name, Description: g.Description, Note: g.Note, IconCode: g.IconCode,
		TargetAmount: g.TargetAmount, Deadline: dstr(g.Deadline), State: g.Status, SavedAmount: round2(saved),
		Milestones: []Milestone{}, Currency: currency,
		ClosedAt: g.ClosedAt, CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt, Pace: "none",
	}
	if g.TargetAmount == nil {
		group := GroupOngoing
		v.Group = &group
	} else {
		target := *g.TargetAmount
		v.RemainingAmount = fptr(round2(math.Max(0, target-saved)))
		if target > 0 {
			pct := int(math.Round(saved / target * 100))
			v.ProgressPct = &pct
		}
		for _, p := range g.Milestones {
			amt := round2(target * float64(p) / 100)
			v.Milestones = append(v.Milestones, Milestone{Pct: p, Amount: amt, Reached: saved >= amt-0.004})
		}
	}
	if g.Deadline != nil {
		d := days(today, *g.Deadline)
		v.DaysRemaining = &d
	}
	active := g.Status == StateActive
	hasTarget := g.TargetAmount != nil
	reached := hasTarget && saved >= *g.TargetAmount-0.004
	if active && hasTarget && !reached {
		v.PaceMonthly = paceOf(nets, g.CreatedAt, today)
		if g.Deadline != nil && !g.Deadline.Before(today) {
			months := math.Max(1, float64(days(today, *g.Deadline))/daysPerMonth)
			v.NeededMonthly = fptr(math.Ceil(*v.RemainingAmount / months))
		}
		if v.PaceMonthly != nil {
			eta := addMonths(today, int(math.Ceil(*v.RemainingAmount / *v.PaceMonthly)))
			v.EtaDate = dstr(&eta)
		}
	}
	switch {
	case !active, !hasTarget:
	case reached:
		v.Pace = "reached"
	case g.Deadline == nil:
	case v.EtaDate == nil:
		v.Pace = "late"
	default:
		eta, _ := time.Parse(dateLayout, *v.EtaDate)
		if eta.After(*g.Deadline) {
			v.Pace = "late"
			lm := monthsBetween(*g.Deadline, eta)
			if lm < 1 {
				lm = 1
			}
			v.LateMonths = &lm
		} else {
			v.Pace = "on_track"
		}
	}
	empty := saved < 0.005
	v.Actions = Actions{
		Save: active, Withdraw: active && !empty, Move: active && !empty, Close: active,
		Archive: g.Status != StateArchived, Restore: g.Status != StateActive, Delete: empty,
	}
	return v
}

func (s *Service) shares(ctx context.Context, per map[uuid.UUID]float64) ([]WalletShare, float64, error) {
	var total float64
	ids := make([]uuid.UUID, 0, len(per))
	for id, a := range per {
		total += a
		ids = append(ids, id)
	}
	refs, err := shared.LoadAccountRefs(ctx, s.store.db, ids)
	if err != nil {
		return nil, 0, err
	}
	out := []WalletShare{}
	for id, a := range per {
		if a < 0.005 {
			continue
		}
		ws := WalletShare{Amount: round2(a)}
		if id != uuid.Nil { // uuid.Nil = money with no wallet → wallet null
			r, ok := refs[id]
			if !ok {
				r = shared.AccountRef{ID: id}
			}
			ws.Wallet = &r
		}
		if total > 0 {
			ws.SharePct = int(math.Round(a / total * 100))
		}
		out = append(out, ws)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Amount != out[j].Amount {
			return out[i].Amount > out[j].Amount
		}
		return walletKey(out[i]) < walletKey(out[j])
	})
	return out, round2(total), nil
}

func (s *Service) spare(ctx context.Context, q shared.Querier, userID uuid.UUID) (Spare, error) {
	bals, err := shared.LoadAllSavingBalances(ctx, q, userID)
	if err != nil {
		return Spare{}, err
	}
	auto, err := shared.LoadAutoSaveWallets(ctx, q, userID)
	if err != nil {
		return Spare{}, err
	}
	derived := map[uuid.UUID]float64{}
	for id, w := range auto {
		derived[id] = w.Spare
	}
	return s.spareOf(ctx, bals, derived)
}

// spareOf is the unallocated pool, per wallet, from balances already read. A savings wallet
// (auto_save: a key of auto) adds its derived unallocated part instead of any booked spare.
func (s *Service) spareOf(ctx context.Context, bals []shared.SavingBalanceRow, auto map[uuid.UUID]float64) (Spare, error) {
	per := map[uuid.UUID]float64{}
	for _, b := range bals {
		if _, savings := auto[b.AccountID]; b.Bucket == "spare" && !savings {
			per[b.AccountID] += b.Amount
		}
	}
	for id, d := range auto {
		if d > 0.004 {
			per[id] = d
		}
	}
	by, total, err := s.shares(ctx, per)
	if err != nil {
		return Spare{}, err
	}
	return Spare{Amount: total, ByWallet: by}, nil
}

// goalFacts is what a page's goal rows are built from, read once: the user's currency,
// every saving balance, and the monthly nets of the goals.
type goalFacts struct {
	currency string
	bals     []shared.SavingBalanceRow
	nets     map[uuid.UUID]map[string]float64
	days     map[uuid.UUID]map[string]float64 // the same nets per day (เป้าต่อรอบ)
}

func (s *Service) loadFacts(ctx context.Context, userID uuid.UUID, goalIDs []uuid.UUID) (*goalFacts, error) {
	var (
		f   goalFacts
		err error
	)
	if f.currency, err = s.store.userCurrency(ctx, userID); err != nil {
		return nil, err
	}
	if f.bals, err = shared.LoadAllSavingBalances(ctx, s.store.db, userID); err != nil {
		return nil, err
	}
	f.nets, f.days = map[uuid.UUID]map[string]float64{}, map[uuid.UUID]map[string]float64{}
	if len(goalIDs) > 0 {
		if f.nets, f.days, err = s.nets(ctx, s.store.db, userID, goalIDs, false); err != nil {
			return nil, err
		}
	}
	return &f, nil
}

// perWallet is how much of one goal sits in each wallet.
func (f *goalFacts) perWallet(goalID uuid.UUID) map[uuid.UUID]float64 {
	out := map[uuid.UUID]float64{}
	for _, b := range f.bals {
		if b.Bucket == "goal" && b.GoalID != nil && *b.GoalID == goalID {
			out[b.AccountID] += b.Amount
		}
	}
	return out
}

// goalViews builds the goal rows; month ("YYYY-MM", "" = this month) is the
// month the month_* numbers are for.
func (s *Service) goalViews(ctx context.Context, userID uuid.UUID, goals []*Goal, today time.Time, month string) ([]GoalView, error) {
	ids := make([]uuid.UUID, len(goals))
	for i, g := range goals {
		ids[i] = g.ID
	}
	var facts *goalFacts
	if len(goals) > 0 {
		var err error
		if facts, err = s.loadFacts(ctx, userID, ids); err != nil {
			return nil, err
		}
	}
	return s.goalViewsWith(ctx, userID, goals, today, month, facts)
}

// goalViewsWith builds the goal rows from facts already read (nil only when there are no goals).
func (s *Service) goalViewsWith(ctx context.Context, userID uuid.UUID, goals []*Goal, today time.Time, month string, facts *goalFacts) ([]GoalView, error) {
	if month == "" {
		month = monthKey(today)
	}
	monthStart, err := time.Parse("2006-01", month)
	if err != nil {
		return nil, ErrValidation
	}
	out := make([]GoalView, 0, len(goals))
	if len(goals) == 0 {
		return out, nil
	}
	currency, nets := facts.currency, facts.nets
	saved := map[uuid.UUID]float64{}
	for _, b := range facts.bals {
		if b.Bucket == "goal" && b.GoalID != nil {
			saved[*b.GoalID] += b.Amount
		}
	}
	rules, err := s.planRules(ctx, userID)
	if err != nil {
		return nil, err
	}
	plans := plansBetween(rules, monthStart, monthStart.AddDate(0, 1, -1))
	for _, g := range goals {
		v := goalView(g, saved[g.ID], nets[g.ID], today, currency)
		v.Period = periodView(g, saved[g.ID], facts.days[g.ID], func(from, to time.Time) *float64 {
			if p, ok := plansBetween(rules, from, to)[g.ID]; ok {
				return &p
			}
			return nil
		}, today)
		v.MonthSaved = round2(nets[g.ID][month])
		active := v.State == StateActive
		plan, planned := plans[g.ID]
		switch {
		case !active:
		case planned:
			v.MonthPlan = fptr(plan)
		case v.NeededMonthly != nil:
			v.MonthPlan = v.NeededMonthly
		}
		// An open-ended goal is never short this month (no month_short).
		if v.MonthPlan != nil && v.TargetAmount != nil {
			v.MonthShort = fptr(round2(math.Max(0, *v.MonthPlan-v.MonthSaved)))
		}
		switch v.Pace {
		case "reached":
			v.Status = "reached"
		case "on_track":
			v.Status = "on_track"
		case "late":
			v.Status, v.BehindMonths = "behind", v.LateMonths
		default:
			v.Status = "none"
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Service) entryViews(ctx context.Context, rows []*entryRow) ([]Entry, error) {
	out := make([]Entry, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	var accIDs, goalIDs, ids []uuid.UUID
	for _, e := range rows {
		if e.AccountID != uuid.Nil {
			accIDs = append(accIDs, e.AccountID)
		}
		ids = append(ids, e.ID)
		for _, g := range []*uuid.UUID{e.FromGoalID, e.ToGoalID} {
			if g != nil {
				goalIDs = append(goalIDs, *g)
			}
		}
	}
	accs, err := shared.LoadAccountRefs(ctx, s.store.db, accIDs)
	if err != nil {
		return nil, err
	}
	goals, err := shared.LoadSavingGoalRefs(ctx, s.store.db, goalIDs)
	if err != nil {
		return nil, err
	}
	links := map[uuid.UUID]shared.RecurringItemLink{}
	q, err := s.store.db.Query(ctx, `SELECT ri.saving_entry_id, ri.id, ri.seq, r.id, r.name, r.icon_code, r.total_count, r.id
		FROM recurring_items ri LEFT JOIN recurrings r ON r.id = ri.recurring_id WHERE ri.saving_entry_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("entry links: %w", err)
	}
	for q.Next() {
		var (
			eid, iid uuid.UUID
			seq, tot *int32
			rid      *uuid.UUID
			itemID   *uuid.UUID
			name     *string
			icon     []byte
			l        shared.RecurringItemLink
			intOrNil = func(p *int32) *int {
				if p == nil {
					return nil
				}
				v := int(*p)
				return &v
			}
		)
		if err := q.Scan(&eid, &iid, &seq, &rid, &name, &icon, &tot, &itemID); err != nil {
			q.Close()
			return nil, err
		}
		l.ItemID, l.Seq, l.Total = iid, intOrNil(seq), intOrNil(tot)
		if rid != nil && name != nil && itemID != nil {
			l.Recurring = &shared.RecurringRef{ID: *itemID, RecurringRuleID: *rid, Name: *name, IconCode: shared.IconFromJSON(icon)}
		}
		links[eid] = l
	}
	q.Close()
	bucket := func(b string, goal *uuid.UUID, acc *shared.AccountRef) BucketRef {
		switch b {
		case BucketAvailable:
			if acc == nil {
				return BucketRef{Type: "wallet"}
			}
			name := acc.Name
			id := acc.ID
			return BucketRef{Type: "wallet", ID: &id, Name: &name, IconCode: acc.IconCode}
		case BucketSpare:
			return BucketRef{Type: BucketSpare}
		}
		r := BucketRef{Type: BucketGoal}
		if goal != nil {
			if g, ok := goals[*goal]; ok {
				id, name := g.ID, g.Name
				r.ID, r.Name, r.IconCode = &id, &name, g.IconCode
			}
		}
		return r
	}
	for _, e := range rows {
		var acc *shared.AccountRef
		if e.AccountID != uuid.Nil {
			a, ok := accs[e.AccountID]
			if !ok {
				a = shared.AccountRef{ID: e.AccountID}
			}
			acc = &a
		}
		v := Entry{
			ID: e.ID, GroupID: e.GroupID, Kind: e.Kind, Date: e.Date.Format(dateLayout), Note: e.Note, Wallet: acc,
			Amount: round2(e.Amount), From: bucket(e.FromBucket, e.FromGoalID, acc), To: bucket(e.ToBucket, e.ToGoalID, acc),
			Source: e.Source, GoalIDs: []uuid.UUID{}, CreatedAt: e.CreatedAt,
		}
		for _, g := range []*uuid.UUID{e.FromGoalID, e.ToGoalID} {
			if g != nil {
				v.GoalIDs = append(v.GoalIDs, *g)
			}
		}
		if l, ok := links[e.ID]; ok {
			v.Recurring = &l
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Service) entryPage(ctx context.Context, userID uuid.UUID, where string, page, perPage int, args ...any) (EntryList, error) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 || perPage > 100 {
		perPage = entriesPerPage
	}
	n := len(args)
	rows, total, err := s.store.listEntriesPage(ctx, s.store.db, userID, where+fmt.Sprintf(
		` ORDER BY date DESC, created_at DESC, id LIMIT $%d OFFSET $%d`, n+2, n+3),
		append(args, perPage, (page-1)*perPage)...)
	if err != nil {
		return EntryList{}, err
	}
	if len(rows) == 0 && page > 1 { // past the end: the window count has no row to ride on
		if err := s.store.db.QueryRow(ctx, `SELECT COUNT(*) FROM saving_entries WHERE user_id = $1 `+where,
			append([]any{userID}, args[:n]...)...).Scan(&total); err != nil {
			return EntryList{}, err
		}
	}
	data, err := s.entryViews(ctx, rows)
	if err != nil {
		return EntryList{}, err
	}
	return EntryList{Data: data, Pagination: shared.NewPage(page, perPage, total)}, nil
}

const (
	whereGoal  = `AND (from_goal_id = $2 OR to_goal_id = $2)`
	whereSpare = `AND (from_bucket = 'spare' OR to_bucket = 'spare')`
)

func (s *Service) Entries(ctx context.Context, userID uuid.UUID, goalID *uuid.UUID, spare bool, accountID *uuid.UUID, page, perPage int) (*EntryList, error) {
	var (
		where string
		args  []any
	)
	switch {
	case goalID != nil:
		where, args = whereGoal, []any{*goalID}
	case spare:
		where = whereSpare
	case accountID != nil:
		where, args = `AND account_id = $2`, []any{*accountID}
	}
	out, err := s.entryPage(ctx, userID, where, page, perPage, args...)
	return &out, err
}

func (s *Service) List(ctx context.Context, userID uuid.UUID, status, sortBy, month string) (*GoalList, error) {
	today, err := s.today(ctx, userID)
	if err != nil {
		return nil, err
	}
	if status == "" {
		status = StateActive
	}
	order := `ORDER BY created_at, id`
	if status != StateActive {
		order = `ORDER BY COALESCE(closed_at, updated_at) DESC, id`
	}
	goals, err := s.store.listGoals(ctx, s.store.db, userID, `AND status = $2 `+order, status)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(goals))
	for i, g := range goals {
		ids[i] = g.ID
	}
	facts, err := s.loadFacts(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	out := &GoalList{Data: []GoalView{}}
	if out.Data, err = s.goalViewsWith(ctx, userID, goals, today, month, facts); err != nil {
		return nil, err
	}
	t, autoSpare, err := shared.SavingTotalsAuto(ctx, s.store.db, userID, facts.bals)
	if err != nil {
		return nil, err
	}
	if out.Spare, err = s.spareOf(ctx, facts.bals, autoSpare); err != nil {
		return nil, err
	}
	out.Summary.Currency = facts.currency
	out.Summary.Saved, out.Summary.InGoals, out.Summary.Spare = t.Saved, t.InGoals, t.Spare
	out.Summary.SavedTotal, out.Summary.Unallocated = t.Saved, t.Spare
	for _, v := range out.Data {
		if v.TargetAmount == nil {
			continue
		}
		out.Summary.MonthSavedTotal += v.MonthSaved
		if v.MonthPlan != nil {
			out.Summary.MonthPlanTotal += *v.MonthPlan
		}
		if v.MonthShort != nil {
			out.Summary.MonthShortTotal += *v.MonthShort
		}
	}
	out.Summary.MonthShortTotal = round2(out.Summary.MonthShortTotal)
	out.Summary.MonthPlanTotal, out.Summary.MonthSavedTotal = round2(out.Summary.MonthPlanTotal), round2(out.Summary.MonthSavedTotal)
	longTermTotals(&out.Summary, out.Data)
	sortGoals(out.Data, sortBy)
	return out, nil
}

// longTermTotals fills the hero ring (target_*) and the filter-chip counts.
// The target_* sums cover the listed ACTIVE goals with a target: a completed goal
// holds no money and an archived one is out of every calc. Each listed goal lands in
// exactly one count: completed → done; no target → no_target; reached → done; else short.
func longTermTotals(sum *ListSummary, goals []GoalView) {
	var target, saved float64
	for _, v := range goals {
		reached := v.TargetAmount != nil && v.SavedAmount >= *v.TargetAmount-0.004
		switch {
		case v.State == StateCompleted:
			sum.CountDone++
		case v.TargetAmount == nil:
			sum.CountNoTarget++
		case reached:
			sum.CountDone++
		default:
			sum.CountShort++
		}
		if v.TargetAmount == nil || v.State != StateActive {
			continue
		}
		// saved is capped per goal, so target_total − target_saved_total = target_short_total.
		capped := math.Max(0, math.Min(v.SavedAmount, *v.TargetAmount))
		target += *v.TargetAmount
		saved += capped
	}
	sum.TargetTotal, sum.TargetSavedTotal = round2(target), round2(saved)
	sum.TargetShortTotal = round2(sum.TargetTotal - sum.TargetSavedTotal)
	if sum.TargetTotal > 0 {
		sum.TargetPercent = int(math.Min(100, math.Floor(sum.TargetSavedTotal/sum.TargetTotal*100+1e-9)))
		if sum.TargetPercent < 0 {
			sum.TargetPercent = 0
		}
	}
}

func (s *Service) Get(ctx context.Context, userID, id uuid.UUID, perPage int, withDeletePreview bool) (*GoalDetail, error) {
	return s.GetMonth(ctx, userID, id, perPage, withDeletePreview, "")
}

// GetMonth is Get with the month_* numbers of month ("YYYY-MM", "" = this month).
func (s *Service) GetMonth(ctx context.Context, userID, id uuid.UUID, perPage int, withDeletePreview bool, month string) (*GoalDetail, error) {
	ctx = shared.WithRefCache(ctx) // the wallet split and the entries name the same wallets
	today, err := s.today(ctx, userID)
	if err != nil {
		return nil, err
	}
	g, err := s.store.getGoal(ctx, s.store.db, userID, id, false)
	if err != nil {
		return nil, err
	}
	facts, err := s.loadFacts(ctx, userID, []uuid.UUID{g.ID})
	if err != nil {
		return nil, err
	}
	views, err := s.goalViewsWith(ctx, userID, []*Goal{g}, today, month, facts)
	if err != nil {
		return nil, err
	}
	out := &GoalDetail{Goal: views[0]}
	if out.ByWallet, _, err = s.shares(ctx, facts.perWallet(g.ID)); err != nil {
		return nil, err
	}
	nets := facts.nets
	plan, target := out.Goal.MonthPlan, 0.0
	if g.TargetAmount != nil {
		target = *g.TargetAmount
	} else {
		plan = nil
	}
	out.History = history(nets[g.ID], g.CreatedAt, today, plan, target)
	if out.Entries, err = s.entryPage(ctx, userID, whereGoal, 1, perPage, g.ID); err != nil {
		return nil, err
	}
	if withDeletePreview {
		p := &DeletePreview{SavedAmount: out.Goal.SavedAmount, CanDelete: out.Goal.SavedAmount <= 0.004}
		if err := s.store.db.QueryRow(ctx, `SELECT COUNT(*) FROM saving_entries WHERE user_id = $1 AND (from_goal_id = $2 OR to_goal_id = $2)`, userID, id).Scan(&p.Entries); err != nil {
			return nil, err
		}
		out.DeletePreview = p
	}
	return out, nil
}

func (s *Service) Spare(ctx context.Context, userID uuid.UUID, perPage int) (*SpareDetail, error) {
	ctx = shared.WithRefCache(ctx)
	today, err := s.today(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := &SpareDetail{}
	if out.Spare, err = s.spare(ctx, s.store.db, userID); err != nil {
		return nil, err
	}
	nets, err := s.monthlyNets(ctx, s.store.db, userID, nil, true)
	if err != nil {
		return nil, err
	}
	out.History = history(nets[uuid.Nil], today, today, nil, 0)
	if out.Entries, err = s.entryPage(ctx, userID, whereSpare, 1, perPage); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) Totals(ctx context.Context, userID uuid.UUID) (*shared.SavingTotals, error) {
	return shared.LoadSavingTotals(ctx, s.store.db, userID)
}

func walletKey(w WalletShare) string {
	if w.Wallet == nil {
		return ""
	}
	return w.Wallet.ID.String()
}

var goalSorts = map[string]bool{"": true, "created": true, "deadline": true, "progress": true, "remaining": true, "name": true}

func sortGoals(v []GoalView, by string) {
	less := map[string]func(a, b *GoalView) bool{
		"deadline": func(a, b *GoalView) bool {
			if (a.Deadline == nil) != (b.Deadline == nil) {
				return a.Deadline != nil
			}
			return a.Deadline != nil && *a.Deadline < *b.Deadline
		},
		"progress": func(a, b *GoalView) bool {
			if (a.ProgressPct == nil) != (b.ProgressPct == nil) {
				return a.ProgressPct != nil
			}
			return a.ProgressPct != nil && *a.ProgressPct > *b.ProgressPct
		},
		"remaining": func(a, b *GoalView) bool {
			if (a.RemainingAmount == nil) != (b.RemainingAmount == nil) {
				return a.RemainingAmount != nil
			}
			return a.RemainingAmount != nil && *a.RemainingAmount < *b.RemainingAmount
		},
		"name": func(a, b *GoalView) bool { return strings.ToLower(a.Name) < strings.ToLower(b.Name) },
	}[by]
	if less == nil {
		return
	}
	sort.SliceStable(v, func(i, j int) bool { return less(&v[i], &v[j]) })
}
