package usage

// Package usage owns asynchronous usage persistence.
// It deliberately knows nothing about HTTP, routing, or the runtime snapshot.

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// BatchInsertFunc is the batch persistence hook. Production uses the store's
// implementation; tests can inject transient failures.
type BatchInsertFunc func(context.Context, []*store.UsageRecord) error

// Config contains the recorder's explicit dependencies.
type Config struct {
	DB          *store.Store
	Logger      *slog.Logger
	BatchInsert BatchInsertFunc

	// EnqueueWait 覆盖「队列满时等空位」的时间窗，0 = usageEnqueueWait。
	// 仅测试设置：生产用默认值，测试要在一个可控的短窗口里验证
	// 「等不到才同步写」这条分支。
	EnqueueWait time.Duration
}

// New starts the usage recorder workers.
func New(cfg Config) *Recorder {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	wait := cfg.EnqueueWait
	if wait <= 0 {
		wait = usageEnqueueWait
	}
	u := &Recorder{
		db:          cfg.DB,
		logger:      logger,
		queue:       make(chan persistJob, usageQueueSize),
		stop:        make(chan struct{}),
		batchInsert: cfg.BatchInsert,
		enqueueWait: wait,
		space:       make(chan struct{}, 1),
		done:        make(chan struct{}),
	}
	for i := 0; i < usageWorkers; i++ {
		u.wg.Add(1)
		go u.worker()
	}
	go func() {
		u.wg.Wait()
		close(u.done)
	}()
	return u
}

// Recorder 负责把用量记录异步落库，并在关停时等它们写完。
//
// 异步是必须的 —— 不能让客户端为了等一次 SQLite 写多耗一个来回；但纯粹的
// fire-and-forget 有真实代价：srv.Shutdown 只等 handler 返回、不等这些 goroutine，
// 进程退出时尾部若干条 usage 会凭空消失（表现是配额与统计对不上账）。
//
// 用固定数量的 worker + 有界队列取代「每条记录一个 goroutine」：
//   - 高并发下不再无限堆积 goroutine（配合 SetMaxOpenConns(1)，无界 goroutine
//     只会全部阻塞在 DB 锁上排队，白白吃内存）；
//   - 队列满时**先限时等空位**（背压），等不到才同步写兜底 —— 不是一满就同步写，
//     那会让请求线程抢走 worker 的写连接，形成「worker 饿死 → 队列更满」的正反馈。
type Recorder struct {
	db     *store.Store
	logger *slog.Logger
	queue  chan persistJob
	wg     sync.WaitGroup

	// stop 让「关停超时后仍在重试」的 worker 立刻退出（2026-10-21 修 *X0）。
	// 原来 worker 的重试退避是裸 time.Sleep，wait 超时返回后它仍会在后台
	// 无限重试；main 返回时 db.Close() 与它并发，日志被 "database is closed"
	// 刷屏，而且进程随时可能退出、手上那批记录既没落库也没留下可对账的痕迹。
	// stop 只打断**退避等待**，不打断正在进行的 flush —— 那一次写可能本来能成功。
	stop     chan struct{}
	stopOnce sync.Once

	// mu 保护 closed，且**把「发送」纳入临界区**（2026-10-10 修复的 P1）。
	//
	// 为什么需要它：`record` 里的 `select { case ch <- rec: default: }`
	// 对**已关闭**的 channel 并不安全 —— 向关闭的 channel 发送是运行时
	// panic，而不是「default 分支」那种「暂时不可写」。只写 `default` 挡不住。
	//
	// 触发顺序：Shutdown 的 10s 预算到期后它只是**返回错误**，并不会杀掉
	// 仍在跑的 handler（http.Server.Shutdown 到点即返回）；紧接着 wait 关闭
	// 队列；此时那条还活着的流收尾调用 record → send on closed channel →
	// panic。流请求的存活时间本来就可能超过 10s（WriteTimeout 为 0，
	// 生命周期只看 TTFT/空闲看门狗），所以这是正常时序，不是边角。
	//
	// 用锁把「判 closed + 发送」变成原子操作：要么在关闭前成功入队，
	// 要么看见 closed 后走同步写，**永远不会 panic**。
	mu     sync.Mutex
	closed bool

	// enqueueWait 是队列满时等空位的上限，见 usageEnqueueWait / Config.EnqueueWait。
	enqueueWait time.Duration

	// space 是「队列刚空出一格」的信号（容量 1，非阻塞发送）。
	//
	// 为什么不用「持锁阻塞发送」：worker 落库成功后会调 clearFlushFailed，
	// 它也要 mu。生产者若持锁等满整个等待窗口，worker 就被挡在锁上、
	// 永远排不空队列 —— 等待必然超时、必然走同步写，等于没修。
	// 改成「短暂持锁尝试 + 等信号」，锁从不跨越等待。
	space chan struct{}

	// syncFallbacks 累计「整段等待窗口都没等到空位、只能同步写」的次数。
	//
	// 恒为 0 = 从未走到兜底；持续增长 = worker 停摆（DB 长时间不可写）。
	// 之所以要计数而不是只打日志：这条分支一旦常态出现，吞吐会掉一个量级，
	// 而它在指标上只表现为「QPS 变低」，没有计数器就无从归因。
	syncFallbacks atomic.Int64

	// flushFailed 记录「上一次整批落库失败」，供 worker 决定要不要回灌
	//（2026-10-12 修 P1-1）。
	//
	// 为什么需要这个标志：flush 失败后要把整批保留下来重试，而不能
	// 非阻塞地插回有界队列（usageQueueSize，当前 8192）—— 队列满时插回会静默
	// 丢弃，那正是本次要修的缺陷本身。所以这批留在 worker 手里，
	// flushFailed 就是「手上还攥着一批待重试」的标记，让关停流程能识别出来。
	flushFailed bool

	// batchInsert 是批量落库的注入点（2026-10-12 修 P1-1 的配套）。
	//
	// 为什么需要：flush 的核心分支是「失败 → 重试 → 降级逐条 → 回灌」，
	// 而失败的唯一来源是 DB。真实 SQLite 无法在测试里稳定制造 SQLITE_BUSY
	// （它依赖真实的锁竞争时序），于是这条分支在没有注入点时**永远测不到** ——
	// 而它恰恰是整个修复的核心。
	//
	// nil = 用默认实现（db.CreateUsageRecordsBatched）。仅测试设置。
	// 单条路径不走这里：降级逐条调用 db.CreateUsageRecord，
	// 测试要构造「批量失败但单条成功」的场景正是靠这个不对称。
	batchInsert func(ctx context.Context, recs []*store.UsageRecord) error

	// done 在全部 worker 退出后关闭，仅供生命周期测试观察。
	done chan struct{}
}

