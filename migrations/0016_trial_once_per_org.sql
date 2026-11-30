-- A free trial belongs to the organization, not to the plan it was started
-- from. QuoteForOrg already refuses a second trial in the common case; this
-- partial index closes the concurrent request race where two plans both pass
-- the quote check before either order is inserted.
create unique index if not exists orders_one_trial_per_org
  on billing.orders (org_id)
  where sku like 'trial_%' and status not in ('expired', 'failed');
