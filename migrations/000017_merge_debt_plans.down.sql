-- Back to separate debt plans: the tables come back EMPTY (the plans stay as installment recurrings).
CREATE TABLE debt_plans (
    id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id                 uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name                    varchar(100) NOT NULL,
    description             text,
    note                    text,
    category_id             uuid REFERENCES categories(id) ON DELETE SET NULL,
    direction               varchar(20) NOT NULL CHECK (direction IN ('paid', 'received')),
    account_id              uuid REFERENCES accounts(id) ON DELETE CASCADE,
    institution_id          uuid REFERENCES institutions(id) ON DELETE RESTRICT,
    contact_id              uuid REFERENCES contacts(id) ON DELETE SET NULL,
    person_name             varchar(100),
    origin                  varchar(10) NOT NULL DEFAULT 'purchase' CHECK (origin IN ('purchase', 'cash')),
    principal               numeric(15,2) NOT NULL CHECK (principal > 0),
    count                   integer NOT NULL CHECK (count >= 1),
    start_date              date NOT NULL,
    interest_method         varchar(10) NOT NULL,
    interest_rate           numeric(7,4),
    installment_amount      numeric(15,2),
    purchase_transaction_id uuid REFERENCES transactions(id) ON DELETE SET NULL,
    closed_at               timestamptz,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE debt_installments (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    debt_plan_id     uuid NOT NULL REFERENCES debt_plans(id) ON DELETE CASCADE,
    seq              integer NOT NULL CHECK (seq >= 1),
    due_date         date NOT NULL,
    amount           numeric(15,2) NOT NULL CHECK (amount >= 0),
    principal        numeric(15,2) NOT NULL CHECK (principal >= 0),
    interest         numeric(15,2) NOT NULL CHECK (interest >= 0),
    paid_at          timestamptz,
    skipped          boolean NOT NULL DEFAULT false,
    personal_debt_id uuid REFERENCES personal_debts(id) ON DELETE SET NULL,
    edited           boolean NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (debt_plan_id, seq),
    CHECK (paid_at IS NULL OR NOT skipped)
);
ALTER TABLE personal_debts ADD COLUMN debt_plan_id uuid REFERENCES debt_plans(id) ON DELETE SET NULL;
ALTER TABLE recurrings ADD COLUMN debt_plan_id uuid REFERENCES debt_plans(id) ON DELETE CASCADE;

ALTER TABLE recurrings DROP CONSTRAINT recurrings_plan_fields_check,
    DROP COLUMN purchase_transaction_id,
    DROP COLUMN origin,
    DROP COLUMN interest_rate,
    DROP COLUMN interest_method,
    DROP COLUMN principal;
