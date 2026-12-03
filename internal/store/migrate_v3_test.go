package store

import (
	"context"
	"database/sql"
	"encoding/csv"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// buildV2BillingDatabase creates a schema-v3 database and then manually adds
// the retired v2 billing objects, stamps it as version 2, and returns its path.
// Reopening it must run migrateV2toV3.
func buildV2BillingDatabase(t *testing.T, path string) {
	t.Helper()
	st, err := Open(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("create canonical database: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close canonical database: %v", err)
	}

	raw, err := sql.Open("sqlite", path+"?_foreign_keys=ON")
	if err != nil {
		t.Fatalf("open raw database: %v", err)
	}
	defer raw.Close()

	statements := []string{
		`ALTER TABLE upstream_models ADD COLUMN price_input REAL`,
		`ALTER TABLE upstream_models ADD COLUMN price_cache_hit REAL`,
		`ALTER TABLE upstream_models ADD COLUMN price_cache_creation REAL`,
		`ALTER TABLE upstream_models ADD COLUMN price_output REAL`,
		`ALTER TABLE users ADD COLUMN balance_cents INTEGER`,
		`ALTER TABLE users ADD COLUMN balance_remainder INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_records ADD COLUMN cost_total REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_records ADD COLUMN charge_attempts INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_records ADD COLUMN charge_next_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_records ADD COLUMN charge_last_error TEXT`,
		`ALTER TABLE usage_totals ADD COLUMN cost_total REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_daily_rollups ADD COLUMN cost_total REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE usage_daily_rollups ADD COLUMN cost_pending_count INTEGER NOT NULL DEFAULT 0`,
		// 索引让 ALTER TABLE DROP COLUMN 失败，强制走 rebuildTableWithoutColumns：
		// users.balance_cents 验证 DROP TABLE users 不会级联清空 access_keys；
		// upstream_models.price_input 验证重建不会被 routes 的 RESTRICT 卡死。
		`CREATE INDEX idx_test_users_balance ON users(balance_cents)`,
		`CREATE INDEX idx_test_models_price ON upstream_models(price_input)`,
		`CREATE TABLE balance_charges (
			request_id   TEXT NOT NULL,
			user_id      TEXT NOT NULL,
			amount_cents INTEGER NOT NULL,
			ts           INTEGER NOT NULL,
			PRIMARY KEY (request_id, user_id)
		)`,
		`CREATE TABLE balance_pending (
			request_id    TEXT NOT NULL,
			user_id       TEXT NOT NULL,
			amount_micros INTEGER NOT NULL,
			ts            INTEGER NOT NULL,
			PRIMARY KEY (request_id, user_id)
		)`,
		`CREATE TABLE balance_topups (
			id                TEXT PRIMARY KEY,
			user_id           TEXT NOT NULL,
			delta_cents       INTEGER NOT NULL,
			balance_after     INTEGER NOT NULL,
			was_unlimited     INTEGER NOT NULL DEFAULT 0,
			operator_id       TEXT NOT NULL,
			operator_username TEXT,
			ts                INTEGER NOT NULL,
			remark            TEXT
		)`,
		`CREATE INDEX idx_usage_charge_retry ON usage_records(usage_state, charge_next_at, ts)`,
		`CREATE TRIGGER trg_update_usage_totals_cost
		 AFTER UPDATE OF cost_total ON usage_records
		 WHEN OLD.cost_total <> NEW.cost_total
		 BEGIN
		   UPDATE usage_totals SET
		     cost_total = cost_total + (NEW.cost_total - OLD.cost_total)
		   WHERE id = 1;
		 END`,
		// 真实 v2 的累计触发器含 cost_total（canonical 定义没有），替换掉。
		`DROP TRIGGER IF EXISTS trg_update_usage_totals`,
		`CREATE TRIGGER trg_update_usage_totals
		 AFTER INSERT ON usage_records
		 BEGIN
		   UPDATE usage_totals SET
		     request_count   = request_count + 1,
		     success_count   = success_count + CASE WHEN NEW.status = 'ok' THEN 1 ELSE 0 END,
		     error_count     = error_count + CASE WHEN NEW.status NOT IN ('ok', 'canceled') THEN 1 ELSE 0 END,
		     total_tokens    = total_tokens + NEW.total_tokens,
		     cost_total      = cost_total + NEW.cost_total,
		     first_record_at = CASE WHEN first_record_at = 0 THEN NEW.ts
		                            ELSE MIN(first_record_at, NEW.ts) END
		   WHERE id = 1;
		 END`,
		// Seed one row in every exported dataset. Providers/upstream models come
		// first: the fixture now opens with _foreign_keys=ON, like production.
		`INSERT INTO providers (id, slug, name, protocol, endpoint, created_at, updated_at)
		 VALUES ('p1', 'p1', 'P1', 'chat', 'http://upstream.invalid', 1, 1)`,
		`INSERT INTO upstream_models (id, provider_id, model_id, price_input, price_cache_hit, price_cache_creation, price_output)
		 VALUES ('m1', 'p1', 'up', 0.2, 0.02, 0.03, 0.8)`,
		`INSERT INTO users (id, username, password_hash, created_at, updated_at, balance_cents, balance_remainder)
		 VALUES ('u1', 'u1', 'x', 1, 1, 12345, 7)`,
		`INSERT INTO access_keys (id, key_hash, key_prefix, name, user_id, created_at)
		 VALUES ('k1', 'hash-k1', 'pre', 'key-one', 'u1', 1)`,
		`INSERT INTO routes (id, public_name, provider_id, upstream_model_id, created_at)
		 VALUES ('r1', 'pub-route', 'p1', 'm1', 1)`,
		`INSERT INTO usage_records (
			id, ts, access_key_id, user_id, public_model, provider_id, upstream_model,
			ingress_protocol, stream, usage_state, status, http_status, latency_ms,
			request_id, cost_total, charge_attempts, charge_next_at, charge_last_error)
		 VALUES ('rec1', 1000, 'k1', 'u1', 'pub', 'p1', 'up',
			'chat', 0, 'cost_pending', 'ok', 200, 10, 'req1', 0.5, 2, 123, 'boom')`,
		`INSERT INTO usage_daily_rollups (day, cost_total, cost_pending_count)
		 VALUES ('2026-12-01', 0.5, 1)`,
		`UPDATE usage_totals SET cost_total = 1.5 WHERE id = 1`,
		`INSERT INTO balance_charges (request_id, user_id, amount_cents, ts) VALUES ('req1', 'u1', 50, 1000)`,
		`INSERT INTO balance_pending (request_id, user_id, amount_micros, ts) VALUES ('req1', 'u1', 123, 1000)`,
		`INSERT INTO balance_topups (id, user_id, delta_cents, balance_after, operator_id, ts)
		 VALUES ('t1', 'u1', 1000, 2345, 'op', 1000)`,
		`PRAGMA user_version = 2`,
	}
	for _, stmt := range statements {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("prepare v2 billing object: %v\n%s", err, stmt)
		}
	}
}