// persistJob 是一条待落库的用量记录，外加一个「落库尝试结束后」的回调。
//
// 回调是配额一致性的关键（2026-10-22 修 A8-P1-1 / 汇总 M0）：
//
//	ReserveQuota 预占 est
//	  → 请求结束
//	  → [旧] ReleaseQuota 立刻退回预占
//	  → [旧] usage 异步落库（触发器这时才把 actual 加进 used）
//
// 两步之间有一个窗口：此时该请求既不在 reserved 也不在 used 里，并发的
// 下一个请求能多占一份额度。窗口很短（队列到落库通常几毫秒），但它是
// **可重复触发**的，高并发下会稳定超发。
//
// 现在把「退预占」挂到落库成功（或最终失败）之后：usage 行已经可见，
// used 已含本次用量，再退预占就不存在空档。落库彻底失败时也必须执行
// 回调 —— 否则预占会永久冻结（那比少算一次更糟）。
type persistJob struct {
	rec  *store.UsageRecord
	done func()
}

// finish 执行回调；nil 安全。
func (j persistJob) finish() {
	if j.done != nil {
		j.done()
	}
}

const (
	// usageQueueSize 是有界队列容量。满了以后先按 usageEnqueueWait 限时等待，
	// 等不到空位才退化为同步写。
	//
	// 2026-11 从 1024 提到 8192：实测（并发扩展压测，n=1500/档）
	//   1024  → 200 并发 QPS 3,514，P99 303ms
	//   8192  → 200 并发 QPS 13,227，P99 53ms
	//   32768 → 与 8192 持平（噪声内），再大没有收益。
	// 机理见 RecordWithCallback 的慢路径注释：容量本身不是瓶颈，队列一满
	// 就退化成「请求线程抢唯一写连接」才是。容量只是把这件事的概率压低。
	//
	// 内存代价：一条 persistJob 约几百字节，8192 条约 3~5MB。
	usageQueueSize = 8192

	// usageEnqueueWait 是队列满时请求线程**等空位**的上限（背压窗口）。
	//
	// 取值依据：批量 50 行约 2ms 落一批，8192 条最坏约 300ms 排空；
	// 1s 足够覆盖「瞬时突发 + 一次 checkpoint 抖动」，又不会让客户端
	// 为了等记账而挂太久。超过它说明 worker 真的停摆了（DB 长时间不可写），
	// 那时只能同步写兜底 —— 记账不能丢，但会在日志里留痕。
	usageEnqueueWait = time.Second
	// usageWorkers 是并发落库的 worker 数。SQLite 单写锁下并发写没有收益，
	// 1 个 worker 足够，队列本身负责吸收突发。
	usageWorkers = 1

	// usageBatchSize 是一批最多攒多少条 usage 记录（2026-11 P1 性能修复）。
	//
	// 取 50 是**实测**出来的（batch 探针，
	// 同机同方法）：每行耗时随批大小的曲线是
	//   bs=1 → 305µs   bs=10 → 77µs   bs=50 → 39µs   bs=200 → 45µs
	// 收益在 50 附近饱和，再往上反而略升（大 VALUES 文本变大，
	// 解析与 B-tree 插入都更贵）。
	//
	// 上限的意义不只是吞吐，还有**延迟上界**：一批攒到 50 才发，
	// 最坏情况下每条记录要等 49 个同伴都到齐才落库。高负载下 50 条
	// 形成只需要几十微秒（实测 39µs/行 × 50），可以忽略；
	// 而**低负载下队列根本攒不满**，靠 `default` 分支立刻发出，
	// 所以延迟不受批大小影响 —— 这是选「非阻塞攒批」而非「定时批量」的原因。
	usageBatchSize = 50

	// usageFlushMaxAttempts 是一批落库的**整批重试**次数（2026-10-12 修 P1-1）。
	//
	// 重试针对的是**瞬时**故障：SQLITE_BUSY（写池被剪枝/管理写短暂占住）、
	// 磁盘瞬时抖动。这类错误重试一两次就能过。持久性故障（磁盘满、库损坏）
	// 重试多少次都没用 —— 所以次数刻意给得很小，真正兜底的是整批失败后
	// 的**降级逐条**（见 flush）：把爆炸半径从「整批 50 条」缩到「单条」。
	//
	// 退避用固定 20ms，不搞指数：SQLite 的 busy_timeout 已经是 5s，
	// 走到返回错误说明那次等待已经用尽，再多等意义不大，快点降级更重要。
	usageFlushMaxAttempts = 3
	// usageFlushRetryDelay 是整批重试之间的间隔。
	usageFlushRetryDelay = 20 * time.Millisecond
)

