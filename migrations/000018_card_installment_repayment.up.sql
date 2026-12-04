-- A card installment is a debt repayment to the card (owner 2026-12-04: "การผ่อนบัตร มันก็คือ recurring
-- จ่ายหนี้"). The card moves from account_id (the wallet an expense left) to to_account_id (the creditor);
-- a round is paid from the wallet picked when it is confirmed (a transfer into the card), and the card's
-- bill counts it as paid. A round the old rule read as paid (billed, nothing stored) reads due again.
UPDATE recurrings r SET
    type = 'debt',
    kind = 'debt',
    to_account_id = r.account_id,
    account_id = NULL,
    debt_kind = 'repayment',
    debt_direction = 'paid',
    person_name = (SELECT a.name FROM accounts a WHERE a.id = r.account_id)
WHERE r.principal IS NOT NULL AND r.type = 'expense' AND r.account_id IS NOT NULL;
