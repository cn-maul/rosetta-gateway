package outwire

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cn-maul/rosetta"
)

// ---- 错误响应（DESIGN §9 Anthropic 形状）----
//
// {"type":"error","error":{"type":"<err_type>","message":"..."}}
//
// Anthropic 的错误体没有 code 字段，网关内部的语义 code（如 upstream_auth_error）
// 在这里翻译成 Anthropic 的错误类型；状态码沿用 MapUpstreamError 的映射结果，
// 不在 Anthropic 通道里重新分类。

func WriteAnthropicError(w http.ResponseWriter, statusCode int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    anthropicErrorType(code, statusCode),
			"message": message,
		},
	})
}

func anthropicErrorType(code string, status int) string {
	switch code {
	case "invalid_api_key":
		// 401 = 没给 key / key 不对；403 = key 被停用 —— Anthropic 用两种类型区分。
		if status == http.StatusForbidden {
			return "permission_error"
		}
		return "authentication_error"
	case "invalid_request_error", "context_length_exceeded", "request_too_large":
		return "invalid_request_error"
	case "model_not_found":
		return "not_found_error"
	case "insufficient_quota", "rate_limit_exceeded", "upstream_quota_exhausted":
		return "rate_limit_error"
	case "upstream_auth_error":
		// 上游 401/403：目标级凭据问题，报成 api_error 会让客户端以为是自己
		// 请求的问题而不重试、不换凭据。
		if status == http.StatusForbidden {
			return "permission_error"
		}
		return "authentication_error"
	case "upstream_timeout":
		return "timeout_error"
	case "internal_error":
		return "api_error"
	default:
		// upstream_* 一族：网关把上游问题翻译成 502/504/404/429 带给下游，
		// 类型按状态码归类，不在消息里暴露内部 code。
		//
		// overloaded_error 值得单独一类：Claude Code 与 Anthropic 官方 SDK
		// 对 529 有专门的指数退避重试策略，收到 api_error 时行为可能不同。
		switch {
		case status == http.StatusNotFound:
			return "not_found_error"
		case status == http.StatusTooManyRequests:
			return "rate_limit_error"
		case status == statusOverloaded:
			return "overloaded_error"
		case status == http.StatusGatewayTimeout:
			return "timeout_error"
		case status == http.StatusConflict:
			return "conflict_error"
		default:
			return "api_error"
		}
	}
}

// statusOverloaded 是 Anthropic 的「上游过载」状态码。它不是标准 HTTP 码，
// 由 Anthropic 自定义；SDK 依据它 + overloaded_error 类型做退避重试。
const statusOverloaded = 529

// ---- usage 编码（Anthropic 计费桶语义）----

// anthropicUsageFields 把 rosetta 统一 Usage 翻译成 Anthropic wire 的 usage 对象。
//
// 关键在 input_tokens：SDK 的统一 Usage 沿 OpenAI 语义（CachedInputTokens ⊆
// InputTokens，见 provider_anthropic.go 的 toUsage —— 它把缓存读写**折进**了
// InputTokens），而 Anthropic wire 语义里 input_tokens / cache_read_input_tokens /
// cache_creation_input_tokens 是**互斥**的计费桶。直接把统一 InputTokens 抄进
// input_tokens 会把缓存 token 计两遍，下游按 Anthropic 口径计费时多收一次钱。
// 所以这里先拆掉缓存部分（下限 0，防非同类上游报出含缓存的负差值），缓存
// 读/写各填各的字段。
//
// emitInput 控制是否带 input_tokens：非流式恒带（官方响应里它是必有字段）；
// 流式 message_delta 只有上游真的报了输入（原始 InputTokens > 0）才带 ——
// message_start 阶段发 0 占位、终值在此补齐的既有约定保持不变。
func anthropicUsageFields(u rosetta.Usage, emitInput bool) map[string]any {
	uncached := u.InputTokens - u.CachedInputTokens - u.CachedCreationTokens
	if uncached < 0 {
		uncached = 0
	}
	usage := map[string]any{"output_tokens": u.OutputTokens}
	if emitInput {
		usage["input_tokens"] = uncached
	}
	if u.CachedInputTokens > 0 {
		usage["cache_read_input_tokens"] = u.CachedInputTokens
	}
	if u.CachedCreationTokens > 0 {
		usage["cache_creation_input_tokens"] = u.CachedCreationTokens
	}
	return usage
}

