package dataplane

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/ratelimit"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// quotaOpTimeout 是收尾写库的上限。
//
// 这些写入发生在请求已经（或即将）结束时，过去用 context.Background()
// 意味着 SQLite 写锁一旦卡住，handler goroutine 会无限期挂在收尾上：
// 连接、goroutine、已鉴权的上下文全都释放不掉。给一个明确上限后，
// 失败走既有的日志 + 租约重试路径（reservation_recovery 会在下一轮回收），
// 而不是把整个进程的请求槽位慢慢耗光。
const quotaOpTimeout = 5 * time.Second

// withQuotaTimeout 为一次收尾写库套上统一上限。
func withQuotaTimeout(fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), quotaOpTimeout)
	defer cancel()
	return fn(ctx)
}

// RateCommit 把一次请求的两种预占（TPM 窗口 + 终身配额）在请求终结时收尾。
// nil 接收者安全：TPM 未启用（额度 0）时调用方可以放一个 nil ——
// 现在主路径在 TPMLimit==0 时干脆不建这个结构，Commit 就是纯 no-op。
type RateCommit struct {
	limiter  *ratelimit.Limiter
	keyID    string
	limit    int // 预占时的 tpmLimit；0 = 未启用，CommitTPM 据此直接返回
	reserved int64

	// store 用于**终身配额**的预占退回；为 nil 时跳过（不限额或测试）。
	store  *store.Store
	logger *slog.Logger
	// quotaReserved 是本次请求预占的 token 数（0 = 未预占，或已释放）。
	quotaReserved int64
	// userQuotaReserved 是本次请求在**用户级**配额上预占的 token 数
	// （0 = 未预占，或已释放）。
	//
	// 与 quotaReserved 分列而不是合并成一个计数：两级配额的判定口径不同
	// （key 级是 access_keys.quota_tokens，用户级是 users.quota_tokens），
	// 且**可能只命中一级** —— 只配了用户额度的用户，key 级预占恒为 0。
	// 合并成一个数会在「用户配了额度、key 没配」时把用户级预占错记成
	// key 级，退预占时去动一张不该动的表，或反之。
	userQuotaReserved int64
	// userID 是 userQuotaReserved 的归属用户；退预占时必须用它定位行。
	userID string
	// requestID owns the durable reservation lease. Without it we retain the
	// legacy best-effort release, but production request paths always set it.
	requestID string
	// daily 是本次请求在**当天**计数上占下的份额（请求数 + token 预占）。
	// nil 表示没走每日额度（未配置上限，或还没到准入那一步）。
	//
	// 它与 TPM 预占的口径刻意保持一致：usage 缺失时保留估算值（不清零），
	// 否则「上游不报用量」就成了绕过每日 token 上限的通道。
	daily        *store.DailyQuotaReservation
	dailyStarted bool
}

// Commit 用量已知时的**全量**收尾：TPM 按真实用量校正 + 退配额预占。
//
// 正常路径一律走这里，别为单一预占另起入口 —— 两种预占共用同一个 est 与
// 同一个收尾，分头调用时容易只改一处而漏掉另一处，且配额那条漏掉是
// **终身**偏差，不像 TPM 窗口会自愈。唯一允许绕开 Commit 的路径是
// usage missing（见 ReleaseQuota 的说明）。
func (rc *RateCommit) Commit(actual int64) {
	if rc == nil {
		return
	}
	rc.limiter.CommitTPM(rc.keyID, rc.limit, rc.reserved, actual)
	rc.settleDaily(actual)
	rc.ReleaseQuota()
}

// SettleDailyQuota 把当天的 token 预占校正为真实用量。
//
// 只清指针不删计数：请求数在准入时已经记下，任何终结路径都不再回滚它
// ——一次调用就是一次，无论成功失败。
func (rc *RateCommit) settleDaily(actual int64) {
	if rc == nil || rc.daily == nil {
		return
	}
	d := *rc.daily
	rc.daily = nil
	if rc.store == nil {
		return
	}
	if err := withQuotaTimeout(func(ctx context.Context) error {
		return rc.store.SettleDailyQuota(ctx, rc.keyID, d, actual)
	}); err != nil {
		if rc.logger != nil {
			rc.logger.Warn("settle daily quota failed",
				"key_id", rc.keyID, "actual_tokens", actual, "error", err)
		}
	}
}

