package store

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	wireproto "github.com/cn-maul/rosetta-gateway/internal/protocol"
)

// currentSchemaVersion 是当前代码写入的数据库结构版本。
//
// 破坏性结构变更不提供原地迁移：提升版本并更新 canonical DDL，旧数据库
// 会被拒绝启动。开发与测试库直接删除重建。
// 纯新增对象和值归一化仍可通过 ensureCompatibleSchema /
// normalizeLegacyProtocolValues 原地补齐。
const currentSchemaVersion = 3

// ErrUnsupportedSchemaVersion marks a database that this build must not touch.
var ErrUnsupportedSchemaVersion = errors.New("unsupported database schema version")

func (s *Store) ensureSchema(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	var hasObjects int
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_master
			WHERE name NOT LIKE 'sqlite_%'
		)`).Scan(&hasObjects); err != nil {
		return fmt.Errorf("inspect database schema: %w", err)
	}

	if hasObjects == 0 {
		if version != 0 {
			return unsupportedSchemaVersion(version)
		}
		if err := s.initializeSchema(ctx); err != nil {
			return err
		}
	} else if version == 2 {
		if err := s.migrateV2toV3(ctx); err != nil {
			return err
		}
	} else if version != currentSchemaVersion {
		return unsupportedSchemaVersion(version)
	}

	// Additive, backward-compatible objects may be introduced without bumping
	// currentSchemaVersion.
	if err := s.ensureCompatibleSchema(ctx); err != nil {
		return err
	}

	// The protocol rename changes values, not columns. Normalize existing data
	// before any provider snapshot is rebuilt from the database.
	if err := s.normalizeLegacyProtocolValues(ctx); err != nil {
		return err
	}

	// Reservations are process-local. A previous process cannot still own one
	// after this process has opened the database.
	if _, err := s.recoverStaleReservations(ctx); err != nil {
		return err
	}
	s.logger.Info("database schema ready", "version", currentSchemaVersion)
	return nil
}

// ensureCompatibleSchema adds tables that can be created idempotently on
// databases already stamped with currentSchemaVersion. Keep this limited to
// additive objects: destructive changes still require a schema-version bump.
func (s *Store) ensureCompatibleSchema(ctx context.Context) error {
	// v3 的配额租约表是纯新增对象，已标记 currentSchemaVersion 的库可以
	// 原地补上。放在兼容路径而不是只放在 canonical DDL 里，否则升级后的库
	// 能启动成功，却在第一次涉及配额租约的请求上失败。
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS quota_reservation_leases (
		request_id    TEXT NOT NULL,
		scope         TEXT NOT NULL,
		target_id     TEXT NOT NULL,
		reserved      INTEGER NOT NULL,
		released      INTEGER NOT NULL DEFAULT 0,
		lease_until   INTEGER NOT NULL,
		last_error    TEXT,
		created_at    INTEGER NOT NULL,
		PRIMARY KEY (request_id, scope, target_id)
	)`); err != nil {
		return fmt.Errorf("ensure quota reservation lease table: %w", err)
	}
	// 租约清扫按 (released, lease_until) 过滤；主键是 request_id 前缀，
	// 对这两个谓词无能为力，没有索引时每 10 分钟一次全表扫。
	if _, err := s.db.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_quota_lease_state ON quota_reservation_leases(released, lease_until)`); err != nil {
		return fmt.Errorf("ensure quota reservation lease index: %w", err)
	}
	// 密钥级每日用量计数（2026-11-17）。
	//
	// 纯新增表，老库可以原地补 —— 与配额租约表同一类对象。计数按本地日界
	// 分桶（day 是 'YYYY-MM-DD' 文本），所以跨天不需要任何清零任务：
	// 新的一天就是新的一行。
	//
	// requests / tokens 是**已放行**的累计值，在请求准入时与限额判定写在
	// 同一条 UPDATE 里（见 Store.ReserveDailyQuota），因此并发请求被 SQLite
	// 写锁串行化，不存在「都读到同一个已用量然后全部通过」的超发。
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS access_key_daily_usage (
		access_key_id TEXT NOT NULL,
		day           TEXT NOT NULL,
		requests      INTEGER NOT NULL DEFAULT 0,
		tokens        INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (access_key_id, day)
	)`); err != nil {
		return fmt.Errorf("ensure access key daily usage table: %w", err)
	}
	for _, stmt := range []string{dailyQuotaReservationsDDL, dailyQuotaLeaseIndexDDL, dailyQuotaUsageTriggerDDL} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("ensure daily quota reservation schema: %w", err)
		}
	}
	// cache creation 的 token 归档列。
	//
	// 这些是**带默认值的纯新增列**，旧库可以原地升级，不需要提升
	// currentSchemaVersion（破坏性变更才需要）。v3 只记录 token 用量，
	// 不再有任何单价/金额语义：cached_creation_tokens 与 cached_tokens
	// 一样只是用量明细，0 表示旧记录未报告该字段。
	for _, col := range []struct {
		table  string
		column string
		decl   string
	}{
		{"routes", "preferred_model_id", "TEXT REFERENCES upstream_models(id) ON DELETE SET NULL"},
		{"providers", "connections", "TEXT NOT NULL DEFAULT '[]'"},
		{"providers", "default_credential_id", "TEXT NOT NULL DEFAULT ''"},
		{"providers", "connection_health", "TEXT NOT NULL DEFAULT '{}'"},
		{"upstream_models", "connection_protocol", "TEXT NOT NULL DEFAULT ''"},
		{"upstream_models", "credential_id", "TEXT NOT NULL DEFAULT ''"},
		{"upstream_models", "protocol", "TEXT NOT NULL DEFAULT ''"},
		{"upstream_models", "endpoint", "TEXT NOT NULL DEFAULT ''"},
		{"upstream_models", "native_responses_compact", "INTEGER NOT NULL DEFAULT 0"},
		{"upstream_models", "native_protocol", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "cached_creation_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_daily_rollups", "cached_creation_tokens", "INTEGER NOT NULL DEFAULT 0"},
		// 2026-10-23：调用历史要回答「实际是谁接的、上下游各是什么协议」。
		// 这两列都是**固化值**，不是 JOIN 当前配置：provider 改名/删除、
		// 路由改协议后，旧记录仍应显示当时的事实。
		{"usage_records", "provider_name", "TEXT"},
		{"usage_records", "upstream_protocol", "TEXT"},
		// 调用历史要能回答「这次请求来自哪个客户端」。值来自入口处的
		// httpx.ClientIPOf（已按 trusted_proxy_cidrs 解析可信转发链）；
		// 旧记录为空，界面显示为未记录，不能拿当前配置反推。
		{"usage_records", "request_ip", "TEXT"},
		// 2026-10-29：访问密钥支持在列表里再次复制。key_hash 仍然只用于
		// 鉴权查询；key_enc 是明文的可选加密副本，旧库补列后历史行为空，
		// 因此老密钥仍然不可回读，也没有任何明文回退路径。
		{"access_keys", "key_enc", "BLOB"},
		// 2026-11-17：密钥级每日限额（请求数 / token）。
		//
		// 与 rpm/tpm 的区别是**窗口宽度**：rpm/tpm 是滑动的一分钟，靠内存桶
		// 计数、重启归零也无关紧要；每日限额必须跨重启、跨进程保持一致，
		// 否则「重启一次就多一整天的额度」—— 所以它落在库里（见
		// access_key_daily_usage），内存里只放**在途预占**。
		//
		// 0 = 不限，与 rpm/tpm 同口径。
		{"access_keys", "daily_request_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"access_keys", "daily_token_limit", "INTEGER NOT NULL DEFAULT 0"},
		// 2026-10-31：调用历史要回答「这次请求实际用了几档思考强度」。
		//
		// 存的是**实际下发给上游**的档位（经过模型能力夹取之后），不是客户端
		// 请求的原始值 —— 后者在从「请求 max、模型只支持 high」的夹取场景下
		// 会让人误以为上游收到了 max。取值来源见 ingress.EffortLabel。
		//
		// 空串 = 本次没有思考（未请求、或模型明确不支持被剥掉、或旧记录）。
		// 不参与任何聚合（usage_daily_rollups 不加此列）：它是逐条排障线索，
		// 不是报表口径。
		{"usage_records", "effort", "TEXT"},
		// 2026-11-01：调用历史要能显示「已被删除的密钥当时叫什么」。
		//
		// 现状是 key 名靠 LEFT JOIN access_keys 取，密钥一删名字就没了，
		// 历史上那几百行只剩一串 sha256 十六进制 id。跟 provider_name 一样
		// 固化成本很低（一次写入多一列），而不固化就永久丢信息 —— 删掉的
		// 密钥不可能再被查回来补名字。
		//
		// 空串 = 升级前的旧记录，界面回退到 key_id。
		{"usage_records", "key_name", "TEXT"},
		// 2026-11-09：思考方言按模型配置。
		//
		// 同一个中转站常常同时卖 GPT、DeepSeek、GLM、Qwen，而四家表达
		// 「开关思考」的字段互不兼容（详见 internal/dialect）。把方言
		// 挂在上游模型上而不是 provider 上，是唯一能让「一个 base URL
		// 下多个厂商的模型各说各话」的放法。
		//
		// NULL / 空串 = 自动（按模型名推断），与 dialect.Auto 同义。
		{"upstream_models", "thinking_dialect", "TEXT"},
		// 2026-11-10：能否关闭思考，改为可实测纠正的三态。
		//
		// 厂商文档说 GLM-5.3 / Kimi K3 / MiniMax-M3.1-Flash 不能关，那张表
		// 描述的是**直连厂商端点**。中转站会做归一化，实测 opencode.ai 的
		// glm-5.3、kimi-k3.1-pro 都接受 thinking:{type:"disabled"} —— 按文档
		// 表降级成「最低档」会让用户点了关闭、上游照旧思考并计费。
		//
		// NULL = 按文档表（默认，存量数据行为不变），1/0 = 以实测为准。
		{"upstream_models", "can_disable_thinking", "INTEGER"},
	} {
		if err := s.ensureAdditiveColumn(ctx, col.table, col.column, col.decl); err != nil {
			return err
		}
	}
	// 2026-11-01 修审计 #5：归档表改成 (user_id, day) / (access_key_id, day)
	// 复合索引。
	//
	// 归档支的谓词是「day 裸列区间 AND user_id 等值」（见 usage_source.go 的
	// 交集规则注释）。只有单列索引时 SQLite 只能用其中一个：带上 user_id 就
	// 走 idx_rollup_user 定位该用户的全部历史归档行，day 区间降级成残余过滤
	// —— 用户的历史越长，这条越接近全扫。实测计划（同一 DDL、内存库）：
	//
	//	day 区间 + user_id ：SEARCH usage_daily_rollups USING INDEX idx_rollup_user (user_id=?)
	//	改成复合索引      ：SEARCH usage_daily_rollups USING INDEX idx_rollup_user_day (user_id=? AND day>? AND day<?)
	//
	// 旧单列索引必须删掉：CREATE INDEX IF NOT EXISTS 不替换同名旧索引，
	// 而 (user_id, day) 的前缀已覆盖 (user_id) 的全部用途，留着只是让每次
	// 归档写入多维护一棵 B 树。DROP/CREATE 都是幂等的。
	for _, idx := range []struct{ drop, create string }{
		{
			`DROP INDEX IF EXISTS idx_rollup_user`,
			`CREATE INDEX IF NOT EXISTS idx_rollup_user_day
				ON usage_daily_rollups(user_id, day)`,
		},
		{
			`DROP INDEX IF EXISTS idx_rollup_key`,
			`CREATE INDEX IF NOT EXISTS idx_rollup_key_day
				ON usage_daily_rollups(access_key_id, day)`,
		},
	} {
		if _, err := s.db.ExecContext(ctx, idx.drop); err != nil {
			return fmt.Errorf("drop legacy rollup index: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, idx.create); err != nil {
			return fmt.Errorf("ensure rollup composite index: %w", err)
		}
	}
	// 外键列索引（2026-12 性能审计）。
	//
	// SQLite 在父表 DELETE/UPDATE 时会对每个引用子表做一次「有没有
	// 匹配行」的检查；子表没有对应索引时就是全表扫描。provider 被
	// 四张表引用（凭据、模型、路由、路由目标），删一个 provider 等于
	// 扫四遍全表，且这是管理面最常用的删除操作之一。
	//
	// 这些索引同时服务于按 provider 列举子资源的查询（凭据列表、
	// 模型列表、路由目标列表）。
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_provider_credentials_provider ON provider_credentials(provider_id)`,
		`CREATE INDEX IF NOT EXISTS idx_upstream_models_provider ON upstream_models(provider_id)`,
		`CREATE INDEX IF NOT EXISTS idx_routes_provider ON routes(provider_id)`,
		`CREATE INDEX IF NOT EXISTS idx_routes_model ON routes(upstream_model_id)`,
		`CREATE INDEX IF NOT EXISTS idx_route_targets_provider ON route_targets(provider_id)`,
		`CREATE INDEX IF NOT EXISTS idx_route_targets_model ON route_targets(upstream_model_id)`,
		`CREATE INDEX IF NOT EXISTS idx_access_keys_group ON access_keys(group_id)`,
		`CREATE INDEX IF NOT EXISTS idx_routes_preferred_model ON routes(preferred_model_id)`,
		`CREATE INDEX IF NOT EXISTS idx_providers_network ON providers(network_id)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("ensure foreign-key index: %w", err)
		}
	}
	// 旧库的 trg_update_usage_totals 不包含新列，DROP + CREATE 让新增列
	// 从下一行明细开始进入终身累计。DROP/CREATE 都是幂等的，且触发器只
	// 影响后续 INSERT。
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS trg_update_usage_totals`); err != nil {
		return fmt.Errorf("refresh usage totals trigger: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, usageTotalsInsertTriggerDDL); err != nil {
		return fmt.Errorf("recreate usage totals trigger: %w", err)
	}
	return nil
}

// ensureAdditiveColumn 在列不存在时给已有表补一列。
//
// 只接受**可空或带默认值**的新增列：SQLite 的 ALTER TABLE ADD COLUMN
// 无法给旧行补一个没有默认值的 NOT NULL 列。调用方传的 decl 必须满足
// 这一点，否则 ALTER 会在旧库上失败（新库走 canonical DDL，不受影响）。
func (s *Store) ensureAdditiveColumn(ctx context.Context, table, column, decl string) error {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return fmt.Errorf("inspect %s columns: %w", table, err)
	}

	found := false
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan %s columns: %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read %s columns: %w", table, err)
	}
	// 必须先关闭行集再执行 ALTER：写池是单连接（SetMaxOpenConns(1)），
	// 行集未释放时 Exec 会等待同一个连接，形成永久自锁。
	rows.Close()
	if found {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+column+` `+decl); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// normalizeLegacyProtocolValues upgrades the protocol values introduced before
// the switch to chat / response. It is a data-only migration (the column types
// and indexes are unchanged), so databases keep the same schema version.
func (s *Store) normalizeLegacyProtocolValues(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin protocol value migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // no-op after commit

	updates := []struct {
		name string
		sql  string
	}{
		{
			name: "providers.protocol",
			sql: `UPDATE providers
				SET protocol = CASE protocol
					WHEN ? THEN ?
					WHEN ? THEN ?
					ELSE protocol
				END
				WHERE protocol IN (?, ?)`,
		},
		{
			name: "usage_records.ingress_protocol",
			sql: `UPDATE usage_records
				SET ingress_protocol = CASE ingress_protocol
					WHEN ? THEN ?
					WHEN ? THEN ?
					ELSE ingress_protocol
				END
				WHERE ingress_protocol IN (?, ?)`,
		},
		{
			name: "usage_daily_rollups.ingress_protocol",
			sql: `UPDATE usage_daily_rollups
				SET ingress_protocol = CASE ingress_protocol
					WHEN ? THEN ?
					WHEN ? THEN ?
					ELSE ingress_protocol
				END
				WHERE ingress_protocol IN (?, ?)`,
		},
	}

	for _, update := range updates {
		result, err := tx.ExecContext(ctx, update.sql,
			wireproto.LegacyChat, wireproto.Chat,
			wireproto.LegacyResponse, wireproto.Response,
			wireproto.LegacyChat, wireproto.LegacyResponse,
		)
		if err != nil {
			return fmt.Errorf("migrate %s: %w", update.name, err)
		}
		if changed, err := result.RowsAffected(); err == nil && changed > 0 {
			s.logger.Info("migrated legacy protocol values", "field", update.name, "rows", changed)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit protocol value migration: %w", err)
	}
	return nil
}

func unsupportedSchemaVersion(found int) error {
	return fmt.Errorf(
		"%w: found %d, require %d; export the configuration, recreate the database, then import it",
		ErrUnsupportedSchemaVersion, found, currentSchemaVersion)
}

// migrateV2toV3 removes the billing model from a schema-v2 database.
//
// The export runs outside any transaction and is strictly read-only. Every
// dataset must be written before anything is destroyed: a failed export
// aborts startup with the database untouched. Drops/DDL then run in a single
// transaction with the schema version bump.
func (s *Store) migrateV2toV3(ctx context.Context) error {
	if s.dbPath == "" || strings.Contains(s.dbPath, ":memory:") {
		s.logger.Info("schema v2 -> v3: skipping pre-v3 billing export for in-memory database")
	} else {
		dir := s.dbPath + ".pre-v3-export-" + strconv.FormatInt(time.Now().UnixMilli(), 10)
		if err := s.exportPreV3Billing(ctx, dir); err != nil {
			return fmt.Errorf("export pre-v3 billing data: %w", err)
		}
		s.logger.Info("schema v2 -> v3: exported billing data", "dir", dir)
	}
	if err := s.normalizeCostPendingUsage(ctx); err != nil {
		return err
	}

	// 兜底重建路径会 DROP 并重建整张表。在 _foreign_keys=ON 时，DROP TABLE
	// users 会隐式 DELETE 并级联清空 access_keys；DROP TABLE upstream_models
	// 还会被 routes 的 ON DELETE RESTRICT 卡死。迁移期间必须关闭外键约束，
	// 改由提交前的 foreign_key_check 显式校验结果。
	//
	// PRAGMA foreign_keys 在事务内是 no-op，所以必须在 dropV2BillingObjects
	// 开启事务之前执行。写池是单连接（SetMaxOpenConns(1)），该设置对后续
	// 所有语句都生效；defer 保证无论成功失败都恢复约束。
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return fmt.Errorf("disable foreign keys for v3 migration: %w", err)
	}
	defer func() {
		if _, err := s.db.ExecContext(context.Background(), `PRAGMA foreign_keys=ON`); err != nil {
			s.logger.Error("schema v2 -> v3: cannot re-enable foreign keys", "error", err)
		}
	}()

	if err := s.dropV2BillingObjects(ctx); err != nil {
		return err
	}
	s.logger.Info("schema v2 -> v3 migration complete")
	return nil
}

// exportPreV3Billing writes the billing datasets to dir before they are
// dropped.
//
// A missing table/column is the only degradable case (an older database may
// simply not have that object). Every other failure — SQLITE_BUSY, I/O,
// disk full — must abort the migration before anything is dropped.
func (s *Store) exportPreV3Billing(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create export dir: %w", err)
	}
	datasets := []exportDataset{
		{"balance_topups.csv", "balance_topups", nil, `SELECT * FROM balance_topups`},
		{"balance_charges.csv", "balance_charges", nil, `SELECT * FROM balance_charges`},
		{"balance_pending.csv", "balance_pending", nil, `SELECT * FROM balance_pending`},
		{"users_balance.csv", "users",
			[]string{"id", "balance_cents", "balance_remainder"},
			`SELECT id, balance_cents, balance_remainder FROM users`},
		{"upstream_model_prices.csv", "upstream_models",
			[]string{"id", "provider_id", "model_id", "price_input", "price_cache_hit", "price_cache_creation", "price_output"},
			`SELECT id, provider_id, model_id, price_input, price_cache_hit, price_cache_creation, price_output FROM upstream_models`},
		{"usage_costs.csv", "usage_records",
			[]string{"id", "request_id", "user_id", "cost_total", "charge_attempts", "charge_next_at", "charge_last_error"},
			`SELECT id, request_id, user_id, cost_total, charge_attempts, charge_next_at, charge_last_error FROM usage_records`},
		{"usage_totals_cost.csv", "usage_totals",
			[]string{"cost_total"},
			`SELECT cost_total FROM usage_totals`},
		{"usage_daily_rollups_cost.csv", "usage_daily_rollups",
			[]string{"day", "provider_id", "public_model", "upstream_model", "access_key_id", "user_id", "cost_total", "cost_pending_count"},
			`SELECT day, provider_id, public_model, upstream_model, access_key_id, user_id, cost_total, cost_pending_count FROM usage_daily_rollups`},
	}
	for _, ds := range datasets {
		if err := s.exportPreV3Dataset(ctx, dir, ds); err != nil {
			return err
		}
	}
	return nil
}

type exportDataset struct {
	name   string
	table  string
	header []string
	query  string
}

// isMissingExportObject reports whether err means the dataset's table or one
// of its columns does not exist in this (older) database.
func isMissingExportObject(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column")
}

func (s *Store) exportPreV3Dataset(ctx context.Context, dir string, ds exportDataset) error {
	name := ds.name
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}

	rows, err := s.db.QueryContext(ctx, ds.query)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "no such column") && ds.table != "":
			// 旧 v2 库缺少某个钱列：退回 SELECT *，用实际列名做表头，
			// 尽量把仍然存在的数据导出。
			rows, err = s.db.QueryContext(ctx, `SELECT * FROM "`+ds.table+`"`)
			if err != nil {
				if isMissingExportObject(err) {
					return finishExportFile(f, nil, name)
				}
				_ = f.Close()
				return fmt.Errorf("query %s: %w", name, err)
			}
			ds.header = nil
		case isMissingExportObject(err):
			// 整个对象都不存在：写空文件，等同于「没有可导出的内容」。
			return finishExportFile(f, nil, name)
		default:
			_ = f.Close()
			return fmt.Errorf("query %s: %w", name, err)
		}
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("columns of %s: %w", name, err)
	}
	header := ds.header
	if len(header) == 0 {
		header = cols
	}
	w := csv.NewWriter(f)
	if err := w.Write(header); err != nil {
		_ = f.Close()
		return fmt.Errorf("write header of %s: %w", name, err)
	}

	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			_ = f.Close()
			return fmt.Errorf("scan %s: %w", name, err)
		}
		record := make([]string, len(values))
		for i, v := range values {
			switch t := v.(type) {
			case nil:
				record[i] = ""
			case string:
				record[i] = t
			case []byte:
				record[i] = string(t)
			case int64:
				record[i] = strconv.FormatInt(t, 10)
			case float64:
				record[i] = strconv.FormatFloat(t, 'g', -1, 64)
			case bool:
				record[i] = strconv.FormatBool(t)
			default:
				record[i] = fmt.Sprint(t)
			}
		}
		if err := w.Write(record); err != nil {
			_ = f.Close()
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	if err := rows.Err(); err != nil {
		_ = f.Close()
		return fmt.Errorf("iterate %s: %w", name, err)
	}
	return finishExportFile(f, w, name)
}

// finishExportFile flushes the CSV writer, fsyncs and closes the file. Every
// step is checked: an export that silently lost its tail is not an export.
func finishExportFile(f *os.File, w *csv.Writer, name string) error {
	if w != nil {
		w.Flush()
		if err := w.Error(); err != nil {
			_ = f.Close()
			return fmt.Errorf("flush %s: %w", name, err)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}
	return nil
}

// normalizeCostPendingUsage folds the retired cost_pending usage state into
// reported. usage_state 的词表是 none|missing|reported（见 usage_contract.go），
// cost_pending 不在其中；status 与 usage_state 是不同的维度，不能混用。
func (s *Store) normalizeCostPendingUsage(ctx context.Context) error {
	exists, err := storeHasColumn(ctx, s.db, "usage_records", "usage_state")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE usage_records SET usage_state = 'reported'
		  WHERE usage_state = 'cost_pending'`)
	if err != nil {
		return fmt.Errorf("normalize cost_pending usage: %w", err)
	}
	if n, aerr := res.RowsAffected(); aerr == nil && n > 0 {
		s.logger.Info("schema v2 -> v3: normalized cost_pending usage", "rows", n)
	}
	return nil
}

