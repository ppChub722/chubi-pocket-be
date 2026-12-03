-- Rules are dropped (owner 2026-12-01): one recurring = one template, like common money apps. The
-- rule row becomes the recurring; it takes its old recurring's name, description, note, icon and
-- tracking type. A recurring's first rule already shares its id, so every stored link stays valid;
-- a second rule becomes a recurring of its own under the same name.

-- 1. the recurring's own fields move onto its rules
ALTER TABLE recurring_rules
    ADD COLUMN name varchar(100),
    ADD COLUMN description text,
    ADD COLUMN note text,
    ADD COLUMN icon_code jsonb,
    ADD COLUMN tracking_type varchar(20) NOT NULL DEFAULT 'other';

UPDATE recurring_rules r SET
    name = g.name, description = g.description, note = g.note, icon_code = g.icon_code,
    tracking_type = g.tracking_type,
    status = CASE
        WHEN g.status = 'archived' OR r.status = 'archived' THEN 'archived'
        WHEN g.status = 'paused' OR r.status = 'paused' THEN 'paused'
        ELSE 'active' END,
    pause_reason = CASE WHEN g.status = 'paused' AND r.status = 'active' THEN COALESCE(r.pause_reason, 'manual')
        ELSE r.pause_reason END,
    paused_from = CASE WHEN g.status = 'paused' AND r.status = 'active' THEN COALESCE(r.paused_from, CURRENT_DATE)
        ELSE r.paused_from END
FROM recurrings g WHERE g.id = r.recurring_id;

ALTER TABLE recurring_rules ALTER COLUMN name SET NOT NULL;

-- 2. drop the old recurrings table
ALTER TABLE personal_debts DROP CONSTRAINT personal_debts_recurring_id_fkey;
DROP TRIGGER recurring_rules_drop_empty ON recurring_rules;
DROP FUNCTION recurring_drop_empty();
ALTER TABLE recurring_rules DROP COLUMN recurring_id;
DROP TABLE recurrings;

-- 3. the rule table is the recurrings table
ALTER TABLE recurring_rules RENAME TO recurrings;
ALTER TABLE recurrings RENAME COLUMN repays_rule_id TO repays_id;
ALTER TABLE recurrings RENAME CONSTRAINT recurring_rules_repays_reminder_id_fkey TO recurrings_repays_id_fkey;
DO $$
DECLARE c record;
BEGIN
    FOR c IN SELECT conname FROM pg_constraint
             WHERE conrelid = 'recurrings'::regclass AND conname LIKE 'recurring\_rules\_%' LOOP
        EXECUTE format('ALTER TABLE recurrings RENAME CONSTRAINT %I TO %I',
            c.conname, 'recurrings_' || substr(c.conname, length('recurring_rules_') + 1));
    END LOOP;
    FOR c IN SELECT indexname FROM pg_indexes
             WHERE tablename = 'recurrings' AND indexname LIKE 'idx\_recurring\_rules\_%' LOOP
        EXECUTE format('ALTER INDEX %I RENAME TO %I',
            c.indexname, 'idx_recurrings_' || substr(c.indexname, length('idx_recurring_rules_') + 1));
    END LOOP;
END $$;
ALTER TABLE recurrings ADD CONSTRAINT recurrings_tracking_type_check
    CHECK (tracking_type IN ('bill', 'subscription', 'installment', 'credit_card', 'person_debt', 'income', 'saving', 'other'));

-- 4. rounds, debts and pending drafts point at the recurring
ALTER TABLE recurring_items RENAME COLUMN recurring_rule_id TO recurring_id;
ALTER TABLE recurring_items RENAME CONSTRAINT recurring_items_recurring_rule_id_fkey TO recurring_items_recurring_id_fkey;
ALTER INDEX idx_recurring_items_rule RENAME TO idx_recurring_items_recurring;
ALTER INDEX idx_recurring_items_rule_slot RENAME TO idx_recurring_items_recurring_slot;

UPDATE personal_debts SET recurring_id = NULL
WHERE recurring_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM recurrings g WHERE g.id = personal_debts.recurring_id);
ALTER TABLE personal_debts ADD CONSTRAINT personal_debts_recurring_id_fkey
    FOREIGN KEY (recurring_id) REFERENCES recurrings(id) ON DELETE SET NULL;

UPDATE pending_transactions SET draft = (draft - 'recurring_rule_id') || jsonb_build_object('recurring_id', draft->'recurring_rule_id')
WHERE draft ? 'recurring_rule_id';
