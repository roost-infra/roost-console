package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testPriceBookVersion = "test-v2-book"
	testSettingsVersion  = "test-settings-v2"
)

// pricingV2TestPool connects to the optional test database and skips when the
// V2 schema is not applied yet.
func pricingV2TestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := os.Getenv("ROOST_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set ROOST_TEST_DATABASE_URL to run the pricing v2 database tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping: %v", err)
	}
	var table string
	if err := pool.QueryRow(ctx, `select coalesce(to_regclass('billing.price_book')::text,'')`).Scan(&table); err != nil {
		pool.Close()
		t.Fatalf("check schema: %v", err)
	}
	if table == "" {
		pool.Close()
		t.Skip("billing.price_book is missing: apply migrations through 0015")
	}
	t.Cleanup(pool.Close)
	return pool
}

// seedPricingV2Settings writes the contract defaults, publishes a settings
// snapshot under testSettingsVersion and points settings.version at it.
func seedPricingV2Settings(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	keys := map[string]string{
		"fx.usd_to_credits":                "720",
		"billing.credit_yuan":              "0.01",
		"billing.rounding":                 `"ceil"`,
		"billing.min_charge_credits":       "1",
		"compression.user_share_bps":       "2500",
		"compression.min_net_gain_credits": "1",
		"sandbox.markup_bps":               "13000",
		"sandbox.disk_free_gib":            "5",
		"tools.search.price_minor":         "7",
		"tools.fetch.price_minor":          "7",
		"memory.call.price_credits":        "1",
	}
	for key, value := range keys {
		if _, err := pool.Exec(ctx, `
			insert into billing.settings(key,value) values ($1,$2::jsonb)
			on conflict (key) do update set value=excluded.value, updated_at=now()`, key, value); err != nil {
			t.Fatalf("seed setting %s: %v", key, err)
		}
	}
	if _, err := pool.Exec(ctx, `
		insert into billing.settings(key,value) values ('settings.version', to_jsonb($1::text))
		on conflict (key) do update set value=excluded.value, updated_at=now()`, testSettingsVersion); err != nil {
		t.Fatalf("seed settings.version: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		insert into billing.settings_versions(version,snapshot)
		select $1, coalesce(jsonb_object_agg(key,value), '{}'::jsonb) from billing.settings
		on conflict (version) do nothing`, testSettingsVersion); err != nil {
		t.Fatalf("publish settings snapshot: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `delete from billing.settings_versions where version=$1`, testSettingsVersion)
	})
}

// seedPricingV2Book inserts one immutable book version with the contract's
// golden Sonnet 5.5 prices and no peak window (tests are time independent).
func seedPricingV2Book(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	seedPricingV2BookVersion(t, pool, testPriceBookVersion, nil)
}

// seedPricingV2BookVersion inserts the golden Sonnet 5.5 schedule for one
// version, plus a peak window over the given ISO weekdays when provided.
func seedPricingV2BookVersion(t *testing.T, pool *pgxpool.Pool, version string, peakWeekdays []int) {
	t.Helper()
	ctx := context.Background()
	effective := time.Now().Add(-time.Hour).UTC()
	rows := []struct {
		component string
		retail    int64
		cost      int64
	}{
		{ComponentInput, 1_122_500, 544_000},
		{ComponentOutput, 5_610_000, 2_720_000},
		{ComponentCacheRead, 57_500, 27_200},
		{ComponentCacheWrite, 0, 680_000},
	}
	for _, row := range rows {
		if _, err := pool.Exec(ctx, `
			insert into billing.price_book
				(version,model,currency,component,tier_max_input,retail_minor_per_million,
				 cost_minor_per_million,cost_currency,effective_from)
			values ($1,'claude-sonnet-5.5','CREDIT',$2,0,$3,$4,'CNY',$5)
			on conflict (version,model,component,tier_max_input) do nothing`,
			version, row.component, row.retail, row.cost, effective); err != nil {
			t.Fatalf("seed price book: %v", err)
		}
	}
	if len(peakWeekdays) > 0 {
		weekdays := make([]int16, len(peakWeekdays))
		for i, day := range peakWeekdays {
			weekdays[i] = int16(day)
		}
		if _, err := pool.Exec(ctx, `
			insert into billing.price_book_peak
				(version,model,weekdays,start_minute,end_minute,timezone,multiplier_bps)
			values ($1,'claude-sonnet-5.5',$2,540,1080,'Asia/Shanghai',12000)
			on conflict (version,model,weekdays,start_minute,end_minute) do nothing`,
			version, weekdays); err != nil {
			t.Fatalf("seed price book peak: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `delete from billing.price_book where version=$1`, version)
		_, _ = pool.Exec(context.Background(), `delete from billing.price_book_peak where version=$1`, version)
	})
}

func insertDSAlphaLease(t *testing.T, pool *pgxpool.Pool, orgID, runRef string, reserved int64, status string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pool.QueryRow(ctx, `
		insert into billing.usage_leases
			(org_id,product,run_ref,reserved_credits,status,expires_at,price_version,settings_version)
		values ($1,'dsalpha',$2,$3,$4,now()+interval '1 hour',$5,$6)
		returning id`, orgID, runRef, reserved, status, testPriceBookVersion, testSettingsVersion).Scan(&id); err != nil {
		t.Fatalf("insert dslpha lease: %v", err)
	}
	if status == "active" {
		if _, err := pool.Exec(ctx, `
			update billing.wallets set reserved_credits=reserved_credits+$2,version=version+1 where org_id=$1`,
			orgID, reserved); err != nil {
			t.Fatalf("reserve for dslpha lease: %v", err)
		}
	}
	return id
}

func walletState(t *testing.T, pool *pgxpool.Pool, orgID string) (balance, reserved int64) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `
		select balance_credits,reserved_credits from billing.wallets where org_id=$1`, orgID).
		Scan(&balance, &reserved); err != nil {
		t.Fatalf("read wallet: %v", err)
	}
	return balance, reserved
}

// fractionalMinor returns the sub-credit value the wallet is still carrying.
// Settlements debit whole credits and park the remainder here, so this column is
// the only record of the fraction of a credit a user has already paid for.
func fractionalMinor(t *testing.T, pool *pgxpool.Pool, orgID string) int64 {
	t.Helper()
	var carried int64
	if err := pool.QueryRow(context.Background(), `
		select fractional_minor from billing.wallets where org_id=$1`, orgID).
		Scan(&carried); err != nil {
		t.Fatalf("read fractional_minor: %v", err)
	}
	return carried
}

func TestRelaySettleV2DBPartialDebtAndExpired(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	// The priced amount is 179.595 credits, the wallet only has 150: the debit is
	// capped at 150 and the remaining 30 become a debt. Amount reports the debit.
	orgID := newSandboxTestOrg(t, pool, 150)
	requestID := "req-" + uuid.NewString()
	reservation, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
		OrgID: orgID, RequestID: requestID, Amount: 150, Currency: RelayCurrency,
		TTL: time.Minute, PriceVersion: testPriceBookVersion,
	})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if reservation.PriceVersion != testPriceBookVersion {
		t.Fatalf("reservation price version=%q", reservation.PriceVersion)
	}
	expected := int64(179_595)
	op, err := store.RelaySettleV2(ctx, RelaySettleInput{
		ReservationID:  reservation.ID,
		SettlementID:   "stl-" + uuid.NewString(),
		IdempotencyKey: "settle:" + requestID,
		Model:          "claude-sonnet-5.5",
		UpstreamID:     "fyt",
		PriceVersion:   testPriceBookVersion,
		Usage:          &TokenUsage{Input: 150_000, Output: 2_000},
		AmountMinor:    &expected,
	})
	if err != nil {
		t.Fatalf("settle v2: %v", err)
	}
	if !op.Found || op.Amount != 150 || op.AmountMinor != 179_595 {
		t.Fatalf("op=%+v want charged=150", op)
	}
	if len(op.Debts) != 1 || op.Debts[0].AmountCredits != 30 || op.Debts[0].Reason != DebtReasonInsufficientBalance {
		t.Fatalf("debts=%+v", op.Debts)
	}
	balance, reserved := walletState(t, pool, orgID)
	if balance != 0 || reserved != 0 {
		t.Fatalf("wallet balance=%d reserved=%d", balance, reserved)
	}
	var ledgerDelta int64
	if err := pool.QueryRow(ctx, `
		select delta_credits from billing.ledger where org_id=$1 and reason='relay_usage'`, orgID).Scan(&ledgerDelta); err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if ledgerDelta != -150 {
		t.Fatalf("ledger delta=%d want -150", ledgerDelta)
	}
	var settled int64
	var status string
	if err := pool.QueryRow(ctx, `
		select status,coalesce(settled_credits,0) from billing.usage_leases where id=$1`, reservation.ID).
		Scan(&status, &settled); err != nil {
		t.Fatalf("read lease: %v", err)
	}
	// settled_credits must equal the ledger debit, never the ceil'd list price.
	if status != "settled" || settled != 150 {
		t.Fatalf("lease status=%q settled=%d want 150 (= the ledger debit)", status, settled)
	}
	var upstreamID, policyVersion string
	if err := pool.QueryRow(ctx, `
		select coalesce(upstream_id,''),coalesce(policy_version,'') from billing.usage_events where lease_id=$1`,
		reservation.ID).Scan(&upstreamID, &policyVersion); err != nil {
		t.Fatalf("read usage event: %v", err)
	}
	if upstreamID != "fyt" || policyVersion != testPriceBookVersion {
		t.Fatalf("usage provenance upstream=%q policy=%q", upstreamID, policyVersion)
	}

	// An expired lease still settles: ExpireLeases already released the hold,
	// so only the spend is charged.
	expiredOrg := newSandboxTestOrg(t, pool, 500)
	expiredRequest := "req-" + uuid.NewString()
	expiredReservation, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
		OrgID: expiredOrg, RequestID: expiredRequest, Amount: 50, Currency: RelayCurrency,
		TTL: time.Minute, PriceVersion: testPriceBookVersion,
	})
	if err != nil {
		t.Fatalf("reserve expired: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		update billing.wallets set reserved_credits=reserved_credits-$2,version=version+1 where org_id=$1`,
		expiredOrg, 50); err != nil {
		t.Fatalf("release expired hold: %v", err)
	}
	if _, err := pool.Exec(ctx, `update billing.usage_leases set status='expired' where id=$1`, expiredReservation.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	expiredOp, err := store.RelaySettleV2(ctx, RelaySettleInput{
		ReservationID:  expiredReservation.ID,
		SettlementID:   "stl-" + uuid.NewString(),
		IdempotencyKey: "settle:" + expiredRequest,
		Model:          "claude-sonnet-5.5",
		PriceVersion:   testPriceBookVersion,
		Usage:          &TokenUsage{Input: 1_000, Output: 10},
	})
	if err != nil {
		t.Fatalf("settle expired: %v", err)
	}
	// 1000×1.1225 + 10×5.61 = 1178.6 -> 1179 minor -> 1 credit debited, 179 minor
	// carried on the wallet for the next settlement.
	if expiredOp.Amount != 1 || expiredOp.AmountMinor != 1_179 {
		t.Fatalf("expired op=%+v want 1 credit / 1179 minor", expiredOp)
	}
	balance, reserved = walletState(t, pool, expiredOrg)
	if balance != 499 || reserved != 0 {
		t.Fatalf("expired wallet balance=%d reserved=%d want 499/0", balance, reserved)
	}
	if carried := fractionalMinor(t, pool, expiredOrg); carried != 179 {
		t.Fatalf("fractional_minor=%d want 179", carried)
	}
}

func TestRelaySettleV2DBVersionAndAmountMismatch(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	orgID := newSandboxTestOrg(t, pool, 1_000)
	requestID := "req-" + uuid.NewString()
	reservation, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
		OrgID: orgID, RequestID: requestID, Amount: 200, Currency: RelayCurrency,
		TTL: time.Minute, PriceVersion: testPriceBookVersion,
	})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	usage := &TokenUsage{Input: 150_000, Output: 2_000}
	base := RelaySettleInput{
		ReservationID:  reservation.ID,
		SettlementID:   "stl-" + uuid.NewString(),
		IdempotencyKey: "settle:" + requestID,
		Model:          "claude-sonnet-5.5",
		PriceVersion:   testPriceBookVersion,
		Usage:          usage,
	}
	mismatched := base
	mismatched.PriceVersion = "some-other-version"
	if _, err := store.RelaySettleV2(ctx, mismatched); !errors.Is(err, ErrPriceVersionMismatch) {
		t.Fatalf("price version err=%v want ErrPriceVersionMismatch", err)
	}
	wrongAmount := base
	wrong := int64(1)
	wrongAmount.AmountMinor = &wrong
	if _, err := store.RelaySettleV2(ctx, wrongAmount); !errors.Is(err, ErrAmountMismatch) {
		t.Fatalf("amount err=%v want ErrAmountMismatch", err)
	}
	// Neither rejected attempt may debit or book anything.
	balance, reserved := walletState(t, pool, orgID)
	if balance != 1_000 || reserved != 200 {
		t.Fatalf("rejected settle changed wallet: balance=%d reserved=%d", balance, reserved)
	}
	var ledgerRows int64
	if err := pool.QueryRow(ctx, `select count(*) from billing.ledger where org_id=$1`, orgID).Scan(&ledgerRows); err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	if ledgerRows != 0 {
		t.Fatalf("rejected settle booked %d ledger rows", ledgerRows)
	}
	var status string
	if err := pool.QueryRow(ctx, `select status from billing.usage_leases where id=$1`, reservation.ID).Scan(&status); err != nil {
		t.Fatalf("read lease: %v", err)
	}
	if status != "active" {
		t.Fatalf("rejected settle changed lease status to %q", status)
	}

	// The correct settlement books once; a second settlement with a new key is
	// a conflict, and a released lease cannot settle at all.
	if _, err := store.RelaySettleV2(ctx, base); err != nil {
		t.Fatalf("settle: %v", err)
	}
	again := base
	again.IdempotencyKey = "settle:" + requestID + ":again"
	again.SettlementID = "stl-" + uuid.NewString()
	if _, err := store.RelaySettleV2(ctx, again); !errors.Is(err, ErrRelayConflict) {
		t.Fatalf("second settle err=%v want ErrRelayConflict", err)
	}
	// Replaying the original key returns the original booking.
	replay, err := store.RelaySettleV2(ctx, base)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	// 179_595 minor is 179.595 credits and the wallet carried no fraction, so
	// the live settle and this replay must both report 179.
	if !replay.Found || replay.Amount != 179 || replay.AmountMinor != 179_595 {
		t.Fatalf("replay op=%+v want amount 179 minor 179595", replay)
	}

	releasedRequest := "req-" + uuid.NewString()
	released, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
		OrgID: orgID, RequestID: releasedRequest, Amount: 10, Currency: RelayCurrency,
		TTL: time.Minute, PriceVersion: testPriceBookVersion,
	})
	if err != nil {
		t.Fatalf("reserve released: %v", err)
	}
	if _, err := store.RelayRelease(ctx, released.ID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := store.RelaySettleV2(ctx, RelaySettleInput{
		ReservationID: released.ID, SettlementID: "stl-" + uuid.NewString(),
		IdempotencyKey: "settle:" + releasedRequest, Model: "claude-sonnet-5.5",
		PriceVersion: testPriceBookVersion, Usage: &TokenUsage{Input: 1},
	}); !errors.Is(err, ErrRelayReleased) {
		t.Fatalf("released settle err=%v want ErrRelayReleased", err)
	}
}