// dropV2BillingObjects removes the billing tables, columns, index and trigger.
//
// ALTER TABLE DROP COLUMN is attempted first. It fails when a column is still
// referenced by an index/trigger/view; in that case the table is rebuilt from
// its canonical v3 definition, keeping every surviving column.
func (s *Store) dropV2BillingObjects(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin v3 migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // no-op after commit

	// Destroy dependent objects before touching columns.
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS trg_update_usage_totals_cost`,
		`DROP TRIGGER IF EXISTS trg_update_usage_totals`,
		`DROP INDEX IF EXISTS idx_usage_charge_retry`,
		`DROP TABLE IF EXISTS balance_charges`,
		`DROP TABLE IF EXISTS balance_pending`,
		`DROP TABLE IF EXISTS balance_topups`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("drop billing object: %w", err)
		}
	}

	drops := []struct {
		table string
		cols  []string
	}{
		{"upstream_models", []string{"price_input", "price_cache_hit", "price_cache_creation", "price_output"}},
		{"users", []string{"balance_cents", "balance_remainder"}},
		{"usage_records", []string{"cost_total", "charge_attempts", "charge_next_at", "charge_last_error"}},
		{"usage_totals", []string{"cost_total"}},
		{"usage_daily_rollups", []string{"cost_total", "cost_pending_count"}},
	}
	for _, spec := range drops {
		for _, col := range spec.cols {
			exists, err := storeHasColumn(ctx, tx, spec.table, col)
			if err != nil {
				return err
			}
			if !exists {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`ALTER TABLE `+spec.table+` DROP COLUMN `+col); err != nil {
				if rerr := rebuildTableWithoutColumns(ctx, tx, spec.table, spec.cols); rerr != nil {
					return fmt.Errorf("drop %s.%s: %w (rebuild: %v)", spec.table, col, err, rerr)
				}
				break
			}
		}
	}

	if _, err := tx.ExecContext(ctx, usageTotalsInsertTriggerDDL); err != nil {
		return fmt.Errorf("recreate usage totals trigger: %w", err)
	}
	// 外键迁移期间是关闭的，所以提交前必须显式检查：否则带悬空引用的库
	// 会被提交，问题留到下一次启动才暴露。
	if err := checkForeignKeyViolations(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
		return fmt.Errorf("write schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit v3 migration: %w", err)
	}
	return nil
}

// checkForeignKeyViolations fails when PRAGMA foreign_key_check reports any
// dangling reference. It works inside a transaction and regardless of whether
// enforcement is currently enabled.
func checkForeignKeyViolations(ctx context.Context, ex execer) error {
	rows, err := ex.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("check foreign keys: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var (
			table  string
			rowid  sql.NullInt64
			parent string
			fkid   int
		)
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("scan foreign key violation: %w", err)
		}
		return fmt.Errorf(
			"foreign key violation after v3 migration: table %s rowid %d references %s",
			table, rowid.Int64, parent)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("check foreign keys: %w", err)
	}
	return nil
}

// storeHasColumn reports whether table has the named column.
func storeHasColumn(ctx context.Context, ex execer, table, column string) (bool, error) {
	rows, err := ex.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("scan %s columns: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// rebuildTableWithoutColumns rebuilds a table from the canonical v3 DDL while
// keeping only the columns that are not being dropped.
func rebuildTableWithoutColumns(ctx context.Context, tx execer, table string, dropCols []string) error {
	existing, err := allTableColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	drop := make(map[string]bool, len(dropCols))
	for _, c := range dropCols {
		drop[c] = true
	}
	var keep []string
	for _, c := range existing {
		if !drop[c] {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		return fmt.Errorf("refusing to rebuild %s with no columns", table)
	}

	tmp := table + "__v3new"
	ddl, err := v3TableDDL(tmp, table)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	quoted := make([]string, len(keep))
	for i, c := range keep {
		quoted[i] = `"` + strings.ReplaceAll(c, `"`, `""`) + `"`
	}
	cols := strings.Join(quoted, ", ")
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO "%s" (%s) SELECT %s FROM "%s"`, tmp, cols, cols, table)); err != nil {
		return fmt.Errorf("copy %s: %w", table, err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE "`+table+`"`); err != nil {
		return fmt.Errorf("drop old %s: %w", table, err)
	}
	if _, err := tx.ExecContext(ctx,
		`ALTER TABLE "`+tmp+`" RENAME TO "`+table+`"`); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return recreateTableObjects(ctx, tx, table)
}