func readCSVFile(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return rows
}

func csvContains(rows [][]string, needle string) bool {
	for _, row := range rows {
		for _, cell := range row {
			if strings.Contains(cell, needle) {
				return true
			}
		}
	}
	return false
}

// csvCell returns the value in the named column of data row idx (excluding the
// header row), failing the test if the column is absent or the row too short.
func csvCell(t *testing.T, name string, rows [][]string, idx int, column string) string {
	t.Helper()
	if len(rows) < 2 {
		t.Fatalf("%s has no data rows", name)
	}
	for i, col := range rows[0] {
		if col == column {
			if i >= len(rows[idx+1]) {
				t.Fatalf("%s row %d shorter than header", name, idx+1)
			}
			return rows[idx+1][i]
		}
	}
	t.Fatalf("%s header %v missing column %q", name, rows[0], column)
	return ""
}

func TestMigrateV2ToV3_ExportsThenDropsBilling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	buildV2BillingDatabase(t, path)

	st, err := Open(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("Open (migrate v2 -> v3): %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// user_version bumped.
	var version int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 3 {
		t.Fatalf("user_version = %d, want 3", version)
	}

	// 强制重建路径覆盖了 users / upstream_models：外键关闭 + 显式
	// foreign_key_check 必须保证子表既没被级联删除，也没被 RESTRICT 阻断。
	var keyID, keyName, keyHash, keyUser string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id, name, key_hash, user_id FROM access_keys`).
		Scan(&keyID, &keyName, &keyHash, &keyUser); err != nil {
		t.Fatalf("read access_keys after migration: %v", err)
	}
	if keyID != "k1" || keyName != "key-one" || keyHash != "hash-k1" || keyUser != "u1" {
		t.Errorf("access_keys row changed: id=%q name=%q hash=%q user=%q",
			keyID, keyName, keyHash, keyUser)
	}
	var accessKeyCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM access_keys`).Scan(&accessKeyCount); err != nil {
		t.Fatalf("count access_keys: %v", err)
	}
	if accessKeyCount != 1 {
		t.Errorf("access_keys count = %d, want 1", accessKeyCount)
	}
	var routeID, routeName, routeProvider, routeModel string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT id, public_name, provider_id, upstream_model_id FROM routes`).
		Scan(&routeID, &routeName, &routeProvider, &routeModel); err != nil {
		t.Fatalf("read routes after migration: %v", err)
	}
	if routeID != "r1" || routeName != "pub-route" || routeProvider != "p1" || routeModel != "m1" {
		t.Errorf("routes row changed: id=%q name=%q provider=%q model=%q",
			routeID, routeName, routeProvider, routeModel)
	}
	var routeCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM routes`).Scan(&routeCount); err != nil {
		t.Fatalf("count routes: %v", err)
	}
	if routeCount != 1 {
		t.Errorf("routes count = %d, want 1", routeCount)
	}

	// Export directory and datasets.
	dirs, err := filepath.Glob(path + ".pre-v3-export-*")
	if err != nil {
		t.Fatalf("glob export dir: %v", err)
	}
	if len(dirs) != 1 {
		t.Fatalf("export dirs = %v, want exactly one", dirs)
	}
	dir := dirs[0]
	// Export headers must match the definitions in exportPreV3Billing.
	expect := map[string][]string{
		"balance_topups.csv":           {"id", "user_id", "delta_cents", "balance_after", "was_unlimited", "operator_id", "operator_username", "ts", "remark"},
		"balance_charges.csv":          {"request_id", "user_id", "amount_cents", "ts"},
		"balance_pending.csv":          {"request_id", "user_id", "amount_micros", "ts"},
		"users_balance.csv":            {"id", "balance_cents", "balance_remainder"},
		"upstream_model_prices.csv":    {"id", "provider_id", "model_id", "price_input", "price_cache_hit", "price_cache_creation", "price_output"},
		"usage_costs.csv":              {"id", "request_id", "user_id", "cost_total", "charge_attempts", "charge_next_at", "charge_last_error"},
		"usage_totals_cost.csv":        {"cost_total"},
		"usage_daily_rollups_cost.csv": {"day", "provider_id", "public_model", "upstream_model", "access_key_id", "user_id", "cost_total", "cost_pending_count"},
	}
	exported := make(map[string][][]string, len(expect))
	for name, wantHeader := range expect {
		rows := readCSVFile(t, filepath.Join(dir, name))
		if len(rows) == 0 {
			t.Errorf("%s has no header", name)
			continue
		}
		if !reflect.DeepEqual(rows[0], wantHeader) {
			t.Errorf("%s header = %v, want %v", name, rows[0], wantHeader)
		}
		// 每个数据集都播种了一行：表头 + 1 行数据。
		if len(rows) != 2 {
			t.Errorf("%s row count = %d, want 2 (header + 1 seed row)", name, len(rows))
		}
		exported[name] = rows
	}

	// Billing datasets must carry the seeded data, not just a header.
	for _, name := range []string{"balance_topups.csv", "balance_charges.csv", "balance_pending.csv"} {
		rows, ok := exported[name]
		if !ok {
			continue
		}
		if len(rows) < 2 {
			t.Errorf("%s has no data rows: %v", name, rows)
		}
	}

	// Both seeded balance columns survive the export.
	if rows, ok := exported["users_balance.csv"]; ok {
		if got := csvCell(t, "users_balance.csv", rows, 0, "balance_cents"); got != "12345" {
			t.Errorf("users_balance.csv balance_cents = %q, want 12345", got)
		}
		if got := csvCell(t, "users_balance.csv", rows, 0, "balance_remainder"); got != "7" {
			t.Errorf("users_balance.csv balance_remainder = %q, want 7", got)
		}
	}

	// Both seeded usage-cost columns survive the export.
	if rows, ok := exported["usage_costs.csv"]; ok {
		if got := csvCell(t, "usage_costs.csv", rows, 0, "cost_total"); got != "0.5" {
			t.Errorf("usage_costs.csv cost_total = %q, want 0.5", got)
		}
		if got := csvCell(t, "usage_costs.csv", rows, 0, "charge_attempts"); got != "2" {
			t.Errorf("usage_costs.csv charge_attempts = %q, want 2", got)
		}
	}

	// Money tables are gone.
	for _, table := range []string{"balance_charges", "balance_pending", "balance_topups"} {
		var n int
		if err := st.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&n); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("billing table %s still exists", table)
		}
	}

	// Money columns are gone.
	absent := map[string][]string{
		"upstream_models":     {"price_input", "price_cache_hit", "price_cache_creation", "price_output"},
		"users":               {"balance_cents", "balance_remainder"},
		"usage_records":       {"cost_total", "charge_attempts", "charge_next_at", "charge_last_error"},
		"usage_totals":        {"cost_total"},
		"usage_daily_rollups": {"cost_total", "cost_pending_count"},
	}
	for table, cols := range absent {
		got := tableColumns(t, st, table)
		for _, col := range cols {
			if got[col] {
				t.Errorf("%s.%s still exists after migration", table, col)
			}
		}
	}

	// Quota/limit and token objects survive.
	for _, name := range []string{"quota_reservation_leases", "access_key_daily_usage"} {
		var n int
		if err := st.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, name).Scan(&n); err != nil {
			t.Fatalf("inspect %s: %v", name, err)
		}
		if n != 1 {
			t.Errorf("table %s missing after migration", name)
		}
	}
	for _, name := range []string{"trg_update_used_tokens", "trg_update_user_usage_totals", "trg_update_usage_totals"} {
		var n int
		if err := st.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name = ?`, name).Scan(&n); err != nil {
			t.Fatalf("inspect trigger %s: %v", name, err)
		}
		if n != 1 {
			t.Errorf("trigger %s missing after migration", name)
		}
	}
	tokens := map[string][]string{
		"usage_records":       {"input_tokens", "output_tokens", "total_tokens", "reasoning_tokens", "cached_tokens", "cached_creation_tokens"},
		"usage_daily_rollups": {"input_tokens", "output_tokens", "total_tokens", "reasoning_tokens", "cached_tokens", "cached_creation_tokens", "request_count"},
	}
	for table, cols := range tokens {
		got := tableColumns(t, st, table)
		for _, col := range cols {
			if !got[col] {
				t.Errorf("token column %s.%s missing after migration", table, col)
			}
		}
	}

	// cost_pending 折叠为 usage_state 词表里的 reported（不是 status 的 ok）。
	var state string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT usage_state FROM usage_records WHERE id = 'rec1'`).Scan(&state); err != nil {
		t.Fatalf("read usage_state: %v", err)
	}
	if state != "reported" {
		t.Errorf("usage_state = %q, want reported", state)
	}
}