func TestSettleByRunV2DBModelUsage(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	orgID := newSandboxTestOrg(t, pool, 1_000)
	runRef := "run-" + uuid.NewString()
	leaseID := insertDSAlphaLease(t, pool, orgID, runRef, 200, "active")
	result, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: orgID, Product: "dsalpha", RunRef: runRef,
		ModelUsage: []ModelUsage{{Model: "claude-sonnet-5.5", Input: 150_000, Output: 2_000, Calls: 3}},
	})
	if err != nil {
		t.Fatalf("settle by run: %v", err)
	}
	if !result.Settled || result.ChargedCredits != 180 || result.AmountMinor != 179_595 ||
		result.PriceVersion != testPriceBookVersion || result.Fallback {
		t.Fatalf("result=%+v", result)
	}
	balance, reserved := walletState(t, pool, orgID)
	if balance != 820 || reserved != 0 {
		t.Fatalf("wallet balance=%d reserved=%d", balance, reserved)
	}
	var ledgerRows int64
	if err := pool.QueryRow(ctx, `
		select count(*) from billing.ledger where org_id=$1 and reason='usage' and delta_credits=-180`, orgID).
		Scan(&ledgerRows); err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	if ledgerRows != 1 {
		t.Fatalf("usage ledger rows=%d", ledgerRows)
	}
	var usageRows int64
	if err := pool.QueryRow(ctx, `
		select count(*) from billing.usage_events where lease_id=$1 and model='claude-sonnet-5.5'`, leaseID).
		Scan(&usageRows); err != nil {
		t.Fatalf("count usage events: %v", err)
	}
	if usageRows != 1 {
		t.Fatalf("usage event rows=%d", usageRows)
	}

	// An unknown model without a USD fallback is a 422-mapped error.
	unknownOrg := newSandboxTestOrg(t, pool, 1_000)
	unknownRun := "run-" + uuid.NewString()
	insertDSAlphaLease(t, pool, unknownOrg, unknownRun, 100, "active")
	_, err = store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: unknownOrg, Product: "dsalpha", RunRef: unknownRun,
		ModelUsage: []ModelUsage{{Model: "not-in-book", Input: 10}},
	})
	if !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("unknown model err=%v want ErrUnknownModel", err)
	}

	// Same unknown model with spent_usd falls back to fx and marks the result.
	spent := 0.1
	fallbackResult, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: unknownOrg, Product: "dsalpha", RunRef: unknownRun,
		ModelUsage: []ModelUsage{{Model: "not-in-book", Input: 10}},
		SpentUSD:   &spent,
	})
	if err != nil {
		t.Fatalf("fallback settle: %v", err)
	}
	if !fallbackResult.Settled || !fallbackResult.Fallback || fallbackResult.ChargedCredits != 72 {
		t.Fatalf("fallback result=%+v", fallbackResult)
	}
}