func allTableColumns(ctx context.Context, ex execer, table string) ([]string, error) {
	rows, err := ex.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan %s columns: %w", table, err)
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

// v3TableDDL returns the canonical v3 DDL for a rebuilt table under a new name.
func v3TableDDL(name, original string) (string, error) {
	switch original {
	case "upstream_models":
		return fmt.Sprintf(`CREATE TABLE "%s" (
			id                TEXT PRIMARY KEY,
			provider_id       TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			model_id          TEXT NOT NULL,
			display_name      TEXT,
			context_window    INTEGER,
			max_output_tokens INTEGER,
			supports_thinking INTEGER,
			effort_levels     TEXT,
			thinking_dialect  TEXT,
			can_disable_thinking INTEGER,
			protocol          TEXT NOT NULL DEFAULT '',
			endpoint          TEXT NOT NULL DEFAULT '',
			native_responses_compact INTEGER NOT NULL DEFAULT 0,
			native_protocol   INTEGER NOT NULL DEFAULT 0,
			connection_protocol TEXT NOT NULL DEFAULT '',
			credential_id     TEXT NOT NULL DEFAULT '',
			UNIQUE (provider_id, model_id)
		)`, name), nil
	case "users":
		return fmt.Sprintf(`CREATE TABLE "%s" (
			id                 TEXT PRIMARY KEY,
			username           TEXT NOT NULL COLLATE NOCASE UNIQUE,
			display_name       TEXT,
			password_hash      TEXT NOT NULL,
			role               TEXT NOT NULL DEFAULT 'user',
			status             TEXT NOT NULL DEFAULT 'active',
			quota_tokens       INTEGER NOT NULL DEFAULT 0,
			reserved_tokens    INTEGER NOT NULL DEFAULT 0,
			auth_version       INTEGER NOT NULL DEFAULT 1,
			group_id           TEXT REFERENCES groups(id) ON DELETE SET NULL,
			remark             TEXT,
			created_at         INTEGER NOT NULL,
			updated_at         INTEGER NOT NULL,
			last_login_at      INTEGER NOT NULL DEFAULT 0
		)`, name), nil
	case "usage_records":
		return fmt.Sprintf(`CREATE TABLE "%s" (
			id                TEXT PRIMARY KEY,
			ts                INTEGER NOT NULL,
			access_key_id     TEXT NOT NULL,
			user_id           TEXT,
			public_model      TEXT NOT NULL,
			provider_id       TEXT NOT NULL,
			provider_name     TEXT,
			upstream_model    TEXT NOT NULL,
			ingress_protocol  TEXT NOT NULL,
			upstream_protocol TEXT,
			stream            INTEGER NOT NULL,
			input_tokens      INTEGER NOT NULL DEFAULT 0,
			output_tokens     INTEGER NOT NULL DEFAULT 0,
			total_tokens      INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
			cached_tokens     INTEGER NOT NULL DEFAULT 0,
			cached_creation_tokens INTEGER NOT NULL DEFAULT 0,
			usage_state       TEXT NOT NULL,
			status            TEXT NOT NULL,
			http_status       INTEGER NOT NULL,
			error_code        TEXT,
			error_detail      TEXT,
			latency_ms        INTEGER NOT NULL,
			ttfb_ms           INTEGER NOT NULL DEFAULT 0,
			request_id        TEXT,
			request_ip        TEXT,
			effort            TEXT,
			key_name          TEXT,
			route_trace       TEXT
		)`, name), nil
	case "usage_totals":
		return fmt.Sprintf(`CREATE TABLE "%s" (
			id                 INTEGER PRIMARY KEY CHECK (id = 1),
			request_count      INTEGER NOT NULL DEFAULT 0,
			success_count      INTEGER NOT NULL DEFAULT 0,
			error_count        INTEGER NOT NULL DEFAULT 0,
			total_tokens       INTEGER NOT NULL DEFAULT 0,
			first_record_at    INTEGER NOT NULL DEFAULT 0,
			pruned_through_day TEXT NOT NULL DEFAULT ''
		)`, name), nil
	case "usage_daily_rollups":
		return fmt.Sprintf(`CREATE TABLE "%s" (
			day              TEXT NOT NULL,
			user_id          TEXT NOT NULL DEFAULT '',
			access_key_id    TEXT NOT NULL DEFAULT '',
			public_model     TEXT NOT NULL DEFAULT '',
			upstream_model   TEXT NOT NULL DEFAULT '',
			provider_id      TEXT NOT NULL DEFAULT '',
			ingress_protocol TEXT NOT NULL DEFAULT '',
			stream           INTEGER NOT NULL DEFAULT 0,
			request_count    INTEGER NOT NULL DEFAULT 0,
			success_count    INTEGER NOT NULL DEFAULT 0,
			error_count      INTEGER NOT NULL DEFAULT 0,
			input_tokens     INTEGER NOT NULL DEFAULT 0,
			output_tokens    INTEGER NOT NULL DEFAULT 0,
			cached_tokens    INTEGER NOT NULL DEFAULT 0,
			cached_creation_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens     INTEGER NOT NULL DEFAULT 0,
			ttfb_sum_ms      INTEGER NOT NULL DEFAULT 0,
			ttfb_count       INTEGER NOT NULL DEFAULT 0,
			ok_ttfb_sum_ms   INTEGER NOT NULL DEFAULT 0,
			ok_ttfb_count    INTEGER NOT NULL DEFAULT 0,
			ok_output_tokens INTEGER NOT NULL DEFAULT 0,
			ok_latency_sum_ms INTEGER NOT NULL DEFAULT 0,
			ok_sample_count INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (day, user_id, access_key_id, public_model, upstream_model,
			             provider_id, ingress_protocol, stream)
		)`, name), nil
	}
	return "", fmt.Errorf("no v3 rebuild DDL for table %s", original)
}

func recreateTableObjects(ctx context.Context, tx execer, table string) error {
	var stmts []string
	switch table {
	case "usage_records":
		stmts = []string{
			`CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage_records(ts)`,
			`CREATE INDEX IF NOT EXISTS idx_usage_key_ts ON usage_records(access_key_id, ts)`,
			`CREATE INDEX IF NOT EXISTS idx_usage_model_ts ON usage_records(public_model, ts)`,
			`CREATE INDEX IF NOT EXISTS idx_usage_prov_ts ON usage_records(provider_id, ts)`,
			`CREATE INDEX IF NOT EXISTS idx_usage_user_ts ON usage_records(user_id, ts)`,
			`CREATE TRIGGER IF NOT EXISTS trg_update_used_tokens
			 AFTER INSERT ON usage_records
			 BEGIN
			   UPDATE access_keys SET used_tokens = used_tokens + NEW.total_tokens
			   WHERE id = NEW.access_key_id;
			 END`,
			`CREATE TRIGGER IF NOT EXISTS trg_update_user_usage_totals
			 AFTER INSERT ON usage_records
			 BEGIN
			   INSERT INTO user_usage_totals (user_id, total_tokens)
			     SELECT NEW.user_id, NEW.total_tokens WHERE NEW.user_id <> ''
			   ON CONFLICT(user_id) DO UPDATE SET
			     total_tokens = total_tokens + excluded.total_tokens;
			 END`,
		}
	case "users":
		stmts = []string{`CREATE INDEX IF NOT EXISTS idx_users_group ON users(group_id)`}
	case "usage_daily_rollups":
		stmts = []string{
			`CREATE INDEX IF NOT EXISTS idx_rollup_day ON usage_daily_rollups(day)`,
			`CREATE INDEX IF NOT EXISTS idx_rollup_user_day ON usage_daily_rollups(user_id, day)`,
			`CREATE INDEX IF NOT EXISTS idx_rollup_key_day ON usage_daily_rollups(access_key_id, day)`,
		}
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("recreate objects on %s: %w", table, err)
		}
	}
	return nil
}