// TestMigrateV2ToV3_ExportFailureLeavesBillingIntact makes the export dir
// unwritable. Startup must fail and the money tables/columns must still be
// there: "export failed" means "migration aborted", never "dropped anyway".
func TestMigrateV2ToV3_ExportFailureLeavesBillingIntact(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0500 directory semantics differ on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.db")
	buildV2BillingDatabase(t, path)

	// Keep a connection open so the WAL/-shm files already exist. With the
	// directory at 0500 SQLite can still open the database (it only needs to
	// access existing files); the failure then comes from creating the export
	// directory, which is exactly the abort path we want to exercise.
	holder, err := sql.Open("sqlite", path+"?_foreign_keys=ON")
	if err != nil {
		t.Fatalf("open holder connection: %v", err)
	}
	defer holder.Close()
	var seeded int
	if err := holder.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&seeded); err != nil {
		t.Fatalf("prime WAL with holder connection: %v", err)
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("make db dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	st, err := Open(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		_ = st.Close()
		t.Fatal("Open succeeded despite unwritable export dir; want error")
	}
	t.Logf("Open error: %v", err)
	if !strings.Contains(err.Error(), "export pre-v3 billing data") {
		t.Fatalf("Open error = %v, want export failure", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restore db dir: %v", err)
	}

	ro, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatalf("open read-only database: %v", err)
	}
	defer ro.Close()

	for _, table := range []string{"balance_charges", "balance_pending", "balance_topups"} {
		var n int
		if err := ro.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).
			Scan(&n); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if n != 1 {
			t.Errorf("billing table %s was dropped despite export failure", table)
		}
	}

	columns := map[string][]string{
		"upstream_models":     {"price_input", "price_cache_hit", "price_cache_creation", "price_output"},
		"users":               {"balance_cents", "balance_remainder"},
		"usage_records":       {"cost_total", "charge_attempts", "charge_next_at", "charge_last_error"},
		"usage_totals":        {"cost_total"},
		"usage_daily_rollups": {"cost_total", "cost_pending_count"},
	}
	for table, want := range columns {
		got := rawTableColumns(t, ro, table)
		for _, col := range want {
			if !got[col] {
				t.Errorf("%s.%s was dropped despite export failure", table, col)
			}
		}
	}

	var version int
	if err := ro.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 2 {
		t.Errorf("user_version = %d, want 2 (migration must not commit)", version)
	}
}

func rawTableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()
	got := make(map[string]bool)
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, typ        string
			dflt             any
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		got[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read table_info(%s): %v", table, err)
	}
	return got
}