// Exported lifecycle/behavior constants for callers that need to describe or
// test the recorder without reaching into package internals.
const (
	StatusOK  = store.UsageStatusOK
	QueueSize = usageQueueSize
)

// usageFlushTimeout 是单次批量落库的上限。
//
// 落库是异步的、与请求无关，所以不能用请求的 ctx（客户端断开不该取消
// 记账）；但也不能用裸 Background —— 写连接被 prune/reservation 回收等
// 长事务占住时，worker 会永久挂在一次 INSERT 上，队列只进不出，所有
// 后续请求退化到同步写。10s 对一个 50 行的批量事务足够宽松，超时后走
// 既有的「保留批次 → 退避重试 → 降级逐条」路径。
const usageFlushTimeout = 10 * time.Second

// flushBatch 用统一的超时预算执行一次落库。
func (u *Recorder) flushBatch(batch []persistJob) bool {
	ctx, cancel := context.WithTimeout(context.Background(), usageFlushTimeout)
	defer cancel()
	return u.flush(ctx, batch)
}

// worker 消费队列并落库，直到队列关闭。
//
// # 批量落库（2026-10-11，P1 性能修复）
//
// 原来是 `for rec := range u.queue` 一次一条，每条一个**独立事务**。
// 实测单条落库 **296µs/行**；把 N 行并进一个事务后，批大小 50 时只需
// **39µs/行（7.6×）**。差的是每次独立事务的固定开销（commit）。
//
// 写池是单连接（SetMaxOpenConns(1)），于是每个成功请求都要付一次那个
// 固定开销 —— 这就是「吞吐被落库钉死」那个 P1 的直接成因：
// 吞吐被钉在落库速率上（实测仅 INSERT 时 3693 req/s）。
//
// 现在改成：**攒够一批（或队列已排空）就一个事务写入**。
//
// # 改后的事务边界
//
// 一批 N 条 = **一个事务**（一条 N 行多值 INSERT）。
// 失败时**整批回滚**，worker 据此整批重试或降级逐条。
func (u *Recorder) worker() {
	defer u.wg.Done()

	// batch 是复用缓冲区：高负载下每秒数千批，每批都 make 一次会直接
	// 变成 GC 压力（而 GC 压力正是我们想减掉的东西）。
	batch := make([]persistJob, 0, usageBatchSize)

	// stillPending 是**上一轮落库失败、留待重试**的记录（2026-10-12 修 P1-1）。
	//
	// 为什么留在 worker 手里而不是插回队列：队列是有界的（usageQueueSize，当前 8192）
	// 且此刻可能已满，非阻塞插回会在 `default` 分支静默丢弃 —— 那正是本次
	// 要修的缺陷本身。留在手上则保证「不丢」，代价是这批重试期间不再取新记录，
	// 让入队端自然背压（record 里的 select 会走 default 同步写）。
	//
	// 顺序：上一批重试成功后才继续取新记录，保证「先失败的先落库」。
	var stillPending []persistJob

	for {
		// 上一轮失败的记录优先重试（仍在 stillPending 里）。
		if len(stillPending) > 0 {
			batch = append(batch[:0], stillPending...)
			stillPending = stillPending[:0]
			if u.flushBatch(batch) {
				// 全部落库成功，继续取新记录。
			} else {
				// 又失败：留到下一轮，且**不再从队列取新记录**，
				// 免得失败批越攒越多、最终占满整个队列。
				//
				// *X0 配套修复：这一分支原来只 markFlushFailed 就 continue，
				// 而上面已经把 stillPending 清空、记录只在 batch 里；下一轮
				// 开头用空的 stillPending 覆盖 batch，整批就静默丢了。
				// 队列关闭后 worker 还会直接走「无待处理记录」的退出路径。
				// 必须在 continue 前把整批放回 stillPending。
				stillPending = append(stillPending[:0], batch...)
				u.markFlushFailed()
				if !u.retryPause(usageFlushRetryDelay) {
					u.logPendingAbandoned(stillPending)
					return
				}
				continue
			}
		}

		// 取第一条：**阻塞**读。关闭时 channel 被 close，这里返回 !ok，
		// 冲掉手上这批再退出（关停 drain 的全部意义就是别弄丢已发生的调用）。
		job, ok := <-u.queue
		if !ok {
			// 队列已关。仍要冲掉手上的 stillPending —— 那批已经出队过，
			// 留在这里就真的丢了（关停 drain 的意义正在于此）。
			if len(stillPending) > 0 {
				batch = append(batch[:0], stillPending...)
				stillPending = stillPending[:0]
				u.flushBatch(batch)
			}
			return
		}
		batch = append(batch, job)
		// 刚取走一条 = 队列空出一格，唤醒一个正在等空位的生产者。
		u.signalSpace()

		// 尽力多攒：把**当前已就绪**的记录挪进这批。
		//
		// 用 `default` 而不是阻塞读：阻塞会把「攒批」变成「每个请求等一批」，
		// 尾延迟会变成 N×批间隔，低负载时尤其难看。这里要的是
		// 「能攒就攒，攒不到就立刻发」—— 低负载时批自然很小（退化成单条），
		// 而低负载本来就不需要吞吐优化，**低延迟更重要**。
	drain:
		for len(batch) < usageBatchSize {
			select {
			case next, ok2 := <-u.queue:
				if !ok2 {
					break drain
				}
				batch = append(batch, next)
				u.signalSpace()
			default:
				break drain
			}
		}

		if u.flushBatch(batch) {
			u.clearFlushFailed()
		} else {
			// 整批（含降级逐条）仍有失败 → 把整批留作下一轮重试。
			// 已成功的部分下次会被幂等键挡掉，不会重复计费。
			stillPending = append(stillPending[:0], batch...)
			u.markFlushFailed()
			if !u.retryPause(usageFlushRetryDelay) {
				u.logPendingAbandoned(stillPending)
				return
			}
		}
		batch = batch[:0]
	}
}