// ReleaseQuota 只退终身配额的预占，**不碰 TPM 窗口**。
//
// 独立成方法是因为有一条真实路径必须拆开收尾：上游没报 usage
// （usage_state="missing"）时，TPM 预占要**故意保留**——Commit(0) 会全额退还
// 预占，等于不报用量的上游完全绕过 TPM；保留估算值让限速继续约束这类流量，
// 估算值随窗口翻转自然清零。但配额预占必须退掉：它是终身累计，预占按
// max_tokens 全额计，不退就等于每次 missing 请求永久吃掉数万 token 额度
// （2026-10-07 修复的 P1-3 —— 修复前 missing 时整个 Commit 被跳过）。
func (rc *RateCommit) ReleaseQuota() {
	if rc == nil || rc.store == nil {
		return
	}
	// 没有任何终身配额预占时直接返回。
	//
	// requestID 在**配了 TPM/每日额度**时也会被设置（见 handle 的
	// NewRateCommit 之后 SetRequestID），而租约只在 quotaReserved>0 时
	// 才写（syncLease）。若不先判这一下，只配 TPM 的部署会为每个请求
	// 开一个必然 0 行的写事务（BEGIN + SELECT + 回滚），写池单连接上
	// 这是纯排队成本。
	if rc.quotaReserved == 0 && rc.userQuotaReserved == 0 {
		return
	}
	if rc.requestID != "" {
		if err := withQuotaTimeout(func(ctx context.Context) error {
			return rc.store.ReleaseOwnedQuotaReservations(ctx, rc.requestID)
		}); err != nil {
			if errors.Is(err, store.ErrNoOwnedQuotaReservations) {
				rc.releaseWithoutLease()
				return
			}
			if rc.logger != nil {
				rc.logger.Warn("release owned quota reservations failed; lease retained for retry",
					"request_id", rc.requestID, "error", err)
			}
			return
		}
		rc.quotaReserved = 0
		rc.userQuotaReserved = 0
		return
	}
	// 两级预占各自「先取后清零」，让释放天然幂等：任何路径重复收尾（或未来
	// 重构引入第二次调用）时第二次是空操作，不会把别的请求刚立起来的预占退掉。
	if rc.quotaReserved > 0 {
		reserved := rc.quotaReserved
		if err := withQuotaTimeout(func(ctx context.Context) error {
			return rc.store.ReleaseQuota(ctx, rc.keyID, reserved)
		}); err != nil {
			if rc.logger != nil {
				rc.logger.Warn("release quota reservation failed",
					"key_id", rc.keyID, "reserved", reserved, "error", err)
			}
		} else {
			rc.quotaReserved = 0
		}
	}
	if rc.userQuotaReserved > 0 {
		reserved := rc.userQuotaReserved
		if err := withQuotaTimeout(func(ctx context.Context) error {
			return rc.store.ReleaseUserQuota(ctx, rc.userID, reserved)
		}); err != nil {
			if rc.logger != nil {
				rc.logger.Warn("release user quota reservation failed",
					"user_id", rc.userID, "reserved", reserved, "error", err)
			}
		} else {
			rc.userQuotaReserved = 0
		}
	}
}

