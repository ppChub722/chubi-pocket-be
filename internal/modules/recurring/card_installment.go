package recurring

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ppChub722/chubi-pocket-be/internal/modules/transactions"
	"github.com/ppChub722/chubi-pocket-be/internal/platform/apierr"
)

// CardInstallmentTx — quick create "ผ่อน": the purchase is on the card at full price; this makes its
// installment recurring: a debt repayment to the card (2026-12-04), count rounds on the card's
// statement day from its next statement, each in the card's bill. Wired into
// transactions.WithInstallments; answers the recurring's id.
func (s *Service) CardInstallmentTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID, purchase transactions.TransactionDetail,
	in transactions.InstallmentRequest) (uuid.UUID, error) {
	if purchase.AccountID == nil {
		return uuid.Nil, transactions.ErrInstallmentInvalid
	}
	if in.Count < 1 || in.Count > 600 {
		return uuid.Nil, apierr.Wrap(transactions.ErrInstallmentInvalid, "invalid installment", apierr.Field("installment.count", apierr.FieldInvalid))
	}
	var statement *int32
	if err := tx.QueryRow(ctx, `SELECT statement_date FROM accounts WHERE id = $1`, *purchase.AccountID).Scan(&statement); err != nil {
		return uuid.Nil, err
	}
	bought, err := parseDate(purchase.Date)
	if err != nil {
		return uuid.Nil, err
	}
	first := addMonths(bought, 1)
	if statement != nil {
		first = nextDay(bought, int(*statement))
	}
	if in.FirstDue != nil {
		if first, err = parseDate(*in.FirstDue); err != nil {
			return uuid.Nil, apierr.Wrap(transactions.ErrInstallmentInvalid, "invalid first_due", apierr.Field("installment.first_due", apierr.FieldInvalid))
		}
	}
	method := in.InterestMethod
	if method == "" {
		method = "none"
	}
	name := planName(purchase.Description, purchase.Category)
	count := in.Count
	today, err := s.today(ctx, userID, "")
	if err != nil {
		return uuid.Nil, err
	}
	line := LineInput{Type: ptr(TypeDebt), DebtKind: ptr(DebtKindRepayment), DebtDirection: ptr("received"),
		Counterparty: &CounterpartyInput{AccountID: purchase.AccountID}, CategoryID: purchase.CategoryID,
		Amount: in.InstallmentAmount,
		Schedule: &Schedule{RecurrenceRule: RecurrenceRule{Freq: "monthly", Interval: 1, Monthly: &Monthly{Mode: "day"},
			MonthDays: []int{first.Day()}}, StartDate: first.Format(dateLayout), End: &RecurrenceEnd{Kind: "count", Count: &count}},
		Plan: &LinePlanInput{Principal: purchase.Amount, InterestMethod: method, InterestRate: in.InterestRate}}
	id, _, err := s.createRecurringTx(ctx, tx, userID, RecurringInput{Name: &name, TrackingType: ptr("installment"),
		Lines: []LineInput{line}}, minDate(today, first))
	if err != nil {
		if errors.Is(err, ErrPlanInvalid) {
			fields := apierr.FieldsOf(err)
			for i := range fields {
				fields[i].Field = "installment." + strings.TrimPrefix(fields[i].Field, "plan.")
			}
			return uuid.Nil, apierr.Wrap(transactions.ErrInstallmentInvalid, "invalid installment", fields...)
		}
		if errors.Is(err, ErrValidation) {
			return uuid.Nil, transactions.ErrInstallmentInvalid
		}
		return uuid.Nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE recurrings SET purchase_transaction_id = $2 WHERE id = $1`, id, purchase.ID); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func minDate(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// nextDay — the first day-of-month day after d (a short month clamps).
func nextDay(d time.Time, day int) time.Time {
	c := clampDay(d.Year(), d.Month(), day)
	if !c.After(d) {
		c = clampDay(d.Year(), d.Month()+1, day)
	}
	return c
}

func clampDay(y int, m time.Month, day int) time.Time {
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}