// retryPause 等待一段退避时间；stop 关闭时立刻返回 false。
// 返回 false 表示关停已经放弃 drain，调用方应记录未落库记录后退出。
func (u *Recorder) retryPause(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-u.stop:
		return false
	}
}

// abort 让仍在重试退避中的 worker 退出。仅由关停流程在 drain 超时后调用。
// 幂等：多次调用只关一次 channel。
func (u *Recorder) Abort() {
	u.stopOnce.Do(func() { close(u.stop) })
}

// Done 在全部 worker 退出后关闭。
func (u *Recorder) Done() <-chan struct{} { return u.done }

// Store returns the store used by the recorder.
func (u *Recorder) Store() *store.Store { return u.db }

// Logger returns the recorder's structured logger.
func (u *Recorder) Logger() *slog.Logger { return u.logger }

// logPendingAbandoned 把放弃 drain 时仍留在 worker 手里的记录打成一条
// 可对账的 ERROR。逐条 "usage record lost" 只在单条写失败时出现；
// 关停超时可能发生在整批重试阶段，那些记录还没有逐条尝试过，若不在这里
// 汇总，日志里就只剩下一句「records were lost」，无法知道丢了哪几次调用。
func (u *Recorder) logPendingAbandoned(jobs []persistJob) {
	const maxSample = 10
	sample := make([]string, 0, maxSample)
	count := 0
	finish := func(job persistJob) {
		count++
		if len(sample) < maxSample {
			sample = append(sample, job.rec.RequestID)
		}
		// 关停已放弃：这些记录不会再有落库机会，配额预占必须释放，
		// 否则进程若继续存活（或下次启动读到同一库）会永久冻结额度。
		job.finish()
	}
	for _, job := range jobs {
		finish(job)
	}
	// CloseQueue runs before Abort. Jobs still buffered in the closed channel
	// are already admitted; abandoning the worker must not silently skip
	// their quota callbacks. The worker is the sole consumer, so draining
	// here cannot race with another worker.
	if !u.Accepting() {
		for job := range u.queue {
			finish(job)
		}
	}
	if count == 0 {
		return
	}
	u.logger.Error("usage recorder aborted with unpersisted records",
		"count", count, "request_id_sample", sample,
		"hint", "persistent write failure or shutdown deadline; reconcile these request_ids manually")
}

