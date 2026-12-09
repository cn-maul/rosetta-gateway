package dataplane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/ingress"
	"github.com/cn-maul/rosetta-gateway/internal/outwire"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

type responseStream interface {
	Next() bool
	Event() *rosetta.Event
	Err() error
	Close() error
}

func (p attemptParams) openNative(ctx context.Context, wire string, prepared *rosetta.ChatRequest) (*http.Response, error) {
	fields := make(map[string]json.RawMessage, len(p.ing.Native.Fields))
	for name, raw := range p.ing.Native.Fields {
		fields[name] = raw
	}
	fields["model"], _ = json.Marshal(p.cand.UpstreamModel.ModelID)
	if wire == protocol.Response {
		p.ing.PatchNativeResponsesThinking(fields, prepared, p.cand.UpstreamModel)
	}
	if len(fields["tools"]) > 0 && p.ing.UsesKimiSchema(p.cand.UpstreamModel) {
		ingress.PatchNativeKimiTools(fields, wire)
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, rosetta.ErrInvalidRequest
	}
	return p.clients.OpenNative(ctx, p.cand.Provider.Slug, p.credentialID, p.client.Endpoint(), wire, p.ing.Native.Compact, p.ing.Stream, body)
}

type nativeEnvelope struct {
	ID     string              `json:"id"`
	Type   string              `json:"type"`
	Status string              `json:"status"`
	Usage  outwire.NativeUsage `json:"usage"`
	Error  json.RawMessage     `json:"error"`
}

func (p attemptParams) readNative(ctx context.Context, wire string, prepared *rosetta.ChatRequest) (*rosetta.ChatResponse, []byte, error) {
	response, err := p.openNative(ctx, wire, prepared)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, upstream.NativeResponseLimit+1))
	if err != nil {
		return nil, nil, &rosetta.TransportError{Err: err}
	}
	if len(body) > upstream.NativeResponseLimit {
		return nil, nil, rosetta.ErrResponseTooLarge
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, nil, rosetta.ErrUpstreamMalformed
	}
	envelope := nativeEnvelopeOf(object)
	if isNativeError(envelope) {
		return nil, nil, nativeResponseError(response.Header, body)
	}
	field := "output"
	switch wire {
	case protocol.Chat:
		field = "choices"
	case protocol.Anthropic:
		field = "content"
	}
	if value := bytes.TrimSpace(object[field]); len(value) == 0 || value[0] != '[' {
		return nil, nil, rosetta.ErrUpstreamMalformed
	}
	if outwire.NativeModelAlias(object, p.ing.Model) {
		if body, err = json.Marshal(object); err != nil {
			return nil, nil, rosetta.ErrUpstreamMalformed
		}
	}
	return &rosetta.ChatResponse{ID: envelope.ID, Model: p.ing.Model, Usage: envelope.Usage.Tokens(wire)}, body, nil
}

func isNativeError(envelope nativeEnvelope) bool {
	return envelope.Type == "error" || envelope.Status == "failed" || len(envelope.Error) != 0 && !bytes.Equal(envelope.Error, []byte("null"))
}

func nativeResponseError(header http.Header, body []byte) error {
	err := upstream.NativeAPIError(http.StatusBadGateway, header, body)
	err.InBand = true
	return err
}

type nativeStream struct {
	body           io.ReadCloser
	scanner        *bufio.Scanner
	wire, alias    string
	event          rosetta.Event
	err            error
	ended          bool
	usage          rosetta.Usage
	compactionRefs []string
	closeOnce      sync.Once
	// data 是当前帧 data 行的拼接缓冲，跨帧复用。旧实现每帧用
	// strings.Builder + String() 再转 []byte，一帧至少三份拷贝。
	data []byte
}

func (p attemptParams) openNativeStream(ctx context.Context, wire string, prepared *rosetta.ChatRequest) (responseStream, error) {
	response, err := p.openNative(ctx, wire, prepared)
	if err != nil {
		return nil, err
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/event-stream" {
		response.Body.Close()
		return nil, rosetta.ErrUpstreamMalformed
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 4096), upstream.NativeResponseLimit)
	return &nativeStream{body: response.Body, scanner: scanner, wire: wire, alias: p.ing.Model}, nil
}

func (stream *nativeStream) Event() *rosetta.Event { return &stream.event }
func (stream *nativeStream) Err() error            { return stream.err }
func (stream *nativeStream) Close() error {
	stream.closeOnce.Do(func() { _ = stream.body.Close() })
	return nil
}

