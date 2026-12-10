#!/usr/bin/env bash
# Prepares an empty Postgres database so the billing/API DB tests can run.
#
# The migrations in migrations/ are applied through Supabase in production, so
# they expect three things a plain Postgres does not have: an `auth.users` table
# to reference, the Supabase role names, and the application role names. Without
# this bootstrap `go test ./...` leaves ROOST_TEST_DATABASE_URL unset and those
# tests skip silently — which is how a billing regression once reached
# production with a green CI run.
#
# Usage:
#   scripts/db-bootstrap.sh "postgres://postgres:postgres@localhost:5432/roost_test"
#
# or set PGDATABASE/PGHOST/... and call it with no arguments.
set -euo pipefail

url="${1:-}"
if [[ -n "$url" ]]; then
  psql_base=(psql -v ON_ERROR_STOP=1 -q -d "$url")
else
  psql_base=(psql -v ON_ERROR_STOP=1 -q)
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# 1. Supabase stand-ins. `auth.users` only needs the columns the application and
#    the tests actually touch; the real table has many more.
"${psql_base[@]}" <<'SQL'
create schema if not exists auth;
create table if not exists auth.users (
  id uuid primary key,
  email text,
  created_at timestamptz not null default now(),
  last_sign_in_at timestamptz,
  raw_user_meta_data jsonb
);
SQL

# 2. Role names referenced by the migrations. `roost_api`/`roost_relay` are the
#    application roles the grants target; the rest are Supabase's.
for role in anon authenticated service_role authenticator supabase_admin roost_api roost_relay; do
  "${psql_base[@]}" -c "do \$\$ begin
    if not exists (select 1 from pg_roles where rolname = '$role') then
      create role $role nologin;
    end if;
  end \$\$;"
done

# 3. The schema itself, in filename order.
shopt -s nullglob
for migration in "$repo_root"/migrations/*.sql; do
  if ! "${psql_base[@]}" -f "$migration" >/dev/null 2>"$repo_root/.db-bootstrap.err"; then
    echo "migration failed: $migration" >&2
    cat "$repo_root/.db-bootstrap.err" >&2
    rm -f "$repo_root/.db-bootstrap.err"
    exit 1
  fi
done
rm -f "$repo_root/.db-bootstrap.err"
shopt -u nullglob

echo "database ready for the DB tests"
