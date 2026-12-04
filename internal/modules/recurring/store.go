package recurring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ppChub722/chubi-pocket-be/internal/modules/pending"
	"github.com/ppChub722/chubi-pocket-be/internal/modules/transactions"
	"github.com/ppChub722/chubi-pocket-be/internal/shared"
	"github.com/ppChub722/chubi-pocket-be/internal/shared/recurrence"
)

var (
	ErrNotFound          = errors.New("recurring setting not found")
	ErrItemNotFound      = errors.New("recurring item not found")
	ErrInvalidTransition = errors.New("this action doesn't apply in the current status")
	ErrAlreadyLinked     = errors.New("this item already has a pending draft or a transaction")
	ErrAccountNotFound   = errors.New("account not found")
	ErrInvalidCategory   = errors.New("invalid category")
	ErrTagNotFound       = errors.New("tag not found")
	ErrValidation        = errors.New("invalid request")
	ErrContactNotFound   = errors.New("contact not found")
	ErrContactArchived   = errors.New("the contact is archived")

	ErrAmountRequired  = errors.New("this occurrence has no amount yet: send one")
	ErrAlreadyRecorded = errors.New("this occurrence is already recorded")
)

// LinkConflict — a link that needs `replace`: the occurrence already has a
// transaction, or the transaction is already another occurrence's.
type LinkConflict struct {
	Linked *LinkedTx // the transaction the occurrence has now
	Other  *OccRef   // the other occurrence the transaction belongs to
}

// OccRef names an occurrence.
type OccRef struct {
	RuleID uuid.UUID `json:"recurring_id"`
	Slot   string    `json:"slot"`
}

func (e *LinkConflict) Error() string { return ErrAlreadyLinked.Error() }
func (e *LinkConflict) Unwrap() error { return ErrAlreadyLinked }

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ruleColumns — a recurring (the rule row since 2026-12-01; id is read twice: RecurringID = ID). Rounds
// are named from its name.
const ruleColumns = `id, user_id,
	name, description,
	note, icon_code,
	type, amount, account_id, to_account_id, category_id, tag_ids, freq, interval_n, weekdays,
	monthly_mode, month_days, months, month_nth, month_weekday, dates, start_date, end_kind,
	end_date, end_count, total_count, generated_until, status,
	created_at, updated_at, goal_id, kind, trial_until,
	tracked_from, due_notified_until, notify, auto_accept, auto_accepted_until, paused_from, pause_reason, gaps,
	contact_id, person_name, debt_kind, debt_direction, zero_rounds,
	id, paid_by_contact_id, paid_by_person_name, institution_id, principal::float8, amount_mode, repays_id,
	interest_method, interest_rate::float8, origin, purchase_transaction_id`

func scanRule(row pgx.Row) (*Rule, error) {
	var (
		r                        Rule
		name                     *string
		icon                     []byte
		weekdays, mdays, months  []int32
		monthNth, monthWD, count *int32
		total                    *int32
		interval                 int32
	)
	if err := row.Scan(&r.ID, &r.UserID, &name, &r.Description, &r.Note, &icon, &r.Type, &r.Amount,
		&r.AccountID, &r.ToAccountID, &r.CategoryID, &r.TagIDs, &r.Freq, &interval, &weekdays,
		&r.MonthlyMode, &mdays, &months, &monthNth, &monthWD, &r.Dates, &r.StartDate, &r.EndKind,
		&r.EndDate, &count, &total, &r.GeneratedUntil, &r.Status,
		&r.CreatedAt, &r.UpdatedAt, &r.GoalID, &r.Kind, &r.TrialUntil,
		&r.TrackedFrom, &r.DueNotifiedUntil, &r.Notify, &r.AutoAccept, &r.AutoAcceptedUntil, &r.PausedFrom, &r.PauseReason, &r.Gaps,
		&r.ContactID, &r.PersonName, &r.DebtKind, &r.DebtDirection, &r.ZeroRounds,
		&r.RecurringID, &r.PaidByContactID, &r.PaidByPersonName, &r.InstitutionID, &r.Principal, &r.AmountMode, &r.RepaysRuleID,
		&r.InterestMethod, &r.InterestRate, &r.Origin, &r.PurchaseTransactionID); err != nil {
		return nil, err
	}
	if name != nil {
		r.Name = *name
	}
	r.IconCode = shared.IconFromJSON(icon)
	r.Interval = int(interval)
	ints := func(in []int32) []int {
		var out []int
		for _, v := range in {
			out = append(out, int(v))
		}
		return out
	}
	r.Weekdays, r.MonthDays, r.Months = ints(weekdays), ints(mdays), ints(months)
	toInt := func(p *int32) *int {
		if p == nil {
			return nil
		}
		v := int(*p)
		return &v
	}
	r.MonthNth, r.MonthWeekday, r.EndCount, r.TotalCount = toInt(monthNth), toInt(monthWD), toInt(count), toInt(total)
	if r.TagIDs == nil {
		r.TagIDs = []uuid.UUID{}
	}
	// a setting migrated in without its end worked out (an old goal auto-save) gets it on read
	if r.TotalCount == nil && (r.EndKind == "date" || r.EndKind == "count" || r.Freq == "dates") {
		_ = r.Spec.Limits(r.StartDate)
	}
	return &r, nil
}

