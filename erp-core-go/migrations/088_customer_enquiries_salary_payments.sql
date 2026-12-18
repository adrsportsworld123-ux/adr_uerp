-- =====================================================================
-- Customer enquiries, and salary paid to employees (§3.93).
--
-- Additive only: two new registers, two permissions, one account and two
-- journal source types. Nothing existing is changed or re-read.
--
-- customer_enquiries: what a customer asked about (a product, a price,
-- availability, an order, a service, a complaint...), taken at the till
-- (source 'pos') or in the back office ('web_admin'). Optionally linked to
-- a customer on file. It moves forward through
--     new -> reviewed -> acknowledged -> addressed
-- (a step may be skipped; addressing needs a resolution). An addressed
-- enquiry can be reopened (back to 'reviewed', with a reason). Each move
-- stamps who and when, and is a customer_enquiry_events row together with
-- notes, assignment and priority changes: the enquiry's history.
-- enquiries.create takes one (every role); enquiries.manage reviews,
-- acknowledges, addresses, assigns and sees everyone's (Merchant Admin,
-- Branch Manager). Without it, a user sees the enquiries they took.
--
-- salary_payments: salary actually paid to an employee, for a month, by
-- cash, bank transfer or cheque (a cheque goes on the issued-cheque
-- register). Against a finalized payslip it can't exceed the payslip's net
-- pay less what was already paid; without one, a finalized payslip for the
-- same employee and month is linked automatically, so a month is never
-- paid twice by mistake. Posting:
--     Dr 5300 Salaries & Wages (party: the employee)   Cr Cash / Bank
-- Cancelling posts the reverse (and cancels a cheque not yet cleared);
-- nothing is deleted. Payroll runs, payslips and their loan recoveries are
-- untouched.
-- =====================================================================

