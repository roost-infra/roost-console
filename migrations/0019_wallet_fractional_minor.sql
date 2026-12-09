-- Relay prices in milli-credits (1000 minor = 1 credit), but the wallet stores
-- whole credits. Rounding every settlement up overcharged users by ~0.5 credit
-- per request. Keep the sub-credit remainder on the wallet so the next settle
-- consumes it instead of rounding again.
alter table billing.wallets
  add column if not exists fractional_minor bigint not null default 0;

alter table billing.wallets
  drop constraint if exists wallets_fractional_minor_check;

alter table billing.wallets
  add constraint wallets_fractional_minor_check
  check (fractional_minor >= 0 and fractional_minor < 1000);
