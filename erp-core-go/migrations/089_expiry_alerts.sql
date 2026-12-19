-- =====================================================================
-- Expiry alerts at the till and on New sale (§3.94).
--
-- Additive only: one settings table and one nullable category column.
-- Nothing existing is changed or re-read; the sale path (AddLine,
-- AllocateBatchesFIFO) is untouched and still refuses expired stock
-- exactly as before.
--
-- expiry_alert_settings: the merchant's expiry rule for the popup a
-- cashier sees after scanning or adding a batch-tracked item. A batch the
-- sale will draw from that expires within alert_days is "expiring soon"
-- (shown with its date); a batch past its date, or inside the category's
-- min_shelf_life_days, is "expired" (it can't be sold). No row = enabled
-- with 30 days, so the alert works before anyone opens the settings.
--
-- categories.expiry_alert_days: a category's own alert window (dairy 3
-- days, medicines 90); NULL = the merchant's alert_days. It sits next to
-- the existing categories.min_shelf_life_days (migrations/030), which is
-- the "can't be sold within N days of expiry" rule and is now settable
-- through the same expiry rules screen.
--
-- Both are edited under the existing sales.settings permission.
-- =====================================================================

CREATE TABLE expiry_alert_settings (
    merchant_id  UUID PRIMARY KEY REFERENCES merchants(id),
    enabled      BOOLEAN NOT NULL DEFAULT true,
    alert_days   INTEGER NOT NULL DEFAULT 30 CHECK (alert_days BETWEEN 0 AND 3650),
    updated_by   UUID REFERENCES users(id),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE expiry_alert_settings ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON expiry_alert_settings
    USING (merchant_id = current_setting('app.tenant_id', true)::uuid);
GRANT SELECT, INSERT, UPDATE ON expiry_alert_settings TO erp_app;

ALTER TABLE categories ADD COLUMN expiry_alert_days INTEGER
    CHECK (expiry_alert_days IS NULL OR expiry_alert_days BETWEEN 0 AND 3650);
