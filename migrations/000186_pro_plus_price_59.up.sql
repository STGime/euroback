-- Pro+ is €59/mo per project (was €49 in 000177). Only new checkouts
-- read plan_limits.price_cents; a subscription keeps the price it was
-- created with (subscriptions.price_cents).
UPDATE public.plan_limits
   SET price_cents = 5900
 WHERE plan = 'pro_plus';