func (stream *nativeStream) Next() bool {
	if stream.ended {
		return false
	}
	stream.data = stream.data[:0]
	var name string
	for stream.scanner.Scan() {
		line := stream.scanner.Bytes()
		if len(line) == 0 {
			if len(stream.data) == 0 {
				name = ""
				continue
			}
			// 去掉上一行追加的 '\n'：帧边界由空行决定，data 本身不含它。
			return stream.frame(name, stream.data[:len(stream.data)-1])
		}
		field, value, _ := bytes.Cut(line, sseColon)
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch {
		case bytes.Equal(field, sseEventField):
			name = string(value)
		case bytes.Equal(field, sseDataField):
			if len(stream.data)+len(value)+1 > upstream.NativeResponseLimit {
				stream.ended, stream.err = true, rosetta.ErrStreamOverflow
				return false
			}
			stream.data = append(stream.data, value...)
			stream.data = append(stream.data, '\n')
		}
	}
	stream.ended = true
	stream.err = errors.Join(rosetta.ErrStreamTruncated, stream.scanner.Err())
	return false
}

var (
	sseColon      = []byte(":")
	sseEventField = []byte("event")
	sseDataField  = []byte("data")
)

func (stream *nativeStream) frame(name string, data []byte) bool {
	stream.event = rosetta.Event{Type: rosetta.EventUnknown}
	if string(data) == "[DONE]" && stream.wire == protocol.Chat {
		stream.ended = true
		stream.event = rosetta.Event{Type: rosetta.EventMessageEnd, Usage: &stream.usage, Raw: []byte("data: [DONE]\n\n")}
		return true
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		stream.ended, stream.err = true, rosetta.ErrUpstreamMalformed
		return false
	}
	envelope := nativeEnvelopeOf(object)
	if isNativeError(envelope) || name == "error" || envelope.Type == "response.failed" {
		stream.ended, stream.err = true, nativeResponseError(nil, data)
		return false
	}
	usage := envelope.Usage.Tokens(stream.wire)
	if !usage.IsZero() {
		stream.mergeUsage(usage)
	}
	// model 别名只在真的带 model 的帧上改。绝大多数流事件（text delta、
	// tool 参数）既没有顶层 model，也没有 response/message 对象 —— 旧实现
	// 对每一帧都无条件重新 Marshal 整个对象，等于把上游已经编码好的
	// JSON 拆开再拼一遍。只有确实改过字节时才重新编码。
	changed := outwire.NativeModelAlias(object, stream.alias)
	if stream.needsNestedAlias(envelope.Type) {
		changed = stream.aliasNested(object, envelope.Type) || changed
	}
	switch envelope.Type {
	case "response.completed", "response.incomplete":
		if stream.wire != protocol.Response || stream.event.ID == "" {
			stream.ended, stream.err = true, rosetta.ErrUpstreamMalformed
			return false
		}
		stream.event.Type, stream.event.Usage = rosetta.EventMessageEnd, &stream.usage
		stream.ended = true
	case "message_stop":
		if stream.wire != protocol.Anthropic {
			stream.ended, stream.err = true, rosetta.ErrUpstreamMalformed
			return false
		}
		stream.event.Type, stream.event.Usage = rosetta.EventMessageEnd, &stream.usage
		stream.ended = true
	case "response.created", "message_start":
		stream.event.Type = rosetta.EventMessageStart
	}
	switch envelope.Type {
	case "response.output_text.delta", "response.reasoning_summary_text.delta":
		_ = json.Unmarshal(object["delta"], &stream.event.Text)
		// 只有**真的带了文本**才宣告 TextDelta。上游也会发空 delta（例如
		// 只承载签名的 thinking 收尾帧），把空帧算成文本增量会让
		// 「上游给了终止事件却零内容」的判定失效。Raw 仍然原样透传。
		if stream.event.Text != "" {
			stream.event.Type = rosetta.EventTextDelta
		}
	case "content_block_delta":
		var delta struct {
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		}
		_ = json.Unmarshal(object["delta"], &delta)
		stream.event.Text = delta.Text + delta.Thinking
		// 同上：signature_delta 帧的 text/thinking 都是空，只有签名。
		if stream.event.Text != "" {
			stream.event.Type = rosetta.EventTextDelta
		}
	}
	if stream.wire == protocol.Chat {
		var choices []struct {
			Delta struct {
				Content  string `json:"content"`
				Thinking string `json:"reasoning_content"`
			} `json:"delta"`
		}
		if json.Unmarshal(object["choices"], &choices) == nil && len(choices) > 0 {
			// 首帧只有 role、尾帧的 delta 为空 —— 两者都是常见的空拍。
			if text := choices[0].Delta.Content + choices[0].Delta.Thinking; text != "" {
				stream.event.Type = rosetta.EventTextDelta
				stream.event.Text = text
			}
		}
	}
	// 只有「未改写且单行」时才能直接复用原始字节：上游可能把一段 JSON 拆到
	// 多个 data: 行里，而 appendSSEFrame 只给第一行加前缀，多行原样透传会
	// 让下游只解析到第一行。多行时按旧实现重新编码成单行。
	encoded := data
	if changed || bytes.IndexByte(data, '\n') >= 0 {
		var err error
		if encoded, err = json.Marshal(object); err != nil {
			stream.ended, stream.err = true, rosetta.ErrUpstreamMalformed
			return false
		}
	}
	stream.event.Raw = appendSSEFrame(nil, name, encoded)
	return true
}