// releaseWithoutLease is the recovery path for a reservation whose lease
// insert was lost. It is deliberately checked: a failed write leaves the
// in-memory reservation intact so a later finalizer retry can finish it.
func (rc *RateCommit) releaseWithoutLease() {
	if rc.quotaReserved > 0 {
		reserved := rc.quotaReserved
		if err := withQuotaTimeout(func(ctx context.Context) error {
			return rc.store.ReleaseQuota(ctx, rc.keyID, reserved)
		}); err != nil {
			if rc.logger != nil {
				rc.logger.Warn("fallback quota release failed; retaining reservation",
					"key_id", rc.keyID, "reserved", reserved, "error", err)
			}
		} else {
			rc.quotaReserved = 0
		}
	}
	if rc.userQuotaReserved > 0 {
		reserved := rc.userQuotaReserved
		if err := withQuotaTimeout(func(ctx context.Context) error {
			return rc.store.ReleaseUserQuota(ctx, rc.userID, reserved)
		}); err != nil {
			if rc.logger != nil {
				rc.logger.Warn("fallback user quota release failed; retaining reservation",
					"user_id", rc.userID, "reserved", reserved, "error", err)
			}
		} else {
			rc.userQuotaReserved = 0
		}
	}
}

// NewRateCommit creates a request-level reservation finalizer.
func NewRateCommit(limiter *ratelimit.Limiter, keyID string, limit int, reserved int64, store *store.Store, logger *slog.Logger) *RateCommit {
	return &RateCommit{
		limiter: limiter, keyID: keyID, limit: limit, reserved: reserved,
		store: store, logger: logger,
	}
}

// setTPMReserved records a TPM reservation made after quota admission. It is
// intentionally separate from the constructor because quota checks and quota
// rejection ordering can both precede the TPM reservation.
func (rc *RateCommit) setTPMReserved(reserved int64) {
	if rc != nil {
		rc.reserved = reserved
	}
}

// SetRequestID enables durable, complete-set quota reservation ownership.
func (rc *RateCommit) SetRequestID(requestID string) {
	if rc != nil {
		rc.requestID = requestID
	}
}

// SetKeyQuotaReserved records the key-level lifetime quota reservation.
func (rc *RateCommit) SetKeyQuotaReserved(reserved int64) {
	if rc != nil {
		rc.quotaReserved = reserved
		rc.syncLease()
	}
}

// SetUserQuotaReserved records the user-level lifetime quota reservation.
func (rc *RateCommit) SetUserQuotaReserved(userID string, reserved int64) {
	if rc != nil {
		rc.userID = userID
		rc.userQuotaReserved = reserved
		rc.syncLease()
	}
}

// SetDailyReservation records the current day's request/token reservation.
func (rc *RateCommit) SetDailyReservation(res store.DailyQuotaReservation) {
	if rc != nil {
		if res.Day == "" {
			return
		}
		rc.daily = &res
	}
}

func (rc *RateCommit) StartDaily(ctx context.Context) error {
	if rc == nil || rc.daily == nil || rc.dailyStarted {
		return nil
	}
	if err := rc.store.StartDailyQuota(ctx, rc.keyID, *rc.daily); err != nil {
		return err
	}
	rc.dailyStarted = true
	return nil
}

// ReleaseDaily closes a reservation without known usage. The store retains the
// estimate when the upstream attempt already started.
func (rc *RateCommit) ReleaseDaily() {
	if rc == nil || rc.daily == nil {
		return
	}
	d := *rc.daily
	rc.daily = nil
	if rc.store == nil {
		return
	}
	if err := withQuotaTimeout(func(ctx context.Context) error {
		return rc.store.ReleaseDailyQuota(ctx, rc.keyID, d)
	}); err != nil {
		if rc.logger != nil {
			rc.logger.Warn("release daily quota failed",
				"key_id", rc.keyID, "error", err)
		}
	}
}

func (rc *RateCommit) syncLease() {
	if rc == nil || rc.store == nil || rc.requestID == "" {
		return
	}
	if err := withQuotaTimeout(func(ctx context.Context) error {
		return rc.store.RecordQuotaReservationLease(ctx,
			rc.requestID, rc.keyID, rc.userID, rc.quotaReserved, rc.userQuotaReserved)
	}); err != nil {
		if rc.logger != nil {
			rc.logger.Warn("record quota reservation lease failed",
				"request_id", rc.requestID, "error", err)
		}
	}
}