// flush 把一批记录落库，然后**逐条**扣费。
//
// 落库是批量的（省提交开销），扣费保持逐条（幂等键逐条不同，聚合风险高
// —— 见 worker 的注释）。
//
// # 失败语义（2026-10-12 修 P1-1）
//
// 原实现遇错只打一条 ERROR 就 `return` —— 记录**已从队列出队**，不重试、
// 不落补偿队列，整批最多 50 条用量与扣费静默丢失。后果：这些请求既不入报表、
// 不计配额、也不扣余额，**用户实际消耗了上游 token 却完全免单**，
// 且配额被永久放宽。触发只需一次写池故障（SQLITE_BUSY / 磁盘抖动），
// **不需要攻击者**。
//
// 现在分两级处置：
//
//  1. **整批重试**（usageFlushMaxAttempts 次，固定退避）——针对瞬时故障；
//  2. 仍失败则**降级逐条**，把爆炸半径从「整批 50 条」缩到「单条」。
//
// 逐条仍失败的那条才真正丢弃，且此时打的是带 request_id 的 ERROR，
// 至少能在日志里追查到具体是哪次调用漏了账（原来只有一条不含 ID 的批级日志，
// 事后根本无从对账）。
//
// 为什么不干脆永久回灌重试：持久性故障（磁盘满、库损坏）下无限重试会让
// 队列只进不出、最终把 1024 的容量占满，反而堵死后续所有记录的入队 ——
// 那是把「丢一批」换成「全丢」。降级逐条 + 单条计数告警是更稳的取舍。
//
// 返回值报告「是否全部落库成功」，供 worker 决定要不要把这批插回队头。
func (u *Recorder) flush(ctx context.Context, batch []persistJob) bool {
	if len(batch) == 0 {
		return true
	}

	recs := make([]*store.UsageRecord, len(batch))
	for i := range batch {
		recs[i] = batch[i].rec
	}

	// 批量写入走注入点（测试可替换；生产为 nil 时用默认实现）。
	insert := u.batchInsert
	if insert == nil {
		insert = u.db.CreateUsageRecordsBatched
	}

	err := insert(ctx, recs)
	for attempt := 1; err != nil && attempt < usageFlushMaxAttempts; attempt++ {
		u.logger.Warn("usage batch flush failed, retrying",
			"error", err, "attempt", attempt, "max", usageFlushMaxAttempts,
			"count", len(batch), "key_id", recs[0].AccessKeyID)
		select {
		case <-ctx.Done():
			// 关停路径上不该再等退避：直接走降级，把能落的落掉。
			attempt = usageFlushMaxAttempts
		case <-time.After(usageFlushRetryDelay):
		}
		err = insert(ctx, recs)
	}

	if err != nil {
		// 整批仍失败 → 降级逐条。写池是单连接，逐条本就是批量之前的老路径，
		// 正确性早已被验证；这里只是把它当作**降级手段**而非常规路径。
		u.logger.Error("usage batch flush failed after retries, degrading to per-record",
			"error", err, "count", len(batch))
		return u.flushOneByOne(ctx, batch)
	}

	// 落库已提交（触发器已把用量累加进 used_tokens），现在退配额预占才是
	// 原子的。回调幂等，降级重试重复命中同一条记录也不会重复释放。
	for _, job := range batch {
		job.finish()
	}
	return true
}