// ---- 非流式响应 ----

// WriteAnthropicResponse 编码 Anthropic Messages 形状的非流式响应。
// content 块按 rosetta 统一内容的原始顺序输出（thinking → text → tool_use），
// 上游是 OpenAI 系时 thinking 以 reasoning_content 聚合而来，天然只有一块。
func WriteAnthropicResponse(w http.ResponseWriter, resp *rosetta.ChatResponse, model string) NonStreamWriteResult {
	return writeAnthropicResponse(w, resp, model, false)
}

func WriteSameProtocolAnthropicResponse(w http.ResponseWriter, resp *rosetta.ChatResponse, model string) NonStreamWriteResult {
	return writeAnthropicResponse(w, resp, model, true)
}

func writeAnthropicResponse(w http.ResponseWriter, resp *rosetta.ChatResponse, model string, sameProtocol bool) NonStreamWriteResult {
	content := make([]any, 0, len(resp.Content))
	for _, blk := range resp.Content {
		switch blk.Type {
		case rosetta.BlockText:
			content = append(content, map[string]any{"type": "text", "text": blk.Text})
		case rosetta.BlockThinking:
			b := map[string]any{"type": "thinking", "thinking": blk.Thinking}
			if blk.Signature != "" {
				b["signature"] = blk.Signature
			}
			content = append(content, b)
		case rosetta.BlockRedactedThinking:
			content = append(content, map[string]any{"type": "redacted_thinking", "data": blk.Thinking})
		case rosetta.BlockToolCall:
			// input 必须是 JSON **对象**。
			//
			// # 为什么不信任上游给的 arguments（2026-10-21 修 A3-P1-5 / 汇总 O5）
			//
			// 旧实现的注释断言「rosetta 校验已保证非空时是合法 JSON 对象」——
			// 这个前提只对**入站请求**成立，对上游**返回**的 arguments 不成立。
			// rosetta 的 jsonx.FlexJSONString 对任意形状都「不失败」，
			// 会把 "not-json" 原样塞进 Value。
			//
			// 后果不是「参数有点怪」，而是**整条响应报废**：json.RawMessage
			// 带着非法 JSON 进 json.Encoder.Encode → 编码报错 → 客户端
			// 收到 **HTTP 200 + 零字节响应体**。这比报错更糟：客户端拿到
			// 200 却解析不出任何东西，无法区分「上游返回了空答案」与
			// 「网关坏了」；而编码错误还被完全丢弃，服务端没有任何日志。
			//
			// 现在先验一遍：不是合法 JSON 对象就退化成 "{}"，
			// 保证响应**总能编码成功**。退化而不是报错，是因为这一个
			// 工具的参数坏了，不该让整条回复变成空响应 —— 客户端拿到的
			// 仍是完整答案，只是这个工具调用没有参数。
			input := json.RawMessage(anthropicToolInput(blk.Arguments))
			content = append(content, map[string]any{
				"type": "tool_use", "id": blk.ToolCallID, "name": blk.ToolName, "input": input,
			})
		}
	}
	if sameProtocol && len(resp.Unknown) > 0 {
		content = mergeAnthropicServerBlocks(resp.Raw, content)
	}

	// 统一 Usage 的 InputTokens 已含缓存读写（OpenAI 语义），Anthropic wire
	// 要求三桶互斥 —— 拆分逻辑见 anthropicUsageFields。
	usage := anthropicUsageFields(resp.Usage, true)

	id := resp.ID
	if id == "" {
		id = fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}

	return encodeNonStreamPayload(w, map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   AnthropicStopReason(resp.StopReason),
		"stop_sequence": nil,
		"usage":         usage,
	})
}

func isAnthropicServerBlock(kind string) bool {
	switch kind {
	case "server_tool_use", "web_search_tool_result", "web_fetch_tool_result",
		"code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result",
		"tool_search_tool_result":
		return true
	default:
		return false
	}
}