func getRule(ctx context.Context, q rowQuerier, userID, id uuid.UUID, lock bool) (*Rule, error) {
	sql := `SELECT ` + ruleColumns + ` FROM recurrings WHERE id = $1 AND user_id = $2`
	if lock {
		sql += ` FOR UPDATE`
	}
	r, err := scanRule(q.QueryRow(ctx, sql, id, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("rule: %w", err)
	}
	return r, nil
}

// insertRuleTx — a new line with an id chosen by the caller.
func insertRuleTx(ctx context.Context, tx pgx.Tx, r *Rule) error {
	id := r.ID
	r.ID = uuid.Nil
	r.forceID = id
	return saveRuleTx(ctx, tx, r)
}

func saveRuleTx(ctx context.Context, tx pgx.Tx, r *Rule) error {
	i32 := func(in []int) []int32 {
		out := make([]int32, 0, len(in))
		for _, v := range in {
			out = append(out, int32(v))
		}
		return out
	}
	dates := r.Dates
	if dates == nil {
		dates = []time.Time{}
	}
	tags := r.TagIDs
	if tags == nil {
		tags = []uuid.UUID{}
	}
	args := []any{r.ID, r.UserID, r.Type, r.Amount,
		r.AccountID, r.ToAccountID, r.CategoryID, tags, r.Freq, r.Interval, i32(r.Weekdays),
		r.MonthlyMode, i32(r.MonthDays), i32(r.Months), r.MonthNth, r.MonthWeekday, dates, r.StartDate, r.EndKind,
		r.EndDate, r.EndCount, r.TotalCount, r.GeneratedUntil, r.Status, r.GoalID, r.Kind, r.TrialUntil,
		r.TrackedFrom, r.DueNotifiedUntil, r.Notify, r.AutoAccept, r.AutoAcceptedUntil, r.PausedFrom, r.PauseReason, gapsJSON(r.Gaps),
		r.ContactID, r.PersonName, r.DebtKind, r.DebtDirection, r.ZeroRounds,
		r.RecurringID, r.PaidByContactID, shared.CleanText(r.PaidByPersonName), r.InstitutionID, r.Principal, r.amountMode(), r.RepaysRuleID,
		r.InterestMethod, r.InterestRate, r.Origin, r.PurchaseTransactionID}
	var err error
	if r.ID == uuid.Nil {
		r.ID, _ = uuid.NewV7()
		if r.forceID != uuid.Nil {
			r.ID, r.forceID = r.forceID, uuid.Nil
		}
		args[0] = r.ID
		// one row is the recurring: it is its own recurring and carries the name (the item save
		// writes the rest of the recurring's own fields right after)
		r.RecurringID = r.ID
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("save rule: no name")
		}
		args[40] = r.Name
		_, err = tx.Exec(ctx, `INSERT INTO recurrings (id, user_id, type, amount,
			account_id, to_account_id, category_id, tag_ids, freq, interval_n, weekdays,
			monthly_mode, month_days, months, month_nth, month_weekday, dates, start_date, end_kind,
			end_date, end_count, total_count, generated_until, status, goal_id, kind, trial_until,
			tracked_from, due_notified_until, notify, auto_accept, auto_accepted_until, paused_from, pause_reason, gaps,
			contact_id, person_name, debt_kind, debt_direction, zero_rounds,
			name, paid_by_contact_id, paid_by_person_name, institution_id, principal, amount_mode, repays_id,
			interest_method, interest_rate, origin, purchase_transaction_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
			        $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27,
			        $28, $29, $30, $31, $32, $33, $34, $35::jsonb, $36, $37, $38, $39, $40, $41, $42, $43, $44, $45, $46, $47, $48, $49, $50, $51)`, args...)
	} else {
		_, err = tx.Exec(ctx, `UPDATE recurrings SET
			type = $3, amount = $4, account_id = $5, to_account_id = $6, category_id = $7, tag_ids = $8,
			freq = $9, interval_n = $10, weekdays = $11, monthly_mode = $12, month_days = $13, months = $14, month_nth = $15,
			month_weekday = $16, dates = $17, start_date = $18, end_kind = $19, end_date = $20, end_count = $21,
			total_count = $22, generated_until = $23, status = $24, goal_id = $25, kind = $26, trial_until = $27,
			tracked_from = $28, due_notified_until = $29, notify = $30, auto_accept = $31, auto_accepted_until = $32, paused_from = $33,
			pause_reason = $34, gaps = $35::jsonb, contact_id = $36, person_name = $37, debt_kind = $38, debt_direction = $39,
			zero_rounds = $40, paid_by_contact_id = $42, paid_by_person_name = $43, institution_id = $44,
			principal = $45, amount_mode = $46, repays_id = $47,
			interest_method = $48, interest_rate = $49, origin = $50, purchase_transaction_id = $51
			WHERE id = $1 AND user_id = $2 AND id = $41`, args...)
	}
	if err != nil {
		return fmt.Errorf("save rule: %w", err)
	}
	return nil
}