// flushOneByOne 逐条落库，作为整批失败后的降级路径（2026-10-12 修 P1-1）。
//
// 逐条各自独立事务，所以「一条失败」只影响那一条，不再连坐整批 ——
// 这正是降级要买的保险。
//
// 返回值报告**是否全部成功**：有任何一条失败就返回 false，worker 据此
// 把整批插回队头重试（宁可多试一遍，也不要让失败的那条无声消失）。
//
// **重试必须能认出「这条已经写过了」**。usage_records 的幂等键是记录主键
// id（同一个 *UsageRecord 指针重试时 id 不变），而 request_id 上并没有唯一
// 约束 —— 旧注释写反了。认不出主键冲突时，一次「批量失败 → 逐条降级 →
// 部分成功」的路径会变成永久活锁：批量重试因已存在的行整体回滚，
// 逐条重试又把这些行继续判为失败，那批记录再也冲不出去，
// worker 停在 stillPending 分支不再消费队列，之后每条用量都退化到
// 请求路径上的同步写并大概率丢失（配额不涨、余额不扣）。
func (u *Recorder) flushOneByOne(ctx context.Context, batch []persistJob) bool {
	allOK := true
	for _, job := range batch {
		rec := job.rec
		err := u.db.CreateUsageRecord(ctx, rec)
		if err != nil {
			if !store.IsUniqueViolation(err) {
				allOK = false
				// 带 request_id —— 原来的批级日志不含它，事后无从对账。
				u.logger.Error("usage record lost (per-record write also failed)",
					"error", err, "request_id", rec.RequestID,
					"key_id", rec.AccessKeyID, "user_id", rec.UserID)
				// 不执行 job.finish()：这条还会被 worker 放回 stillPending
				// 重试，配额预占必须继续持有到它真正落库（或关停放弃）。
				continue
			}
			// 主键冲突：这条**可能**已经落库了。
			u.logger.Warn("usage record already existed",
				"request_id", rec.RequestID, "key_id", rec.AccessKeyID)
		}
		// 行已存在（新建成功或主键冲突）→ used 已含本次用量，退预占安全。
		job.finish()
	}
	return allOK
}