func mergeAnthropicServerBlocks(raw json.RawMessage, normalized []any) []any {
	var envelope struct {
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return normalized
	}
	merged := make([]any, 0, len(envelope.Content))
	knownIndex := 0
	for _, rawBlock := range envelope.Content {
		var block struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(rawBlock, &block) != nil {
			return normalized
		}
		switch block.Type {
		case "text", "tool_use", "thinking", "redacted_thinking":
			if knownIndex >= len(normalized) {
				return normalized
			}
			// normalized 的元素按构造是 map[string]any，但这里是跨包
			// 协作的隐含不变量；一旦上游/重构改变了形状，裸断言会把一次
			// 普通的格式回退变成 panic（handler 之外没有 recover）。宁可
			// 走「无法归并 → 用规范化结果」。
			known, ok := normalized[knownIndex].(map[string]any)
			if !ok || known["type"] != block.Type {
				return normalized
			}
			merged = append(merged, normalized[knownIndex])
			knownIndex++
		default:
			if isAnthropicServerBlock(block.Type) {
				merged = append(merged, rawBlock)
			}
		}
	}
	if knownIndex != len(normalized) {
		return normalized
	}
	return merged
}

// anthropicToolInput 把上游给的工具参数规范化成 Anthropic 的 input 对象。
//
// 返回的**永远是**一个合法的 JSON 对象字面量：空、非法、或不是对象的
// 参数一律退化成 "{}"。理由见 WriteAnthropicResponse 里 BlockToolCall
// 分支的注释（2026-10-21 修 A3-P1-5 / 汇总 O5）。
func anthropicToolInput(args string) string {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return "{}"
	}
	// 必须是 JSON **对象**：Anthropic 的 input 字段语义是参数映射，
	// 数组/字符串/数字都不是合法形状。
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return "{}"
	}
	return trimmed
}

// AnthropicStopReason 把 rosetta 统一停止原因映射为 Anthropic 的 stop_reason。
// Anthropic 没有内容过滤语义：content_filter / refusal 都映射为 refusal
// （closest semantic：生成因内容策略中止）。
func AnthropicStopReason(s rosetta.StopReason) string {
	switch s {
	case rosetta.StopLength:
		return "max_tokens"
	case rosetta.StopToolUse:
		return "tool_use"
	case rosetta.StopContentFilter, rosetta.StopRefusal:
		return "refusal"
	default: // end / other / 未知
		return "end_turn"
	}
}

// ---- 流式编码 ----

// AnthropicSSE 把统一事件流编码为 Anthropic Messages 的 SSE 事件序列：
//
//	message_start → (content_block_start → content_block_delta* → content_block_stop)*
//	  → message_delta(stop_reason, usage) → message_stop
//
// 块状态机：Anthropic 要求块严格按 index 顺序 start/stop，文本、思考、工具
// 调用各自是一块。上游（rosetta）保证同类增量连续到达，这里按「类型或工具
// id 变化即切块」推进 index。断流（truncated/overflow/error）按 DESIGN §8.2
// 发 error 事件后直接关闭 —— 不发 message_stop，客户端据此判定异常。
type AnthropicSSE struct {
	w       io.Writer
	flusher http.Flusher
	// rw 用于单次写截止时间（可为 nil），见 writeDeadlineState.refresh 的注释。
	rw    http.ResponseWriter
	model string
	// mu 串行化写底层 writer：心跳 goroutine（Keepalive）与主事件循环
	// （Event/Finish）会并发到达，与 SSEWriter 同理。
	mu sync.Mutex

	id                string
	started           bool // message_start 已发出
	blockIndex        int
	openType          string // "" | "text" | "thinking" | "tool_use"
	openSourceIndex   int
	serverSourceIndex int
	// openToolIdx 是当前开放 tool_use 块对应的 ToolIndex（同块判据，见 ensureBlock）。
	openToolIdx int
	// toolIdx 把上游的 ToolIndex 重编号成「第几个工具调用」
	// （2026-10-21 修 A3-P1-1 / 汇总 O1）。理由见 toolindex.go。
	//
	// Anthropic 下游的 content block 序号是**出站层自己分配**的
	// （s.blockIndex），所以这里重编号的目的不是「对齐 Anthropic 的
	// block 序号」—— 那个序号本来就是我们自己发的。真正的目的是
	// **同块判据**：上游的 ToolIndex 在 Anthropic 语义下是「整条消息的
	// content block 序号」，用它判「是不是同一个 tool_use」在跨协议
	// 时会错（OpenAI 上游的 tool index 0、1 与 Anthropic 的 block index
	// 恰好撞上同一个数字但指不同的东西）。重编号后判据统一成
	// 「第几个工具调用」，与协议无关。
	toolIdx *toolIndexMapper
	// pendingToolID/pendingToolName 只在首片（ToolID 非空）有意义，
	// 由 EventToolCall 在切块前填入。
	pendingToolID   string
	pendingToolName string

	wroteContent bool
	sawTerminal  bool
	// writeErr 是第一次写失败（2026-10-21 修 *X12）。见 write_error.go。
	writeErr error
	// frame 是复用的「event: …\ndata: …\n\n」缓冲，避免每个分片重新
	// 分配与格式化（流式回答的绝大多数字节都走这里）。
	frame []byte
	// payload 是 frame 之外的独立缓冲：writeContentDelta 先在这里拼 JSON，
	// 再交给 writeRawBytes 拼整帧。两者必须分开，否则「拼帧」会覆盖正在
	// 读取的 payload（同一底层数组、append 扩容前的重叠写）。
	payload []byte
	// deadline 按需续写截止时间，见 writeDeadlineRefresh。
	deadline writeDeadlineState
}