func (s *Store) initializeSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema initialization: %w", err)
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // no-op after commit

	for i, stmt := range canonicalSchemaStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("initialize schema statement %d: %w", i+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
		return fmt.Errorf("write schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema initialization: %w", err)
	}
	return nil
}

// canonicalSchemaStatements is the complete, authoritative schema. Do not add
// best-effort ALTER/backfill statements here: unsupported databases are
// rejected before any statement runs.
//
// usageTotalsInsertTriggerDDL 单独抽成常量，是因为它既要出现在 canonical
// schema 里，又要在 ensureCompatibleSchema 中随新增列重建 —— 两处必须逐字
// 同一份定义，否则「新库的累计含新列、旧库的不含」会静默分叉。
const usageTotalsInsertTriggerDDL = `CREATE TRIGGER trg_update_usage_totals
 AFTER INSERT ON usage_records
 BEGIN
   UPDATE usage_totals SET
     request_count    = request_count + 1,
     success_count    = success_count + CASE WHEN NEW.status = 'ok' THEN 1 ELSE 0 END,
	 error_count      = error_count + CASE WHEN NEW.status NOT IN ('ok', 'canceled') THEN 1 ELSE 0 END,
	     total_tokens     = total_tokens + NEW.total_tokens,
	     first_record_at  = CASE WHEN first_record_at = 0 THEN NEW.ts
                             ELSE MIN(first_record_at, NEW.ts) END
   WHERE id = 1;
 END`

