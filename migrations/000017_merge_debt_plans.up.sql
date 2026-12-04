-- Debt plans merge into recurrings (owner 2026-12-04: "recurrings เดิมทีมันก็คือเรื่องการ plan อยู่แล้ว").
-- An installment is a recurring (kind installment) carrying the plan's fields; its rounds are the
-- recurring's own rounds. A card plan is an expense on the card (its rounds are paid by the bill, no
-- transaction); a loan is a debt repayment to its institution / person.
ALTER TABLE recurrings
    ADD COLUMN principal               numeric(15,2) CHECK (principal IS NULL OR principal > 0),
    ADD COLUMN interest_method         varchar(10)
        CHECK (interest_method IS NULL OR interest_method IN ('none', 'flat', 'reducing', 'fixed')),
    ADD COLUMN interest_rate           numeric(7,4) CHECK (interest_rate IS NULL OR interest_rate >= 0),
    ADD COLUMN origin                  varchar(10) CHECK (origin IS NULL OR origin IN ('purchase', 'cash')),
    ADD COLUMN purchase_transaction_id uuid REFERENCES transactions(id) ON DELETE SET NULL,
    ADD CONSTRAINT recurrings_plan_fields_check CHECK ((principal IS NULL) = (interest_method IS NULL));

-- every plan becomes a recurring with the same id
INSERT INTO recurrings (id, user_id, type, amount, account_id, institution_id, contact_id, person_name,
    debt_kind, debt_direction, category_id, freq, interval_n, monthly_mode, month_days, start_date, end_kind,
    end_count, status, kind, tracking_type, tracked_from, name, description, note, amount_mode,
    principal, interest_method, interest_rate, origin, purchase_transaction_id, created_at)
SELECT p.id, p.user_id,
    CASE WHEN p.account_id IS NOT NULL THEN 'expense' ELSE 'debt' END,
    COALESCE((SELECT i.amount FROM debt_installments i WHERE i.debt_plan_id = p.id ORDER BY i.seq LIMIT 1), 0),
    p.account_id, p.institution_id,
    CASE WHEN p.account_id IS NULL THEN p.contact_id END,
    CASE WHEN p.account_id IS NULL
         THEN COALESCE(p.person_name, (SELECT x.name FROM institutions x WHERE x.id = p.institution_id)) END,
    CASE WHEN p.account_id IS NULL THEN 'repayment' END,
    -- a repayment rule stores the way back (I owe = I pay back: paid)
    CASE WHEN p.account_id IS NULL THEN CASE p.direction WHEN 'received' THEN 'paid' ELSE 'received' END END,
    CASE WHEN p.account_id IS NOT NULL THEN p.category_id END,
    'monthly', 1, 'day', ARRAY[EXTRACT(DAY FROM p.start_date)::int], p.start_date, 'count',
    (SELECT count(*) FROM debt_installments i WHERE i.debt_plan_id = p.id),
    CASE WHEN p.closed_at IS NULL THEN 'active' ELSE 'archived' END,
    'installment', 'installment', p.start_date, p.name, p.description, p.note, 'fixed',
    p.principal, CASE WHEN p.interest_method = 'manual' THEN 'none' ELSE p.interest_method END,
    p.interest_rate, p.origin, p.purchase_transaction_id, p.created_at
FROM debt_plans p;

-- a ticked or skipped installment becomes a stored round of its recurring
INSERT INTO recurring_items (id, user_id, recurring_id, seq, slot, date, draft, edited, archived,
    produced_at, cleared_at, debt_entry_id)
SELECT gen_random_uuid(), i.user_id, i.debt_plan_id, i.seq, i.due_date, i.due_date,
    jsonb_build_object('amount', i.amount), i.edited, i.skipped,
    i.paid_at, CASE WHEN i.paid_at IS NOT NULL AND i.personal_debt_id IS NULL THEN i.paid_at END,
    i.personal_debt_id
FROM debt_installments i
WHERE i.paid_at IS NOT NULL OR i.skipped;

ALTER TABLE recurrings DROP COLUMN debt_plan_id;
ALTER TABLE personal_debts DROP COLUMN debt_plan_id;
DROP TABLE debt_installments;
DROP TABLE debt_plans;