// record 排队一条异步落库，立即返回。
//
// 队列满时退化为同步写：宁可让当前请求多等一次 SQLite 写，也不丢用量记录。
// 同步写失败同样记日志，与异步路径口径一致。
//
// 落库在两条路径上**都必须发生**，所以同步回退里那行 CreateUsageRecord 与
// worker 里完全一致。漏掉的后果是「队列一满，从此之后所有请求的用量都不落库」
// —— 一个只在高压时才出现、且不会有任何报错的漏记，正是 CreateUsageRecord
// 注释里说的「把'别忘了写'变成可以各自忘记的地方」。这里刻意不抽公共函数：
// 两条路径的收尾已经足够短，抽出去反而让「它们是同一件事」这件事看不出来。
func (u *Recorder) Record(rec *store.UsageRecord) {
	u.RecordWithCallback(rec, nil)
}

// RecordWithCallback 排队一条异步落库，并在**落库尝试结束后**执行 done。
//
// 配额预占的释放必须走这个入口（见 persistJob 的注释）：回调执行时
// usage 行要么已经可见（used 已含本次用量），要么已经彻底放弃（释放
// 比永久冻结安全）。done 由本方法包一次 sync.Once，降级重试重复命中
// 同一条记录也不会重复释放。
// RecordWithCallback 把一条记录交给异步落库，落库尝试结束后调用 done。
//
// # 队列满时为什么是「等」而不是「立刻同步写」
//
// 旧实现在队列满时立刻在**请求线程**上做单行事务。那一步要独占写池唯一连接
// 约 283µs，而批量 worker 也在等同一条连接 —— 请求线程一多，worker 抢不到
// 连接，它手上那批就发不出去，队列永远排不空，于是更多请求走同步写。
// 这是正反馈：实测 200 并发下吞吐从 13k 掉到 3.5k，而且**掉下去就回不来**
// （同一档并发下先跑到高速率，队列一满就锁死在低速）。
//
// 现在满队列先等 usageEnqueueWait 的空位：请求线程停在「等队列」上，
// 写连接始终留给 worker，吞吐上限不变，代价只是延迟。只有整段窗口都
// 等不到空位（说明 worker 真停摆了）才同步写兜底 —— 记账不能丢。
//
// # 锁的作用域
//
// mu 既保护 closed，也保护「发送」：向已关闭的 channel 发送会 panic。
// 等待期间持锁是刻意的 —— CloseQueue 也要拿这把锁，所以这个窗口里
// channel 不可能被关闭。代价是关停最多多等一个 enqueueWait，可接受。
func (u *Recorder) RecordWithCallback(rec *store.UsageRecord, done func()) {
	if done != nil {
		var once sync.Once
		original := done
		done = func() { once.Do(original) }
	}
	job := persistJob{rec: rec, done: done}

	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		u.logger.Error("usage record rejected after recorder shutdown",
			"request_id", rec.RequestID, "key_id", rec.AccessKeyID,
			"user_id", rec.UserID)
		job.finish()
		return
	}
	// 快路径：队列有空位就交给 worker，绝大多数请求走这里。
	select {
	case u.queue <- job:
		u.mu.Unlock()
		return
	default:
	}
	// 慢路径开始前必须先放锁：下面每一圈自己要重新加锁，
	// 这里不放就是同一 goroutine 的二次 Lock —— 自死锁（被测试抓到过）。
	u.mu.Unlock()
	// 慢路径：队列满。限时等空位 —— 这是背压，把写连接留给批量 worker。
	//
	// 每一圈只**短暂**持锁：worker 落库后要调 clearFlushFailed，它也要这把锁；
	// 持锁等满整个窗口会把 worker 挡在锁上、队列永远排不空（这条正是被
	// recorder_queue_test.go 抓出来的）。等待本身发生在锁之外，靠 worker
	// 取走记录时发的 space 信号唤醒。
	timer := time.NewTimer(u.enqueueWait)
	defer timer.Stop()
	for {
		u.mu.Lock()
		if u.closed {
			u.mu.Unlock()
			u.logger.Error("usage record rejected after recorder shutdown",
				"request_id", rec.RequestID, "key_id", rec.AccessKeyID,
				"user_id", rec.UserID)
			job.finish()
			return
		}
		select {
		case u.queue <- job:
			u.mu.Unlock()
			return
		default:
		}
		u.mu.Unlock()

		select {
		case <-u.space:
			// 有空位了（信号可能被别的生产者先抢走，那就再等下一格）。
		case <-timer.C:
			u.syncFallback(rec, job)
			return
		}
	}
}

