-- Back to a card installment as an expense on the card (rounds paid by the bill).
UPDATE recurrings r SET
    type = 'expense',
    kind = 'installment',
    account_id = r.to_account_id,
    to_account_id = NULL,
    debt_kind = NULL,
    debt_direction = NULL,
    person_name = NULL,
    contact_id = NULL
WHERE r.principal IS NOT NULL AND r.type = 'debt' AND r.to_account_id IS NOT NULL;