func iconJSON(ic *shared.IconCode) ([]byte, error) {
	if ic == nil {
		return nil, nil
	}
	return json.Marshal(ic)
}

type itemRow struct {
	ID            uuid.UUID
	UserID        uuid.UUID
	RuleID        uuid.UUID // NOT NULL since 000068: every item belongs to a setting
	Seq           *int
	Slot          *time.Time // the rule date it was generated for (nil: a manual item)
	Date          time.Time
	Draft         pending.Draft
	Edited        bool
	Manual        bool
	Archived      bool
	ProducedAt    *time.Time
	PendingID     *uuid.UUID
	TransactionID *uuid.UUID
	SavingEntryID *uuid.UUID
	// DebtEntryID — kind debt (0.4.1-2 K3): the person-book entry that fills it.
	DebtEntryID *uuid.UUID
	// ClearedAt — paid without a transaction ("แม่จ่ายให้").
	ClearedAt *time.Time
	// AutoCreatedAt — the transaction was recorded by auto-create.
	AutoCreatedAt *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (it *itemRow) linked() bool {
	return it.PendingID != nil || it.filled()
}

// filled — a transaction, a saving entry or a debt entry fills it (status done).
func (it *itemRow) filled() bool {
	return it.TransactionID != nil || it.SavingEntryID != nil || it.DebtEntryID != nil
}

const itemColumns = `id, user_id, recurring_id, seq, slot, date, draft, edited, manual, archived,
	produced_at, pending_id, transaction_id, saving_entry_id, cleared_at, auto_created_at, created_at, updated_at,
	debt_entry_id`

func scanItem(row pgx.Row) (*itemRow, error) {
	var (
		it    itemRow
		draft []byte
		seq   *int32
	)
	if err := row.Scan(&it.ID, &it.UserID, &it.RuleID, &seq, &it.Slot, &it.Date, &draft, &it.Edited, &it.Manual,
		&it.Archived, &it.ProducedAt, &it.PendingID, &it.TransactionID, &it.SavingEntryID, &it.ClearedAt, &it.AutoCreatedAt, &it.CreatedAt, &it.UpdatedAt,
		&it.DebtEntryID); err != nil {
		return nil, err
	}
	if seq != nil {
		v := int(*seq)
		it.Seq = &v
	}
	if err := json.Unmarshal(draft, &it.Draft); err != nil {
		return nil, fmt.Errorf("item draft: %w", err)
	}
	return &it, nil
}

func getItem(ctx context.Context, q rowQuerier, userID, id uuid.UUID, lock bool) (*itemRow, error) {
	sql := `SELECT ` + itemColumns + ` FROM recurring_items WHERE id = $1 AND user_id = $2`
	if lock {
		sql += ` FOR UPDATE`
	}
	it, err := scanItem(q.QueryRow(ctx, sql, id, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrItemNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("item: %w", err)
	}
	return it, nil
}

func insertItemTx(ctx context.Context, tx pgx.Tx, it *itemRow) (uuid.UUID, error) {
	id, _ := uuid.NewV7()
	if it.ID != uuid.Nil {
		id = it.ID
	}
	it.Draft.Date = ptr(it.Date.Format(dateLayout))
	draft, err := json.Marshal(it.Draft)
	if err != nil {
		return uuid.Nil, err
	}
	var seq *int32
	if it.Seq != nil {
		v := int32(*it.Seq)
		seq = &v
	}
	q := `INSERT INTO recurring_items (id, user_id, recurring_id, seq, slot, date, draft, edited, manual, archived, produced_at,
			pending_id, transaction_id, saving_entry_id, cleared_at, auto_created_at, debt_entry_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`
	if it.Slot != nil {
		q += ` ON CONFLICT (recurring_id, slot) WHERE slot IS NOT NULL DO NOTHING`
	}
	tag, err := tx.Exec(ctx, q, id, it.UserID, it.RuleID, seq, it.Slot, it.Date, draft, it.Edited, it.Manual, it.Archived, it.ProducedAt,
		it.PendingID, it.TransactionID, it.SavingEntryID, it.ClearedAt, it.AutoCreatedAt, it.DebtEntryID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert item: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return uuid.Nil, nil
	}
	it.ID = id
	return id, nil
}

func saveItemTx(ctx context.Context, tx pgx.Tx, it *itemRow) error {
	it.Draft.Date = ptr(it.Date.Format(dateLayout))
	draft, err := json.Marshal(it.Draft)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE recurring_items SET date = $3, draft = $4, edited = $5, archived = $6,
		produced_at = $7, pending_id = $8, transaction_id = $9, saving_entry_id = $10, cleared_at = $11,
		auto_created_at = $12, debt_entry_id = $13 WHERE id = $1 AND user_id = $2`,
		it.ID, it.UserID, it.Date, draft, it.Edited, it.Archived, it.ProducedAt, it.PendingID, it.TransactionID,
		it.SavingEntryID, it.ClearedAt, it.AutoCreatedAt, it.DebtEntryID)
	if err != nil {
		return fmt.Errorf("save item: %w", err)
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

func checkRefsTx(ctx context.Context, q rowQuerier, userID uuid.UUID, typ string, account, toAccount, category *uuid.UUID, tags []uuid.UUID) error {
	for _, acc := range []*uuid.UUID{account, toAccount} {
		if acc == nil {
			continue
		}
		var ok bool
		if err := q.QueryRow(ctx, `SELECT `+shared.ActiveMembershipPredicate("$1", "$2"), *acc, userID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrAccountNotFound
		}
		var archived bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE id = $1 AND status = 'archived')`, *acc).Scan(&archived); err != nil {
			return err
		}
		if archived {
			return transactions.ErrAccountArchived
		}
	}
	if typ == "transfer" && (account == nil || toAccount == nil || *account == *toAccount) {
		return ErrValidation
	}
	if category != nil {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM categories WHERE id = $1 AND user_id = $2
			AND NOT is_system AND type = $3)`, *category, userID, typ).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrInvalidCategory
		}
	}
	if len(tags) > 0 {
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tags WHERE user_id = $1 AND id = ANY($2)`, userID, tags).Scan(&n); err != nil {
			return err
		}
		if n != len(uniqueIDs(tags)) {
			return ErrTagNotFound
		}
	}
	return nil
}

func uniqueIDs(ids []uuid.UUID) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// gapsJSON — the rule's gaps for the jsonb column ([] when none).
func gapsJSON(g []recurrence.Gap) []byte {
	if g == nil {
		g = []recurrence.Gap{}
	}
	b, _ := json.Marshal(g)
	return b
}
