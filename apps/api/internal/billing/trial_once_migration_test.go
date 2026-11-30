package billing

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The repo applies migrations through Supabase, so CI has no database to
// inspect; this pins the partial unique index that makes a trial once per org
// a database guarantee rather than only a quote-time check.
func TestTrialOnceMigration(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "migrations", "0016_trial_once_per_org.sql")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	block := strings.ToLower(string(data))
	for _, want := range []string{
		"create unique index if not exists orders_one_trial_per_org",
		"on billing.orders (org_id)",
		"where sku like 'trial_%'",
		"status not in ('expired', 'failed')",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("migration is missing %q", want)
		}
	}
}