func TestSettleByRunV2DBByokExpiredPartial(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	// BYOK records usage without charging.
	byokOrg := newSandboxTestOrg(t, pool, 1_000)
	byokRun := "run-" + uuid.NewString()
	byokLease := insertDSAlphaLease(t, pool, byokOrg, byokRun, 100, "active")
	byok, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: byokOrg, Product: "dsalpha", RunRef: byokRun, Byok: true,
		ModelUsage: []ModelUsage{{Model: "claude-sonnet-5.5", Input: 150_000, Output: 2_000, Calls: 2}},
	})
	if err != nil {
		t.Fatalf("byok settle: %v", err)
	}
	if !byok.Settled || byok.ChargedCredits != 0 {
		t.Fatalf("byok result=%+v", byok)
	}
	balance, reserved := walletState(t, pool, byokOrg)
	if balance != 1_000 || reserved != 0 {
		t.Fatalf("byok wallet balance=%d reserved=%d", balance, reserved)
	}
	var byokLedger int64
	if err := pool.QueryRow(ctx, `select count(*) from billing.ledger where org_id=$1`, byokOrg).Scan(&byokLedger); err != nil {
		t.Fatalf("count byok ledger: %v", err)
	}
	if byokLedger != 0 {
		t.Fatalf("byok booked %d ledger rows", byokLedger)
	}
	var byokUsage int64
	if err := pool.QueryRow(ctx, `select count(*) from billing.usage_events where lease_id=$1`, byokLease).Scan(&byokUsage); err != nil {
		t.Fatalf("count byok usage: %v", err)
	}
	if byokUsage != 1 {
		t.Fatalf("byok usage rows=%d want 1 (usage is recorded, not charged)", byokUsage)
	}

	// A fully held wallet turns the unaffordable part into a debt.
	poorOrg := newSandboxTestOrg(t, pool, 50)
	poorRun := "run-" + uuid.NewString()
	insertDSAlphaLease(t, pool, poorOrg, poorRun, 50, "active")
	poor, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: poorOrg, Product: "dsalpha", RunRef: poorRun,
		ModelUsage: []ModelUsage{{Model: "claude-sonnet-5.5", Input: 150_000, Output: 2_000}},
	})
	if err != nil {
		t.Fatalf("poor settle: %v", err)
	}
	if poor.ChargedCredits != 50 || len(poor.Debts) != 1 || poor.Debts[0].AmountCredits != 130 {
		t.Fatalf("poor result=%+v", poor)
	}
	balance, reserved = walletState(t, pool, poorOrg)
	if balance != 0 || reserved != 0 {
		t.Fatalf("poor wallet balance=%d reserved=%d", balance, reserved)
	}

	// An expired lease still settles and charges the usage.
	expiredOrg := newSandboxTestOrg(t, pool, 200)
	expiredRun := "run-" + uuid.NewString()
	insertDSAlphaLease(t, pool, expiredOrg, expiredRun, 0, "expired")
	expired, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: expiredOrg, Product: "dsalpha", RunRef: expiredRun,
		ModelUsage: []ModelUsage{{Model: "claude-sonnet-5.5", Input: 1_000, Output: 10}},
	})
	if err != nil {
		t.Fatalf("expired settle: %v", err)
	}
	if !expired.Settled || expired.ChargedCredits != 2 {
		t.Fatalf("expired result=%+v", expired)
	}
	balance, _ = walletState(t, pool, expiredOrg)
	if balance != 198 {
		t.Fatalf("expired wallet balance=%d want 198", balance)
	}
}