// signalSpace 唤醒最多一个正在等空位的生产者。非阻塞发送：没人等时
// 信号直接丢弃，cap=1 保证它不会堆积成「假的空位」。
func (u *Recorder) signalSpace() {
	select {
	case u.space <- struct{}{}:
	default:
	}
}

// syncFallback 是最后兜底：整个等待窗口内队列都没有空位，说明 worker
// 已停摆（DB 长时间不可写、或批量一直失败在重试）。此时仍不能丢记录 ——
// 少一条就是账不平、配额少算。同步写保证数据落库，同时留痕并计数：
// 这条分支常态化意味着吞吐已经退化一个量级，必须能被看见。
func (u *Recorder) syncFallback(rec *store.UsageRecord, job persistJob) {
	n := u.syncFallbacks.Add(1)
	// 只在前几次和之后每 100 次打一条：DB 卡住时这条分支会被高频命中，
	// 每条一打会把日志变成噪声源，反而看不到别的线索。
	if n == 1 || n%100 == 0 {
		u.logger.Warn("usage queue stayed full for the whole enqueue window, falling back to synchronous write",
			"fallbacks", n, "queue_size", cap(u.queue), "enqueue_wait", u.enqueueWait,
			"key_id", rec.AccessKeyID)
	}
	err := u.db.CreateUsageRecord(context.Background(), rec)
	if err != nil {
		u.logger.Error("failed to record usage (sync fallback)",
			"error", err, "key_id", rec.AccessKeyID)
	}
	job.finish()
}

// markFlushFailed / clearFlushFailed / HasPendingUsage 记录「是否还攥着
// 一批没落库成功的记录」（2026-10-12 修 P1-1）。
//
// 用途有两个：
//  1. worker 的重试循环据此决定要不要继续 sleep 重试；
//  2. wait 的调用方（关停流程）据此判断「drain 是否真的干净了」——
//     原来 flush 失败就静默 return，wait 永远以为排空了，
//     于是日志上一片祥和、实际丢了最多 50 条计费记录。
func (u *Recorder) markFlushFailed() {
	u.mu.Lock()
	u.flushFailed = true
	u.mu.Unlock()
}

func (u *Recorder) clearFlushFailed() {
	u.mu.Lock()
	u.flushFailed = false
	u.mu.Unlock()
}

// HasPendingUsage 报告是否还有未落库成功的记录。仅供关停流程与测试。
func (u *Recorder) HasPendingUsage() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.flushFailed
}

// wait 关闭队列、等 worker 把在途写入全部完成，或 ctx 到期（到期即放弃，
// 不让一个卡住的 SQLite 写把进程关停拖成无限期）。
//
// closed 标志与 close **同处一把锁**：这是 record 判据与 close 动作的配对点。
// 两者分开就又出现「record 已判完未关闭、close 恰好插进来」的窗口。
//
// 返回值报告「是否真的排空」：false 表示仍有记录未落库（flush 反复失败）。
// 调用方（main 的关停流程）应当据此打一条 ERROR —— 那是**真丢了计费记录**，
// 不能像原来那样无声无息。
func (u *Recorder) Wait(ctx context.Context) bool {
	u.CloseQueue()
	joined := u.Join(ctx)
	if !joined {
		// A live worker may still be inside a DB call. The absence of a
		// flush-failure marker is not exit evidence.
		return false
	}
	return !u.HasPendingUsage()
}

// CloseQueue stops accepting new asynchronous jobs. Calls that arrive after
// this point are rejected rather than synchronously writing behind a drain
// deadline, so lifecycle shutdown can join every writer before closing store.
func (u *Recorder) CloseQueue() {
	u.mu.Lock()
	if !u.closed {
		u.closed = true
		close(u.queue)
	}
	u.mu.Unlock()
}

// Join waits for every worker to exit. A false return means the caller must
// not close the store; the worker may still be inside database/sql.
func (u *Recorder) Join(ctx context.Context) bool {
	select {
	case <-u.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// Accepting reports whether asynchronous queue admission is still open.
func (u *Recorder) Accepting() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.closed
}
