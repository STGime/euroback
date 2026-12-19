-- Paid upgrades onto a database of its own (#685, step 4, PR 1 of 3).
-- Nothing writes these yet; the checkout, webhook and sweeps come in the
-- next PRs behind PRO_PLUS_UPGRADE_ENABLED.
--
-- upgrade_checkouts: one row per upgrade a customer pays for. The Pro+
-- subscription can't exist next to the Pro one before the move
-- (idx_subscriptions_project_live allows one live row per project), so
-- the payment is tracked here until cutover swaps the two rows.
-- States:
--   open → paid → upgrading → swap_pending → done
--   done → rollback_pending → rolled_back           (admin rollback)
--   open → expired | failed_payment                 (payment didn't go through)
--   paid | upgrading → refund_pending → refunded    (upgrade failed)
--   expired | failed_payment → refund_pending       (a payment that arrived late)
--   any before done → reversed                      (refund or chargeback seen on the payment)
-- credit_cents: unused whole days of the current Pro period, pro rata of
-- what was paid for it, rounded down to whole euros.
--
-- invoice_lines: invoices had exactly one line (the subscription for the
-- period, from the invoice row itself). An invoice with lines prints
-- them instead; amounts may be negative (a credit). Invoices without
-- lines print as before.
--
-- No explicit BEGIN/COMMIT: golang-migrate wraps the file.

CREATE TABLE public.upgrade_checkouts (
    id                           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    -- SET NULL: a checkout is a payment record (one may still be owed a
    -- refund); deleting the project must not erase it. The checkout path
    -- also refuses a project delete while a checkout is unfinished.
    project_id                   uuid        REFERENCES public.projects(id) ON DELETE SET NULL,
    -- The payer at checkout. Kept as a record if that account is deleted
    -- later (e.g. after a handover), like invoices.billed_to_user_id.
    owner_id                     uuid        REFERENCES public.platform_users(id) ON DELETE SET NULL,
    from_plan                    text        NOT NULL CHECK (from_plan IN ('free', 'pro')),
    to_plan                      text        NOT NULL CHECK (to_plan IN ('pro_plus')),
    -- The Pro subscription the credit is for (NULL from Free).
    pro_subscription_id          uuid        REFERENCES public.subscriptions(id) ON DELETE SET NULL,
    pro_period_start             timestamptz,
    pro_period_end               timestamptz,
    pro_paid_cents               integer     CHECK (pro_paid_cents >= 0),
    credit_cents                 integer     NOT NULL DEFAULT 0 CHECK (credit_cents >= 0 AND credit_cents % 100 = 0),
    credit_days                  integer     NOT NULL DEFAULT 0 CHECK (credit_days >= 0),
    period_days                  integer     CHECK (period_days > 0),
    price_cents                  integer     NOT NULL CHECK (price_cents > 0),
    amount_cents                 integer     NOT NULL CHECK (amount_cents > 0 AND amount_cents = price_cents - credit_cents),
    mollie_payment_id            text        UNIQUE,
    mollie_mandate_id            text,
    invoice_id                   uuid        REFERENCES public.invoices(id) ON DELETE SET NULL,
    paid_at                      timestamptz,
    -- The refund of this payment (upgrade failed, rollback, late payment):
    -- recorded so a retried sweep never refunds twice.
    refund_mollie_id             text        UNIQUE,
    refunded_cents               integer     CHECK (refunded_cents > 0),
    refunded_at                  timestamptz,
    -- Set when the upgrade starts / when cutover swaps the subscriptions /
    -- when a rollback restores the Pro subscription.
    pro_plus_subscription_id     uuid        REFERENCES public.subscriptions(id) ON DELETE SET NULL,
    restored_pro_subscription_id uuid        REFERENCES public.subscriptions(id) ON DELETE SET NULL,
    state                        text        NOT NULL DEFAULT 'open'
                                             CHECK (state IN ('open', 'paid', 'upgrading', 'swap_pending', 'done',
                                                              'rollback_pending', 'rolled_back',
                                                              'expired', 'failed_payment', 'reversed',
                                                              'refund_pending', 'refunded')),
    error                        text,
    created_at                   timestamptz NOT NULL DEFAULT now(),
    updated_at                   timestamptz NOT NULL DEFAULT now(),
    expires_at                   timestamptz NOT NULL DEFAULT now() + interval '24 hours',
    CHECK (period_days IS NULL OR credit_days <= period_days),
    -- From Free there is nothing to credit.
    CHECK (from_plan <> 'free' OR (credit_cents = 0 AND credit_days = 0 AND pro_subscription_id IS NULL))
);

CREATE OR REPLACE FUNCTION public.upgrade_checkouts_touch_updated_at()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END $$;
REVOKE EXECUTE ON FUNCTION public.upgrade_checkouts_touch_updated_at() FROM PUBLIC;

CREATE TRIGGER trg_upgrade_checkouts_touch_updated_at
    BEFORE UPDATE ON public.upgrade_checkouts
    FOR EACH ROW EXECUTE FUNCTION public.upgrade_checkouts_touch_updated_at();

-- One unfinished checkout per project (concurrent clicks, a second
-- checkout while one is being paid or moved). A refund still owed
-- (refund_pending) doesn't block a new checkout: a late payment for an
-- expired checkout must be refundable while the customer starts another.
CREATE UNIQUE INDEX ux_upgrade_checkouts_project_open
    ON public.upgrade_checkouts (project_id)
    WHERE state IN ('open', 'paid', 'upgrading', 'swap_pending', 'rollback_pending');

-- The billing sweep's work list.
CREATE INDEX ix_upgrade_checkouts_pending
    ON public.upgrade_checkouts (state, updated_at)
    WHERE state IN ('open', 'paid', 'upgrading', 'swap_pending', 'rollback_pending', 'refund_pending');

ALTER TABLE public.project_upgrades
    ADD COLUMN IF NOT EXISTS checkout_id uuid UNIQUE REFERENCES public.upgrade_checkouts(id) ON DELETE SET NULL;

CREATE TABLE public.invoice_lines (
    invoice_id   uuid        NOT NULL REFERENCES public.invoices(id) ON DELETE CASCADE,
    position     smallint    NOT NULL CHECK (position >= 1),
    description  text        NOT NULL,
    period_start timestamptz,
    period_end   timestamptz,
    amount_cents integer     NOT NULL,
    PRIMARY KEY (invoice_id, position)
);

-- Explicit, not only the migrator's default privileges: the billing
-- webhook (gateway pool) writes both tables; the upgrade worker and the
-- invoice renderer use the developer pool (member of the migrator).
-- Exactly these (REVOKE ALL first: the default privileges would add
-- DELETE): checkouts are a payment record, never deleted by the gateway.
REVOKE ALL ON public.upgrade_checkouts FROM eurobase_gateway;
GRANT SELECT, INSERT, UPDATE ON public.upgrade_checkouts TO eurobase_gateway;
-- Lines of an issued invoice are written once.
REVOKE ALL ON public.invoice_lines FROM eurobase_gateway;
GRANT SELECT, INSERT ON public.invoice_lines TO eurobase_gateway;