// TestRelaySettleV2DBReplayExactMinor proves an idempotent replay returns the
// exact priced minor amount stored on the first settlement's ledger row.
func TestRelaySettleV2DBReplayExactMinor(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	orgID := newSandboxTestOrg(t, pool, 1_000)
	requestID := "req-" + uuid.NewString()
	reservation, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
		OrgID: orgID, RequestID: requestID, Amount: 200, Currency: RelayCurrency,
		TTL: time.Minute, PriceVersion: testPriceBookVersion,
	})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	in := RelaySettleInput{
		ReservationID:  reservation.ID,
		SettlementID:   "stl-" + uuid.NewString(),
		IdempotencyKey: "settle:" + requestID,
		Model:          "claude-sonnet-5.5",
		PriceVersion:   testPriceBookVersion,
		Usage:          &TokenUsage{Input: 150_000, Output: 2_000},
	}
	first, err := store.RelaySettleV2(ctx, in)
	if err != nil {
		t.Fatalf("first settle: %v", err)
	}
	if first.AmountMinor != 179_595 || first.Amount != 179 {
		t.Fatalf("first op=%+v want amount 179 minor 179595", first)
	}
	var ledgerMinor *int64
	if err := pool.QueryRow(ctx, `
		select amount_minor from billing.ledger where idempotency_key=$1`, in.IdempotencyKey).Scan(&ledgerMinor); err != nil {
		t.Fatalf("read ledger amount_minor: %v", err)
	}
	if ledgerMinor == nil || *ledgerMinor != 179_595 {
		t.Fatalf("ledger amount_minor=%v want 179595", ledgerMinor)
	}
	replay, err := store.RelaySettleV2(ctx, in)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	// A replay is at-least-once for the relay's outbox: the amounts it reports
	// must be identical to the first response, or a retried settlement looks
	// like it charged a different price.
	if replay.AmountMinor != 179_595 || replay.Amount != 179 {
		t.Fatalf("replay op=%+v want amount 179 minor 179595", replay)
	}
	if replay.Amount != first.Amount || replay.AmountMinor != first.AmountMinor {
		t.Fatalf("replay %d/%d disagrees with first settle %d/%d",
			replay.Amount, replay.AmountMinor, first.Amount, first.AmountMinor)
	}
}