// NewAnthropicSSE 构造 sink。id 是网关生成的兜底响应 id：message_start 若等
// 不到上游的 message_start 事件（某些上游直接吐内容），用兜底 id 开场。
func NewAnthropicSSE(w io.Writer, flusher http.Flusher, id, model string) *AnthropicSSE {
	// openToolIdx 初始为 -1（而非零值 0）：否则「还没开过块」与
	//「开了 ToolIndex=0 的块」不可区分，首片会被误判为同块而复用。
	return &AnthropicSSE{
		w: w, flusher: flusher, id: id, model: model,
		openToolIdx: -1,
		toolIdx:     newToolIndexMapper(),
	}
}

// WithResponseWriter 绑定底层 ResponseWriter，用于设置单次写截止时间。
//
// 签名必须**不返回值**：BindWriteDeadline 的能力探测用的是
// `interface{ WithResponseWriter(http.ResponseWriter) }`，返回自身的那版
// 不满足该接口（Go 的方法集按签名精确匹配），于是探测失败、rw 恒为 nil，
// 截止时间整条路径静默失效。链式调用的写法已无人使用。
func (s *AnthropicSSE) WithResponseWriter(rw http.ResponseWriter) {
	s.rw = rw
}

// writeRawBytes 把 event 与已编码好的 payload 直接拼进复用缓冲，
// 一次 Write 发出整帧（不再经过 fmt 的格式串解析）。
func (s *AnthropicSSE) writeRawBytes(event string, data []byte) {
	s.deadline.refresh(s.rw)
	s.frame = append(s.frame[:0], "event: "...)
	s.frame = append(s.frame, event...)
	s.frame = append(s.frame, "\ndata: "...)
	s.frame = append(s.frame, data...)
	s.frame = append(s.frame, "\n\n"...)
	if _, err := s.w.Write(s.frame); err != nil {
		s.noteWriteErr(err)
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// writeContentDelta 拼一个 content_block_delta 帧。
//
// 键序照 encoding/json 对 map 的字母序（delta, index, type），与旧实现的
// map[string]any 版本逐字节一致；只对变化的字符串做一次 Marshal 以保证
// 转义语义不漂移。文本增量是流式请求里出现频率最高的事件。
func (s *AnthropicSSE) writeContentDelta(deltaType, field, value string) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return
	}
	s.payload = s.payload[:0]
	s.payload = append(s.payload, `{"delta":{"`...)
	s.payload = append(s.payload, field...)
	s.payload = append(s.payload, `":`...)
	s.payload = append(s.payload, encoded...)
	s.payload = append(s.payload, `,"type":"`...)
	s.payload = append(s.payload, deltaType...)
	s.payload = append(s.payload, `"},"index":`...)
	s.payload = strconv.AppendInt(s.payload, int64(s.blockIndex-1), 10)
	s.payload = append(s.payload, `,"type":"content_block_delta"}`...)
	s.writeRawBytes("content_block_delta", s.payload)
}

func (s *AnthropicSSE) writeEvent(event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		// 载荷全部是可序列化的基本类型/map，这里只为守住契约；真失败时宁可
		// 跳过这条分片也不能写出半截 JSON。
		return
	}
	s.writeRawBytes(event, data)
}