-- ---------------------------------------------------------------------
-- Customer enquiries
-- ---------------------------------------------------------------------
CREATE TABLE customer_enquiries (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id        UUID NOT NULL REFERENCES merchants(id),
    enquiry_number     TEXT NOT NULL,
    branch_id          UUID REFERENCES branches(id),
    customer_id        UUID REFERENCES customers(id),
    customer_name      TEXT NOT NULL,
    phone              TEXT,
    email              TEXT,
    enquiry_type       TEXT NOT NULL DEFAULT 'product'
                       CHECK (enquiry_type IN ('product', 'price', 'availability', 'order', 'service', 'complaint', 'feedback', 'other')),
    subject            TEXT NOT NULL,
    details            TEXT,
    item_text          TEXT,                         -- the product / item asked about, as said
    quantity           TEXT,                         -- "2 boxes", as said
    preferred_contact  TEXT NOT NULL DEFAULT 'phone'
                       CHECK (preferred_contact IN ('phone', 'whatsapp', 'sms', 'email', 'visit')),
    priority           TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('low', 'normal', 'high', 'urgent')),
    follow_up_on       DATE,
    source             TEXT NOT NULL CHECK (source IN ('pos', 'web_admin')),
    pos_terminal_id    UUID REFERENCES pos_terminals(id),
    status             TEXT NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'reviewed', 'acknowledged', 'addressed')),
    assigned_to        UUID REFERENCES users(id),
    reviewed_at        TIMESTAMPTZ,
    reviewed_by        UUID REFERENCES users(id),
    acknowledged_at    TIMESTAMPTZ,
    acknowledged_by    UUID REFERENCES users(id),
    acknowledged_via   TEXT CHECK (acknowledged_via IN ('phone', 'whatsapp', 'sms', 'email', 'in_person')),
    addressed_at       TIMESTAMPTZ,
    addressed_by       UUID REFERENCES users(id),
    resolution         TEXT,
    idempotency_key    TEXT,
    created_by         UUID REFERENCES users(id),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (merchant_id, enquiry_number),
    CHECK (status <> 'addressed' OR resolution IS NOT NULL)
);
CREATE UNIQUE INDEX uq_customer_enquiries_idem ON customer_enquiries (merchant_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX idx_customer_enquiries_status ON customer_enquiries (merchant_id, status, created_at DESC);
CREATE INDEX idx_customer_enquiries_customer ON customer_enquiries (customer_id) WHERE customer_id IS NOT NULL;
ALTER TABLE customer_enquiries ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON customer_enquiries USING (merchant_id = current_setting('app.tenant_id', true)::uuid);
CREATE POLICY branch_scope ON customer_enquiries AS RESTRICTIVE
    USING (branch_id IS NULL OR app_branch_visible(branch_id))
    WITH CHECK (branch_id IS NULL OR app_branch_visible(branch_id));
GRANT SELECT, INSERT, UPDATE ON customer_enquiries TO erp_app;

CREATE TABLE customer_enquiry_events (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id   UUID NOT NULL REFERENCES merchants(id),
    enquiry_id    UUID NOT NULL REFERENCES customer_enquiries(id),
    event         TEXT NOT NULL CHECK (event IN ('created', 'reviewed', 'acknowledged', 'addressed', 'reopened', 'note', 'updated')),
    from_status   TEXT,
    to_status     TEXT,
    note          TEXT,
    performed_by  UUID REFERENCES users(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_customer_enquiry_events ON customer_enquiry_events (enquiry_id, created_at);
ALTER TABLE customer_enquiry_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON customer_enquiry_events USING (merchant_id = current_setting('app.tenant_id', true)::uuid);
GRANT SELECT, INSERT ON customer_enquiry_events TO erp_app;

INSERT INTO permissions (id, code, description) VALUES
    ('f0000000-0000-0000-0000-000000000081', 'enquiries.create', 'Take a customer enquiry (till or back office) and see the ones you took'),
    ('f0000000-0000-0000-0000-000000000082', 'enquiries.manage', 'See every customer enquiry; review, acknowledge, address, reopen and assign them')
ON CONFLICT (code) DO NOTHING;

-- Merchant Admin gets both; Branch Manager both; POS User takes them.
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE (r.name IN ('Merchant Admin', 'Branch Manager') AND p.code IN ('enquiries.create', 'enquiries.manage'))
   OR (r.name = 'POS User' AND p.code = 'enquiries.create')
ON CONFLICT DO NOTHING;
INSERT INTO role_templates (role_name, permission_code) VALUES
    ('Branch Manager', 'enquiries.create'), ('Branch Manager', 'enquiries.manage'), ('POS User', 'enquiries.create')
ON CONFLICT DO NOTHING;

-- ---------------------------------------------------------------------
-- Salary paid
-- ---------------------------------------------------------------------
INSERT INTO chart_of_accounts (merchant_id, code, name, account_type, is_system)
SELECT DISTINCT c.merchant_id, '5300', 'Salaries & Wages', 'expense', true
FROM chart_of_accounts c
WHERE c.code = '1001'
ON CONFLICT (merchant_id, code) DO NOTHING;

CREATE TABLE salary_payments (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    merchant_id      UUID NOT NULL REFERENCES merchants(id),
    payment_number   TEXT NOT NULL,
    user_id          UUID NOT NULL REFERENCES users(id),
    branch_id        UUID REFERENCES branches(id),
    payslip_id       UUID REFERENCES payslips(id),
    payroll_run_id   UUID REFERENCES payroll_runs(id),
    period_month     SMALLINT NOT NULL CHECK (period_month BETWEEN 1 AND 12),
    period_year      SMALLINT NOT NULL CHECK (period_year BETWEEN 2000 AND 2100),
    amount           NUMERIC(14,2) NOT NULL CHECK (amount > 0),
    paid_on          DATE NOT NULL,
    method           TEXT NOT NULL CHECK (method IN ('cash', 'bank_transfer', 'cheque')),
    bank_account_id  UUID REFERENCES bank_accounts(id),
    issued_cheque_id UUID REFERENCES issued_cheques(id),
    reference_no     TEXT,
    notes            TEXT,
    status           TEXT NOT NULL DEFAULT 'posted' CHECK (status IN ('posted', 'cancelled')),
    cancel_reason    TEXT,
    cancelled_at     TIMESTAMPTZ,
    cancelled_by     UUID REFERENCES users(id),
    idempotency_key  TEXT,
    created_by       UUID REFERENCES users(id),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (merchant_id, payment_number),
    CHECK (method <> 'cash' OR bank_account_id IS NULL),
    CHECK (status <> 'cancelled' OR cancel_reason IS NOT NULL)
);
CREATE UNIQUE INDEX uq_salary_payments_idem ON salary_payments (merchant_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX idx_salary_payments_user ON salary_payments (merchant_id, user_id, period_year, period_month);
CREATE INDEX idx_salary_payments_payslip ON salary_payments (payslip_id) WHERE payslip_id IS NOT NULL;
ALTER TABLE salary_payments ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON salary_payments USING (merchant_id = current_setting('app.tenant_id', true)::uuid);
GRANT SELECT, INSERT, UPDATE ON salary_payments TO erp_app;

ALTER TABLE journal_entries DROP CONSTRAINT journal_entries_source_type_check;
ALTER TABLE journal_entries ADD CONSTRAINT journal_entries_source_type_check
    CHECK (source_type IN ('sale', 'sale_void', 'purchase_bill', 'bill_payment', 'purchase_return',
                           'inventory_adjustment', 'manual', 'receivable_payment', 'cash_reconciliation',
                           'payment_gateway_settlement', 'payment_gateway_settlement_reversal',
                           'inventory_reconciliation', 'sales_return', 'cash_movement', 'payment_correction',
                           'manual_reversal', 'cheque_bounce', 'loan_disbursement', 'loan_repayment',
                           'expense', 'expense_payment', 'expense_cancel', 'partner_pay_in', 'partner_pay_out',
                           'farm_use', 'farm_output', 'farm_close', 'farm_cancel',
                           'salary_payment', 'salary_payment_cancel'));