var canonicalSchemaStatements = []string{
	`CREATE TABLE networks (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL UNIQUE,
		proxy_url  TEXT NOT NULL,
		created_at INTEGER NOT NULL
	)`,
	`CREATE TABLE providers (
		id                 TEXT PRIMARY KEY,
		slug               TEXT NOT NULL UNIQUE,
		name               TEXT NOT NULL,
		protocol           TEXT NOT NULL DEFAULT 'auto',
		endpoint           TEXT NOT NULL,
		enabled            INTEGER NOT NULL DEFAULT 1,
		timeout_ms         INTEGER NOT NULL DEFAULT 0,
		max_retries        INTEGER NOT NULL DEFAULT 2,
		network_id         TEXT REFERENCES networks(id) ON DELETE SET NULL,
		created_at         INTEGER NOT NULL,
		updated_at         INTEGER NOT NULL,
		connections        TEXT NOT NULL DEFAULT '[]',
		default_credential_id TEXT NOT NULL DEFAULT '',
		-- 每条连接协议最近一次实测的结论（JSON：协议 → {ok,latency_ms,tested_at,message}）。
		-- 与运行时 Ready 不同：这是管理员做过的一次「这条协议通不通」的记录，
		-- 用于把测通的协议在界面上标绿；没测过就是空对象，不代表失败。
		connection_health  TEXT NOT NULL DEFAULT '{}'
	)`,
	`CREATE TABLE provider_credentials (
		id             TEXT PRIMARY KEY,
		provider_id    TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
		label          TEXT,
		api_key_enc    BLOB NOT NULL,
		enabled        INTEGER NOT NULL DEFAULT 1,
		weight         INTEGER NOT NULL DEFAULT 1,
		status         TEXT NOT NULL DEFAULT 'healthy',
		cooldown_until INTEGER NOT NULL DEFAULT 0,
		created_at     INTEGER NOT NULL
	)`,
	`CREATE TABLE upstream_models (
		id                TEXT PRIMARY KEY,
		provider_id       TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
		model_id          TEXT NOT NULL,
		display_name      TEXT,
		context_window    INTEGER,
		max_output_tokens INTEGER,
		supports_thinking INTEGER,
		effort_levels     TEXT,
		protocol          TEXT NOT NULL DEFAULT '',
		endpoint          TEXT NOT NULL DEFAULT '',
		native_responses_compact INTEGER NOT NULL DEFAULT 0,
		native_protocol   INTEGER NOT NULL DEFAULT 0,
		connection_protocol TEXT NOT NULL DEFAULT '',
		credential_id     TEXT NOT NULL DEFAULT '',
		UNIQUE (provider_id, model_id)
	)`,
	`CREATE TABLE groups (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL COLLATE NOCASE UNIQUE,
		description TEXT,
		created_at  INTEGER NOT NULL,
		updated_at  INTEGER NOT NULL
	)`,
	`CREATE TABLE users (
		id                 TEXT PRIMARY KEY,
		username           TEXT NOT NULL COLLATE NOCASE UNIQUE,
		display_name       TEXT,
		password_hash      TEXT NOT NULL,
		role               TEXT NOT NULL DEFAULT 'user',
		status             TEXT NOT NULL DEFAULT 'active',
		quota_tokens       INTEGER NOT NULL DEFAULT 0,
		reserved_tokens    INTEGER NOT NULL DEFAULT 0,
		auth_version       INTEGER NOT NULL DEFAULT 1,
		group_id           TEXT REFERENCES groups(id) ON DELETE SET NULL,
		remark             TEXT,
		created_at         INTEGER NOT NULL,
		updated_at         INTEGER NOT NULL,
		last_login_at      INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE access_keys (
		id                  TEXT PRIMARY KEY,
		key_hash            TEXT NOT NULL UNIQUE,
		key_prefix          TEXT NOT NULL,
		key_enc             BLOB,
		name                TEXT NOT NULL,
		enabled             INTEGER NOT NULL DEFAULT 1,
		quota_tokens        INTEGER NOT NULL DEFAULT 0,
		used_tokens         INTEGER NOT NULL DEFAULT 0,
		reserved_tokens     INTEGER NOT NULL DEFAULT 0,
		user_id             TEXT REFERENCES users(id) ON DELETE CASCADE,
		rpm_limit           INTEGER NOT NULL DEFAULT 0,
		tpm_limit           INTEGER NOT NULL DEFAULT 0,
		daily_request_limit INTEGER NOT NULL DEFAULT 0,
		daily_token_limit   INTEGER NOT NULL DEFAULT 0,
		allowed_models_json TEXT,
		expires_at          INTEGER NOT NULL DEFAULT 0,
		allowed_ips         TEXT,
		group_id            TEXT REFERENCES groups(id) ON DELETE SET NULL,
		created_at          INTEGER NOT NULL
	)`,
	`CREATE TABLE user_group_models (
		group_id     TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
		public_model TEXT NOT NULL,
		PRIMARY KEY (group_id, public_model)
	)`,
	`CREATE TABLE routes (
		id                TEXT PRIMARY KEY,
		public_name       TEXT NOT NULL UNIQUE,
		provider_id       TEXT NOT NULL REFERENCES providers(id) ON DELETE RESTRICT,
		upstream_model_id TEXT NOT NULL REFERENCES upstream_models(id) ON DELETE RESTRICT,
		enabled           INTEGER NOT NULL DEFAULT 1,
		failover_enabled  INTEGER NOT NULL DEFAULT 0,
		preferred_model_id TEXT REFERENCES upstream_models(id) ON DELETE SET NULL,
		created_at        INTEGER NOT NULL
	)`,
	`CREATE TABLE route_targets (
		id                TEXT PRIMARY KEY,
		route_id          TEXT NOT NULL REFERENCES routes(id) ON DELETE CASCADE,
		provider_id       TEXT NOT NULL REFERENCES providers(id) ON DELETE RESTRICT,
		upstream_model_id TEXT NOT NULL REFERENCES upstream_models(id) ON DELETE RESTRICT,
		position          INTEGER NOT NULL DEFAULT 0,
		enabled           INTEGER NOT NULL DEFAULT 1,
		created_at        INTEGER NOT NULL
	)`,
	`CREATE TABLE usage_records (
		id                TEXT PRIMARY KEY,
		ts                INTEGER NOT NULL,
		access_key_id     TEXT NOT NULL,
		user_id           TEXT,
		public_model      TEXT NOT NULL,
		provider_id       TEXT NOT NULL,
		provider_name     TEXT,
		upstream_model    TEXT NOT NULL,
		ingress_protocol  TEXT NOT NULL,
		upstream_protocol TEXT,
		stream            INTEGER NOT NULL,
		input_tokens      INTEGER NOT NULL DEFAULT 0,
		output_tokens     INTEGER NOT NULL DEFAULT 0,
		total_tokens      INTEGER NOT NULL DEFAULT 0,
		reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
		cached_tokens     INTEGER NOT NULL DEFAULT 0,
		cached_creation_tokens INTEGER NOT NULL DEFAULT 0,
		usage_state       TEXT NOT NULL,
		status            TEXT NOT NULL,
		http_status       INTEGER NOT NULL,
		error_code        TEXT,
		error_detail      TEXT,
		latency_ms        INTEGER NOT NULL,
		ttfb_ms           INTEGER NOT NULL DEFAULT 0,
		request_id        TEXT,
		request_ip        TEXT,
		-- effort 是**实际下发**给上游的思考档位（夹取之后），空串 = 没思考。
		-- 见 ensureCompatibleSchema 里的同名新增列说明。
		effort            TEXT,
		-- key_name 是落库当时的访问密钥名（历史事实）。密钥删掉后仍要能
		-- 显示「当时用的是哪把」，见 ensureCompatibleSchema 的同名列说明。
		key_name          TEXT,
		route_trace       TEXT
	)`,
	`CREATE TABLE user_usage_totals (
		user_id      TEXT PRIMARY KEY,
		total_tokens INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE usage_totals (
		id                 INTEGER PRIMARY KEY CHECK (id = 1),
		request_count      INTEGER NOT NULL DEFAULT 0,
		success_count      INTEGER NOT NULL DEFAULT 0,
		error_count        INTEGER NOT NULL DEFAULT 0,
		total_tokens       INTEGER NOT NULL DEFAULT 0,
		first_record_at    INTEGER NOT NULL DEFAULT 0,
		pruned_through_day TEXT NOT NULL DEFAULT ''
	)`,
	usageDailyRollupsDDL,
	`CREATE TABLE app_settings (
		key        TEXT PRIMARY KEY,
		value      TEXT NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE audit_log (
		id     INTEGER PRIMARY KEY AUTOINCREMENT,
		ts     INTEGER NOT NULL,
		actor  TEXT NOT NULL,
		remote TEXT NOT NULL,
		method TEXT NOT NULL,
		path   TEXT NOT NULL,
		status INTEGER NOT NULL,
		fields TEXT
	)`,
	`CREATE TABLE quota_reservation_leases (
		request_id    TEXT NOT NULL,
		scope         TEXT NOT NULL,
		target_id     TEXT NOT NULL,
		reserved      INTEGER NOT NULL,
		released      INTEGER NOT NULL DEFAULT 0,
		lease_until   INTEGER NOT NULL,
		last_error    TEXT,
		created_at    INTEGER NOT NULL,
		PRIMARY KEY (request_id, scope, target_id)
	)`,
	`CREATE INDEX idx_usage_ts ON usage_records(ts)`,
	`CREATE INDEX idx_usage_key_ts ON usage_records(access_key_id, ts)`,
	`CREATE INDEX idx_usage_model_ts ON usage_records(public_model, ts)`,
	`CREATE INDEX idx_usage_prov_ts ON usage_records(provider_id, ts)`,
	`CREATE INDEX idx_usage_user_ts ON usage_records(user_id, ts)`,
	`CREATE INDEX idx_access_keys_user ON access_keys(user_id)`,
	`CREATE INDEX idx_users_group ON users(group_id)`,
	`CREATE INDEX idx_provider_credentials_provider ON provider_credentials(provider_id)`,
	`CREATE INDEX idx_upstream_models_provider ON upstream_models(provider_id)`,
	`CREATE INDEX idx_routes_provider ON routes(provider_id)`,
	`CREATE INDEX idx_routes_model ON routes(upstream_model_id)`,
	`CREATE INDEX idx_route_targets_provider ON route_targets(provider_id)`,
	`CREATE INDEX idx_route_targets_model ON route_targets(upstream_model_id)`,
	`CREATE INDEX idx_access_keys_group ON access_keys(group_id)`,
	`CREATE INDEX idx_routes_preferred_model ON routes(preferred_model_id)`,
	`CREATE INDEX idx_providers_network ON providers(network_id)`,
	`CREATE INDEX idx_route_targets_route ON route_targets(route_id, position)`,
	`CREATE UNIQUE INDEX idx_route_targets_unique
		ON route_targets(route_id, provider_id, upstream_model_id)`,
	`CREATE INDEX idx_rollup_day ON usage_daily_rollups(day)`,
	// 归档支的过滤条件恒为「day 区间 + user_id/access_key_id 等值」
	// （usage_source.go:208-225）。复合索引让等值列做前缀、day 直接吃区间；
	// 单列 (user_id) 只能定位该用户的**全部历史归档行**，day 区间退化为
	// 残余过滤。理由与实测计划见 ensureCompatibleSchema 里的同名注释。
	`CREATE INDEX idx_rollup_user_day ON usage_daily_rollups(user_id, day)`,
	`CREATE INDEX idx_rollup_key_day ON usage_daily_rollups(access_key_id, day)`,
	`CREATE INDEX idx_audit_ts ON audit_log(ts)`,
	`CREATE INDEX idx_quota_lease_state ON quota_reservation_leases(released, lease_until)`,
	`INSERT INTO usage_totals (id) VALUES (1)`,

	`CREATE TRIGGER trg_update_used_tokens
	 AFTER INSERT ON usage_records
	 BEGIN
	   UPDATE access_keys SET used_tokens = used_tokens + NEW.total_tokens
	   WHERE id = NEW.access_key_id;
	 END`,
	`CREATE TRIGGER trg_update_user_usage_totals
	 AFTER INSERT ON usage_records
	 BEGIN
	   INSERT INTO user_usage_totals (user_id, total_tokens)
	     SELECT NEW.user_id, NEW.total_tokens WHERE NEW.user_id <> ''
	   ON CONFLICT(user_id) DO UPDATE SET
	     total_tokens = total_tokens + excluded.total_tokens;
	 END`,
	usageTotalsInsertTriggerDDL,
}
