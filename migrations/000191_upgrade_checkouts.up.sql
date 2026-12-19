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
    project_id                   uuid        NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    owner_id                     uuid        NOT NULL REFERENCES public.platform_users(id) ON DELETE CASCADE,
    from_plan                    text        NOT NULL CHECK (from_plan IN ('free', 'pro')),
    to_plan                      text        NOT NULL CHECK (to_plan IN ('pro_plus')),
    -- The Pro subscription the credit is for (NULL from Free).
    pro_subscription_id          uuid        REFERENCES public.subscriptions(id),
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
    -- Set when the upgrade starts / when cutover swaps the subscriptions /
    -- when a rollback restores the Pro subscription.
    pro_plus_subscription_id     uuid        REFERENCES public.subscriptions(id),
    restored_pro_subscription_id uuid        REFERENCES public.subscriptions(id),
    state                        text        NOT NULL DEFAULT 'open'
                                             CHECK (state IN ('open', 'paid', 'upgrading', 'swap_pending', 'done',
                                                              'rollback_pending', 'rolled_back',
                                                              'expired', 'failed_payment', 'reversed',
                                                              'refund_pending', 'refunded')),
    error                        text,
    created_at                   timestamptz NOT NULL DEFAULT now(),
    updated_at                   timestamptz NOT NULL DEFAULT now(),
    expires_at                   timestamptz NOT NULL DEFAULT now() + interval '24 hours'
);

-- One unfinished checkout per project (concurrent clicks, a second
-- checkout while one is being paid or moved).
CREATE UNIQUE INDEX ux_upgrade_checkouts_project_open
    ON public.upgrade_checkouts (project_id)
    WHERE state IN ('open', 'paid', 'upgrading', 'swap_pending', 'rollback_pending', 'refund_pending');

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
GRANT SELECT, INSERT, UPDATE ON public.upgrade_checkouts TO eurobase_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.invoice_lines TO eurobase_gateway;
