-- Back to recurrings -> rules: every recurring gets one rule with its own id.
UPDATE pending_transactions SET draft = (draft - 'recurring_id') || jsonb_build_object('recurring_rule_id', draft->'recurring_id')
WHERE draft ? 'recurring_id';

ALTER TABLE personal_debts DROP CONSTRAINT personal_debts_recurring_id_fkey;
ALTER INDEX idx_recurring_items_recurring_slot RENAME TO idx_recurring_items_rule_slot;
ALTER INDEX idx_recurring_items_recurring RENAME TO idx_recurring_items_rule;
ALTER TABLE recurring_items RENAME CONSTRAINT recurring_items_recurring_id_fkey TO recurring_items_recurring_rule_id_fkey;
ALTER TABLE recurring_items RENAME COLUMN recurring_id TO recurring_rule_id;

ALTER TABLE recurrings DROP CONSTRAINT recurrings_tracking_type_check;
ALTER TABLE recurrings RENAME CONSTRAINT recurrings_repays_id_fkey TO recurring_rules_repays_reminder_id_fkey;
ALTER TABLE recurrings RENAME COLUMN repays_id TO repays_rule_id;
DO $$
DECLARE c record;
BEGIN
    FOR c IN SELECT conname FROM pg_constraint
             WHERE conrelid = 'recurrings'::regclass AND conname LIKE 'recurrings\_%' LOOP
        EXECUTE format('ALTER TABLE recurrings RENAME CONSTRAINT %I TO %I',
            c.conname, 'recurring_rules_' || substr(c.conname, length('recurrings_') + 1));
    END LOOP;
    FOR c IN SELECT indexname FROM pg_indexes
             WHERE tablename = 'recurrings' AND indexname LIKE 'idx\_recurrings\_%' LOOP
        EXECUTE format('ALTER INDEX %I RENAME TO %I',
            c.indexname, 'idx_recurring_rules_' || substr(c.indexname, length('idx_recurrings_') + 1));
    END LOOP;
END $$;
ALTER TABLE recurrings RENAME TO recurring_rules;

CREATE TABLE recurrings (
    id uuid PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name varchar(100) NOT NULL,
    description text,
    note text,
    icon_code jsonb,
    status varchar(20) NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'archived')),
    tracking_type varchar(20) NOT NULL DEFAULT 'other'
        CHECK (tracking_type IN ('bill', 'subscription', 'installment', 'credit_card', 'person_debt', 'income', 'saving', 'other')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_recurrings_user ON recurrings (user_id, status);
INSERT INTO recurrings (id, user_id, name, description, note, icon_code, status, tracking_type, created_at, updated_at)
SELECT id, user_id, name, description, note, icon_code, status, tracking_type, created_at, updated_at FROM recurring_rules;

ALTER TABLE recurring_rules ADD COLUMN recurring_id uuid REFERENCES recurrings(id) ON DELETE CASCADE;
UPDATE recurring_rules SET recurring_id = id;
ALTER TABLE recurring_rules ALTER COLUMN recurring_id SET NOT NULL;
CREATE INDEX idx_recurring_rules_recurring ON recurring_rules (recurring_id);
ALTER TABLE recurring_rules DROP COLUMN name, DROP COLUMN description, DROP COLUMN note, DROP COLUMN icon_code,
    DROP COLUMN tracking_type;

CREATE FUNCTION recurring_drop_empty() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM recurrings g WHERE g.id = OLD.recurring_id
        AND NOT EXISTS (SELECT 1 FROM recurring_rules r WHERE r.recurring_id = OLD.recurring_id);
    RETURN OLD;
END $$;
CREATE TRIGGER recurring_rules_drop_empty AFTER DELETE ON recurring_rules
    FOR EACH ROW EXECUTE FUNCTION recurring_drop_empty();

ALTER TABLE personal_debts ADD CONSTRAINT personal_debts_recurring_id_fkey
    FOREIGN KEY (recurring_id) REFERENCES recurrings(id) ON DELETE SET NULL;