// TestSettleByRunV2DBPeakUsesLeaseCreatedAt locks the dslpha timing rule: with
// no started_at in the release, tier/peak are priced at the lease's creation
// time. The peak window covers only the lease's (past) weekday, so a settle
// priced at now() would fall through to the cheaper off-peak rate.
func TestSettleByRunV2DBPeakUsesLeaseCreatedAt(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	// The lease started yesterday at 10:00 local time; the window covers that
	// weekday only, so "now" can never be inside it.
	now := time.Now().In(shanghai)
	leaseStart := time.Date(now.Year(), now.Month(), now.Day()-1, 10, 0, 0, 0, shanghai)
	weekday := int(leaseStart.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	const peakBookVersion = "test-v2-peak-book"
	seedPricingV2BookVersion(t, pool, peakBookVersion, []int{weekday})

	orgID := newSandboxTestOrg(t, pool, 1_000)
	runRef := "run-" + uuid.NewString()
	leaseID := insertDSAlphaLease(t, pool, orgID, runRef, 200, "active")
	if _, err := pool.Exec(context.Background(), `
		update billing.usage_leases set price_version=$2, created_at=$3 where id=$1`,
		leaseID, peakBookVersion, leaseStart); err != nil {
		t.Fatalf("pin lease time: %v", err)
	}
	result, err := New(pool).SettleByRunV2(context.Background(), SettleRunInput{
		OrgID: orgID, Product: "dsalpha", RunRef: runRef,
		ModelUsage: []ModelUsage{{Model: "claude-sonnet-5.5", Input: 150_000, Output: 2_000}},
	})
	if err != nil {
		t.Fatalf("settle by run: %v", err)
	}
	// Off-peak would be 179595 minor / 180 credits; the in-window start is
	// 179595 × 1.2 = 215514 minor / 216 credits.
	if result.AmountMinor != 215_514 || result.ChargedCredits != 216 {
		t.Fatalf("result=%+v want peak 215514 minor / 216 credits", result)
	}
	if result.PriceVersion != peakBookVersion {
		t.Fatalf("price version=%q", result.PriceVersion)
	}
}

// TestSettleByRunV2DBSurcharge proves the optional infra/tool surcharge is
// added after token pricing, included in charged_credits, and persisted as a
// tool charge row for audit.
func TestSettleByRunV2DBSurcharge(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	orgID := newSandboxTestOrg(t, pool, 1_000)
	runRef := "run-" + uuid.NewString()
	leaseID := insertDSAlphaLease(t, pool, orgID, runRef, 200, "active")
	result, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: orgID, Product: "dsalpha", RunRef: runRef,
		ModelUsage:     []ModelUsage{{Model: "claude-sonnet-5-5", Input: 150_000, Output: 2_000, Calls: 1}},
		SurchargeMinor: 5_000,
	})
	if err != nil {
		t.Fatalf("settle by run: %v", err)
	}
	// 179595 token minor + 5000 surcharge = 184595 -> 185 credits.
	if result.ChargedCredits != 185 || result.AmountMinor != 184_595 {
		t.Fatalf("result=%+v want 185 credits / 184595 minor", result)
	}
	var (
		tool, unit, status string
		amountMinor        int64
	)
	if err := pool.QueryRow(ctx, `
		select tool,unit,amount_minor,status from billing.usage_tool_charges where lease_id=$1`, leaseID).
		Scan(&tool, &unit, &amountMinor, &status); err != nil {
		t.Fatalf("read surcharge tool row: %v", err)
	}
	if tool != "surcharge" || unit != "credit" || amountMinor != 5_000 || status != "succeeded" {
		t.Fatalf("surcharge row tool=%q unit=%q amount=%d status=%q", tool, unit, amountMinor, status)
	}
	var balance int64
	if err := pool.QueryRow(ctx, `select balance_credits from billing.wallets where org_id=$1`, orgID).Scan(&balance); err != nil {
		t.Fatalf("read wallet: %v", err)
	}
	if balance != 815 {
		t.Fatalf("balance=%d want 815", balance)
	}

	// BYOK records model usage without charging it, but the infra surcharge is
	// still billed.
	byokOrg := newSandboxTestOrg(t, pool, 1_000)
	byokRun := "run-" + uuid.NewString()
	insertDSAlphaLease(t, pool, byokOrg, byokRun, 200, "active")
	byok, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: byokOrg, Product: "dsalpha", RunRef: byokRun, Byok: true,
		ModelUsage:     []ModelUsage{{Model: "claude-sonnet-5-5", Input: 150_000, Output: 2_000}},
		SurchargeMinor: 5_000,
	})
	if err != nil {
		t.Fatalf("byok settle: %v", err)
	}
	if byok.ChargedCredits != 5 || byok.AmountMinor != 5_000 {
		t.Fatalf("byok result=%+v want 5 credits / 5000 minor", byok)
	}

	// A negative surcharge is rejected before booking.
	if _, err := store.SettleByRunV2(ctx, SettleRunInput{
		OrgID: orgID, Product: "dsalpha", RunRef: "run-" + uuid.NewString(),
		SurchargeMinor: -1,
	}); !errors.Is(err, ErrInvalidPricing) {
		t.Fatalf("negative surcharge err=%v want ErrInvalidPricing", err)
	}
}