// nativeEnvelopeOf 从已经解析好的顶层对象里取信封字段。
//
// 旧实现把同一段 data 完整 Unmarshal 两遍（一次 struct、一次 map）。
// 这里只对 id/type/status/usage/error 这几个小字段各解一次，大字段
// （output、choices、content）完全不再复制。
func nativeEnvelopeOf(object map[string]json.RawMessage) nativeEnvelope {
	var envelope nativeEnvelope
	if raw := object["id"]; len(raw) != 0 {
		_ = json.Unmarshal(raw, &envelope.ID)
	}
	if raw := object["type"]; len(raw) != 0 {
		_ = json.Unmarshal(raw, &envelope.Type)
	}
	if raw := object["status"]; len(raw) != 0 {
		_ = json.Unmarshal(raw, &envelope.Status)
	}
	if raw := object["error"]; len(raw) != 0 {
		envelope.Error = raw
	}
	if raw := object["usage"]; len(raw) != 0 {
		_ = json.Unmarshal(raw, &envelope.Usage)
	}
	return envelope
}

// needsNestedAlias 报告这个事件类型是否可能内嵌 response/message 对象。
//
// 只有开局与收尾事件带嵌套对象；delta 类事件（占流里绝大多数帧）
// 不解析、不改写、不重编码。
func (stream *nativeStream) needsNestedAlias(eventType string) bool {
	switch eventType {
	case "response.created", "response.in_progress", "response.queued",
		"response.completed", "response.incomplete":
		return stream.wire == protocol.Response
	case "message_start":
		return stream.wire == protocol.Anthropic
	default:
		return false
	}
}

// aliasNested 把 response/message 内嵌对象的 model 换成对外别名。
// 返回是否真的改写了对象（决定外层是否需要重新编码）。
func (stream *nativeStream) aliasNested(object map[string]json.RawMessage, eventType string) bool {
	key := "response"
	if eventType == "message_start" {
		key = "message"
	}
	raw := object[key]
	if len(raw) == 0 {
		return false
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(raw, &nested) != nil || nested == nil {
		return false
	}
	// id/usage 在收尾与开局事件上才有意义，且读取不需要改写对象。
	metadata := nativeEnvelopeOf(nested)
	if metadata.ID != "" && (eventType == "response.created" || eventType == "response.completed" ||
		eventType == "response.incomplete" || eventType == "message_start") {
		stream.event.ID = metadata.ID
	}
	if usage := metadata.Usage.Tokens(stream.wire); !usage.IsZero() {
		stream.mergeUsage(usage)
	}
	if key == "response" && (eventType == "response.completed" || eventType == "response.incomplete") {
		stream.compactionRefs = ingress.NativeCompactionRefs(nested["output"])
	}
	if !outwire.NativeModelAlias(nested, stream.alias) {
		return false
	}
	encoded, err := json.Marshal(nested)
	if err != nil {
		return false
	}
	object[key] = encoded
	return true
}

// appendSSEFrame 拼一帧 SSE（可选 event 行）。比 fmt.Appendf 少一次
// 格式串解析与反射参数装箱。
func appendSSEFrame(dst []byte, name string, data []byte) []byte {
	if name != "" {
		dst = append(dst, "event: "...)
		dst = append(dst, name...)
		dst = append(dst, '\n')
	}
	dst = append(dst, "data: "...)
	dst = append(dst, data...)
	dst = append(dst, '\n', '\n')
	return dst
}

func (stream *nativeStream) mergeUsage(usage rosetta.Usage) {
	if stream.wire != protocol.Anthropic {
		stream.usage = usage
		return
	}
	stream.usage.InputTokens = max(stream.usage.InputTokens, usage.InputTokens)
	stream.usage.OutputTokens = max(stream.usage.OutputTokens, usage.OutputTokens)
	stream.usage.CachedInputTokens = max(stream.usage.CachedInputTokens, usage.CachedInputTokens)
	stream.usage.CachedCreationTokens = max(stream.usage.CachedCreationTokens, usage.CachedCreationTokens)
	stream.usage.TotalTokens = outwire.SumNativeTokens(stream.usage.InputTokens, stream.usage.OutputTokens)
}