// Keepalive 写一条空闲心跳（SSE 注释形式，对所有标准客户端与中间代理无害）。
func (s *AnthropicSSE) Keepalive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadline.refresh(s.rw)
	if _, err := s.w.Write([]byte(": keepalive\n\n")); err != nil {
		s.noteWriteErr(err)
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// noteWriteErr 记下第一次写失败（2026-10-21 修 *X12）。
// 调用方持有 s.mu（writeRaw 的所有调用点都在锁内）。
func (s *AnthropicSSE) noteWriteErr(err error) {
	if s.writeErr == nil && err != nil {
		s.writeErr = err
	}
}

// WriteError 见 WriteErrorReporter（2026-10-21 修 *X12）。
func (s *AnthropicSSE) WriteError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeErr
}

// ensureStarted 补发 message_start。正常情况下上游首个事件就是 message_start
// 并带回响应 id；某些上游可能直接吐内容，这里用生成 id 兜底。
//
// usage 里的 input_tokens 此刻必然未知（上游在结束时才报），发 0 ——
// 权威数字在 message_delta 的 usage 里补齐（Anthropic 的增量 usage 是
// 累计口径，客户端以最终值为准；发 0 比谎报一个好）。
func (s *AnthropicSSE) ensureStarted(id string) {
	if s.started {
		return
	}
	s.started = true
	if id != "" {
		s.id = id
	}
	s.writeEvent("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": s.id, "type": "message", "role": "assistant", "model": s.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

// ensureBlock 切到指定类型的开放块：同一块则复用；变化则先 stop 旧块再
// start 新块（index 严格递增）。
//
// **同块的判据是 ToolIndex，不是 ToolID**：rosetta 的流式契约是首片带
// ToolID/ToolName、续片只带 ToolIndex+ArgumentsDelta（SDK 侧
// anthropic 的 input_json_delta、chat 的续 chunk、responses 的
// function_call_arguments.delta 都不填 ToolID）。用 ToolID 判会让每个参数
// 分片都切出一个新块：客户端收到两个 tool_use —— 一个有 id/name 但参数
// 为空、一个有参数但没 id/name，工具调用整体失效。
func (s *AnthropicSSE) ensureBlock(blockType string, toolIdx int) {
	if s.openType == blockType && (blockType != "tool_use" || s.openToolIdx == toolIdx) {
		return
	}
	s.closeOpenBlock()
	s.ensureStarted("")
	idx := s.blockIndex
	s.blockIndex++
	var cb map[string]any
	switch blockType {
	case "text":
		cb = map[string]any{"type": "text", "text": ""}
	case "thinking":
		cb = map[string]any{"type": "thinking", "thinking": ""}
	case "tool_use":
		// 首片（ToolID 非空）才带 id/name；续片复用同一个块，不再重开。
		cb = map[string]any{"type": "tool_use", "id": s.pendingToolID, "name": s.pendingToolName, "input": map[string]any{}}
	}
	s.writeEvent("content_block_start", map[string]any{
		"type": "content_block_start", "index": idx, "content_block": cb,
	})
	s.openType = blockType
	s.openToolIdx = toolIdx
}

func (s *AnthropicSSE) closeOpenBlock() {
	if s.openType == "" {
		return
	}
	s.writeEvent("content_block_stop", map[string]any{
		"type": "content_block_stop", "index": s.blockIndex - 1,
	})
	// 注意：这里只清「开放块」状态，**不能**清 pendingToolID/pendingToolName ——
	// ensureBlock 的执行顺序是先 closeOpenBlock() 再拿 pending* 构造新块，
	// 清了就会把第二个工具的 id/name 掏成空串。
	s.openType = ""
	s.openToolIdx = -1
}

// Event 消费一个上游事件。EventMessageEnd 只留痕不编码 —— 终止序列
// （含 stop_reason 与权威 usage）统一由 Finish 发出，保证终态判定
// （canceled/truncated）发生在任何终止分片之前。
func (s *AnthropicSSE) Event(ev *rosetta.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch ev.Type {
	case rosetta.EventMessageStart:
		s.ensureStarted(ev.ID)
	case rosetta.EventTextDelta:
		if s.openType == "text" && s.openSourceIndex != ev.BlockIndex {
			s.closeOpenBlock()
		}
		s.ensureBlock("text", 0)
		s.openSourceIndex = ev.BlockIndex
		if ev.Text != "" {
			s.wroteContent = true
		}
		s.writeContentDelta("text_delta", "text", ev.Text)
	case rosetta.EventThinkingDelta:
		if s.openType == "thinking" && s.openSourceIndex != ev.BlockIndex {
			s.closeOpenBlock()
		}
		s.ensureBlock("thinking", 0)
		s.openSourceIndex = ev.BlockIndex
		if ev.Text != "" {
			s.wroteContent = true
			s.writeContentDelta("thinking_delta", "thinking", ev.Text)
		}
		if ev.Signature != "" {
			// 空文本 + 签名 = Anthropic thinking 块的收尾签名；原样透传，
			// 否则下游把这段 thinking 回传给 Anthropic 上游时会因签名缺失被拒。
			s.writeContentDelta("signature_delta", "signature", ev.Signature)
		}
	case rosetta.EventToolCall:
		// 首片会带 ToolID/ToolName；续片两者皆空，此时沿用上一次的值开块。
		if ev.ToolID != "" {
			s.pendingToolID, s.pendingToolName = ev.ToolID, ev.ToolName
		}
		s.ensureBlock("tool_use", s.toolIdx.to(ev.ToolIndex))
		s.wroteContent = true
		s.writeContentDelta("input_json_delta", "partial_json", ev.ArgumentsDelta)
	case rosetta.EventRedactedThinkingDelta:
		s.ensureStarted("")
		s.closeOpenBlock()
		s.writeEvent("content_block_start", map[string]any{"type": "content_block_start", "index": s.blockIndex,
			"content_block": map[string]any{"type": "redacted_thinking", "data": ev.Text}})
		s.blockIndex++
		s.openType = "redacted_thinking"
		s.wroteContent = true
		s.closeOpenBlock()
	case rosetta.EventUnknown:
		s.serverToolEvent(ev.Raw)
	case rosetta.EventMessageEnd:
		s.sawTerminal = true
	}
}

func (s *AnthropicSSE) serverToolEvent(raw json.RawMessage) {
	var frame struct {
		Type         string          `json:"type"`
		Index        *int            `json:"index"`
		ContentBlock json.RawMessage `json:"content_block"`
		Delta        json.RawMessage `json:"delta"`
	}
	if json.Unmarshal(raw, &frame) != nil || frame.Index == nil || *frame.Index < 0 {
		return
	}
	switch frame.Type {
	case "content_block_start":
		var block struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(frame.ContentBlock, &block) != nil || !isAnthropicServerBlock(block.Type) {
			return
		}
		s.ensureStarted("")
		s.closeOpenBlock()
		s.writeEvent(frame.Type, map[string]any{"type": frame.Type, "index": s.blockIndex, "content_block": frame.ContentBlock})
		s.blockIndex++
		s.openType = "server_tool"
		s.serverSourceIndex = *frame.Index
		s.wroteContent = true
	case "content_block_delta":
		var delta struct {
			Type string `json:"type"`
		}
		if s.openType == "server_tool" && s.serverSourceIndex == *frame.Index &&
			json.Unmarshal(frame.Delta, &delta) == nil && delta.Type == "input_json_delta" {
			s.writeEvent(frame.Type, map[string]any{"type": frame.Type, "index": s.blockIndex - 1, "delta": frame.Delta})
		}
	}
}

func (s *AnthropicSSE) Finish(status string, stop rosetta.StopReason, usage rosetta.Usage, _ bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.deadline.clear(s.rw)

	if status == "canceled" {
		// 客户端已经走了，写什么都是徒劳。
		return
	}
	s.closeOpenBlock()

	if status != "ok" {
		// DESIGN §8.2：Anthropic 下游的断流语义 —— 发 error 事件后关闭，
		// 不发 message_stop。客户端据此判定异常而不是把半截回答当成功。
		s.writeEvent("error", map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "api_error", "message": "upstream stream truncated"},
		})
		return
	}
	// A terminal-only empty reply still needs the protocol opening event.
	// Clients reject message_delta/message_stop without message_start even
	// though the HTTP response itself was committed as 200.
	s.ensureStarted("")

	// message_start 时 input 未知发了 0，这里补权威值。Anthropic 的增量
	// usage 是累计口径，客户端以最终值计算成本。缓存 token 必须从 input_tokens
	// 拆出、各填各的互斥计费桶（语义与拆分理由见 anthropicUsageFields）。
	u := anthropicUsageFields(usage, usage.InputTokens > 0)
	s.writeEvent("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": AnthropicStopReason(stop), "stop_sequence": nil},
		"usage": u,
	})
	s.writeEvent("message_stop", map[string]any{"type": "message_stop"})
}

func (s *AnthropicSSE) WroteContent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wroteContent
}

func (s *AnthropicSSE) SawTerminal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sawTerminal
}