// TestSettingsFlatDB checks the service-facing flat settings map, including the
// settings_version key and numeric scalar values.
func TestSettingsFlatDB(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	store := New(pool)

	flat, err := store.SettingsFlat(context.Background())
	if err != nil {
		t.Fatalf("settings flat: %v", err)
	}
	if flat["settings_version"] != testSettingsVersion {
		t.Fatalf("settings_version=%v want %q", flat["settings_version"], testSettingsVersion)
	}
	if fmt.Sprint(flat["fx.usd_to_credits"]) != "720" {
		t.Fatalf("fx.usd_to_credits=%v", flat["fx.usd_to_credits"])
	}
	if fmt.Sprint(flat["sandbox.markup_bps"]) != "13000" {
		t.Fatalf("sandbox.markup_bps=%v", flat["sandbox.markup_bps"])
	}
	if fmt.Sprint(flat["compression.user_share_bps"]) != "2500" {
		t.Fatalf("compression.user_share_bps=%v", flat["compression.user_share_bps"])
	}
	if _, ok := flat["settings.version"]; ok {
		t.Fatalf("flat map should expose settings_version, not settings.version: %v", flat)
	}
}

// TestRelaySettleV2DBFractionalCarryNoOvercharge locks the behaviour migration
// 0019 introduced: a sequence of sub-credit settlements debits the floor of
// their running total instead of rounding every single request up to a whole
// credit. Production lost 27.8% of relay contract value to that rounding before
// the carry landed, and the settlement is the surface that reports what a lease
// cost, so it has to agree with the ledger on every step.
func TestRelaySettleV2DBFractionalCarryNoOvercharge(t *testing.T) {
	pool := pricingV2TestPool(t)
	seedPricingV2Settings(t, pool)
	seedPricingV2Book(t, pool)
	store := New(pool)
	ctx := context.Background()

	const startCredits = 100
	orgID := newSandboxTestOrg(t, pool, startCredits)

	// Real relay traffic prices at a few hundred milli-credits per request, so
	// most single settlements are worth a fraction of a credit. The last entry
	// is large enough to push the running total over a whole credit.
	inputs := []int64{100, 100, 100, 100, 100, 100, 1_000}

	var minorTotal, debited int64
	var carriedSteps int
	for i, input := range inputs {
		requestID := "req-" + uuid.NewString()
		reservation, err := store.RelayReserveWithDetails(ctx, RelayReserveInput{
			OrgID: orgID, RequestID: requestID, Amount: 5, Currency: RelayCurrency,
			TTL: time.Minute, PriceVersion: testPriceBookVersion,
		})
		if err != nil {
			t.Fatalf("reserve %d: %v", i, err)
		}
		in := RelaySettleInput{
			ReservationID:  reservation.ID,
			SettlementID:   "stl-" + uuid.NewString(),
			IdempotencyKey: "settle:" + requestID,
			Model:          "claude-sonnet-5.5",
			PriceVersion:   testPriceBookVersion,
			Usage:          &TokenUsage{Input: input},
		}
		op, err := store.RelaySettleV2(ctx, in)
		if err != nil {
			t.Fatalf("settle %d: %v", i, err)
		}
		if op.AmountMinor <= 0 {
			t.Fatalf("settle %d priced %d minor, want a positive price", i, op.AmountMinor)
		}
		minorTotal += op.AmountMinor
		debited += op.Amount
		if op.Amount == 0 {
			carriedSteps++
		}
		// The cumulative debit must be the floor of the cumulative price: never
		// one credit per request.
		if want := minorTotal / MinorPerCredit; debited != want {
			t.Fatalf("after settle %d debited=%d want floor(%d/%d)=%d",
				i, debited, minorTotal, MinorPerCredit, want)
		}
		var ledgerDelta int64
		if err := pool.QueryRow(ctx, `
			select delta_credits from billing.ledger where idempotency_key=$1`,
			in.IdempotencyKey).Scan(&ledgerDelta); err != nil {
			t.Fatalf("read ledger %d: %v", i, err)
		}
		if ledgerDelta != -op.Amount {
			t.Fatalf("settle %d reported %d credits but the ledger booked %d", i, op.Amount, ledgerDelta)
		}
		var settled int64
		if err := pool.QueryRow(ctx, `
			select coalesce(settled_credits,0) from billing.usage_leases where id=$1`,
			reservation.ID).Scan(&settled); err != nil {
			t.Fatalf("read lease %d: %v", i, err)
		}
		if settled != op.Amount {
			t.Fatalf("settle %d settled_credits=%d want %d (= the ledger debit)", i, settled, op.Amount)
		}
		// The relay outbox retries: a replay must report the same amounts.
		replay, err := store.RelaySettleV2(ctx, in)
		if err != nil {
			t.Fatalf("replay %d: %v", i, err)
		}
		if replay.Amount != op.Amount || replay.AmountMinor != op.AmountMinor {
			t.Fatalf("settle %d replay %d/%d disagrees with first %d/%d",
				i, replay.Amount, replay.AmountMinor, op.Amount, op.AmountMinor)
		}
	}

	// Guard against the test silently degrading into the whole-credit path.
	if carriedSteps == 0 {
		t.Fatalf("no settlement was carried on the wallet; the sub-credit path was never exercised")
	}
	if want := minorTotal / MinorPerCredit; debited != want {
		t.Fatalf("total debited=%d want %d", debited, want)
	}
	if got, want := fractionalMinor(t, pool, orgID), minorTotal%MinorPerCredit; got != want {
		t.Fatalf("fractional_minor=%d want %d", got, want)
	}
	balance, reserved := walletState(t, pool, orgID)
	if balance != startCredits-debited || reserved != 0 {
		t.Fatalf("wallet balance=%d reserved=%d want %d/0", balance, reserved, startCredits-debited)
	}
}
