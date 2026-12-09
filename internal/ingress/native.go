package ingress

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/dialect"
	"github.com/cn-maul/rosetta-gateway/internal/inwire"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
)

func DecodeWithNative(codec Codec, request *http.Request, limit int64, compact bool) (*Request, error) {
	body, object, err := inwire.ReadNativeObject(request, limit)
	if err != nil {
		return nil, err
	}
	var typed *Request
	var decodeErr error
	if !compact {
		copyRequest := *request
		copyRequest.Body = io.NopCloser(bytes.NewReader(body))
		typed, decodeErr = codec.Decode(&copyRequest, int64(len(body)))
		if decodeErr != nil && !errors.Is(decodeErr, inwire.ErrNativeOnly) {
			return nil, decodeErr
		}
	}
	// 信封字段从**已经解析好的** object 里逐个小字段取，不再对整段 body
	// 做第二遍完整 Unmarshal。native 路径的 body 通常带着完整对话历史，
	// 第二遍解析是纯重复工作；而这里要的只是 model/stream 这几个小值。
	var envelope nativeRequestEnvelope
	if err := decodeRawFields(object, &envelope); err != nil {
		return nil, err
	}
	source := codec.Name()
	var compactRefs []string
	model, suffix, err := inwire.ParseModelSuffix(envelope.Model)
	if err != nil || model == "" {
		return nil, errors.New("model is required and must have a valid suffix")
	}
	if compact && (envelope.Stream || envelope.PreviousResponseID != "" || len(object["input"]) == 0 || suffix.Set) {
		return nil, errors.New("compaction requires input and a plain model name, with no stream or previous_response_id")
	}
	if envelope.Background || envelope.N > 1 || envelope.N < 0 || min(envelope.MaxTokens, envelope.MaxCompletionTokens, envelope.MaxOutputTokens) < 0 {
		return nil, errors.New("background requests, multiple choices and negative token limits are unsupported")
	}
	if source == protocol.Response {
		if conversation := object["conversation"]; len(conversation) != 0 && !bytes.Equal(conversation, []byte("null")) {
			return nil, errors.New("use previous_response_id instead of an upstream conversation identifier")
		}
		if bytes.HasPrefix(bytes.TrimSpace(object["input"]), []byte("[")) {
			var items []nativeResponseItem
			if err := json.Unmarshal(object["input"], &items); err != nil {
				return nil, fmt.Errorf("input must contain objects: %w", err)
			}
			for _, item := range items {
				if item.Type == "item_reference" {
					return nil, errors.New("upstream item_reference is unsupported; send the full item")
				}
				if item.Type == "compaction" || item.Type == "compaction_summary" {
					if item.Encrypted == "" || len(compactRefs) >= 32 {
						return nil, errors.New("invalid or too many native compaction items")
					}
					compactRefs = append(compactRefs, item.digest())
				}
			}
		}
	}
	if typed == nil || compact {
		inputField := "messages"
		if source == protocol.Response {
			inputField = "input"
		}
		input := bytes.TrimSpace(object[inputField])
		if len(input) == 0 || input[0] != '[' && (source != protocol.Response || input[0] != '"') || bytes.Equal(input, []byte("[]")) || bytes.Equal(input, []byte(`""`)) {
			return nil, fmt.Errorf("%s is required", inputField)
		}
		if source == protocol.Anthropic && envelope.MaxTokens <= 0 {
			return nil, errors.New("max_tokens must be a positive integer")
		}
		typed = &Request{
			Model: model, Stream: envelope.Stream, PreviousResponseID: envelope.PreviousResponseID,
			CacheKey: envelope.CacheKey, Suffix: ModelSuffixOverride{Dialect: suffix.DialectOverride(), Raw: suffix.Raw},
			BuildRosetta: func() *rosetta.ChatRequest {
				request := &rosetta.ChatRequest{Model: model, MaxOutputTokens: max(envelope.MaxOutputTokens, envelope.MaxCompletionTokens, envelope.MaxTokens), Store: envelope.Store}
				if envelope.Reasoning != nil && envelope.Reasoning.Effort != "" {
					request.Thinking = &rosetta.ThinkingConfig{EffortRaw: envelope.Reasoning.Effort}
				}
				return request
			},
		}
		if envelope.Reasoning != nil {
			typed.RawEffort = envelope.Reasoning.Effort
			typed.ThinkingOff = typed.RawEffort == "none"
		}
	}
	typed.Native = &NativeRequest{Protocol: source, Fields: object, Compact: compact, DecodeError: decodeErr,
		InputBytes: int64(len(body)), CompactionRefs: compactRefs}
	return typed, nil
}

// nativeRequestEnvelope 是 native 路径在协议无关层还需要读的少量控制字段。
type nativeRequestEnvelope struct {
	Model              string `json:"model"`
	Stream             bool   `json:"stream"`
	Store              *bool  `json:"store"`
	PreviousResponseID string `json:"previous_response_id"`
	CacheKey           string `json:"prompt_cache_key"`
	Reasoning          *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	MaxTokens           int  `json:"max_tokens"`
	MaxCompletionTokens int  `json:"max_completion_tokens"`
	MaxOutputTokens     int  `json:"max_output_tokens"`
	Background          bool `json:"background"`
	N                   int  `json:"n"`
}

// decodeRawFields 把顶层对象里几个已知字段解到 dst。
//
// 与 json.Unmarshal(body, dst) 的语义差异只有一个：未知字段本来就不会
// 被填充，这里同样忽略。字段类型错误仍然返回错误（保持原来的 400），
// 因为那说明客户端把 model 写成了数字之类，静默忽略会让路由走空。
func decodeRawFields(object map[string]json.RawMessage, dst *nativeRequestEnvelope) error {
	decode := func(key string, v any) error {
		raw := object[key]
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			return nil
		}
		if err := json.Unmarshal(raw, v); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		return nil
	}
	if err := decode("model", &dst.Model); err != nil {
		return err
	}
	if err := decode("stream", &dst.Stream); err != nil {
		return err
	}
	if err := decode("store", &dst.Store); err != nil {
		return err
	}
	if err := decode("previous_response_id", &dst.PreviousResponseID); err != nil {
		return err
	}
	if err := decode("prompt_cache_key", &dst.CacheKey); err != nil {
		return err
	}
	if err := decode("reasoning", &dst.Reasoning); err != nil {
		return err
	}
	if err := decode("max_tokens", &dst.MaxTokens); err != nil {
		return err
	}
	if err := decode("max_completion_tokens", &dst.MaxCompletionTokens); err != nil {
		return err
	}
	if err := decode("max_output_tokens", &dst.MaxOutputTokens); err != nil {
		return err
	}
	if err := decode("background", &dst.Background); err != nil {
		return err
	}
	return decode("n", &dst.N)
}

type NativeRequest struct {
	Protocol       string
	Fields         map[string]json.RawMessage
	Compact        bool
	DecodeError    error
	InputBytes     int64
	CompactionRefs []string
}

type nativeResponseItem struct {
	Type      string `json:"type"`
	Encrypted string `json:"encrypted_content"`
}

func (item nativeResponseItem) digest() string {
	digest := sha256.Sum256([]byte(item.Encrypted))
	return hex.EncodeToString(digest[:])
}

func NativeCompactionRefs(output json.RawMessage) []string {
	var items []nativeResponseItem
	if json.Unmarshal(output, &items) != nil {
		return nil
	}
	var refs []string
	for _, item := range items {
		if (item.Type == "compaction" || item.Type == "compaction_summary") && item.Encrypted != "" {
			refs = append(refs, item.digest())
			if len(refs) == 32 {
				break
			}
		}
	}
	return refs
}

func (request *Request) UseNative(model *routing.UpstreamModel, wire string) bool {
	native := request.Native
	if native == nil || native.Protocol != wire {
		return false
	}
	if native.Compact {
		return wire == protocol.Response && model.NativeResponsesCompact
	}
	if !(model.NativeProtocol || model.NativeResponsesCompact && len(native.CompactionRefs) != 0) || request.Suffix.Raw != "" {
		return false
	}
	resolved, _ := dialect.Resolve(model.ThinkingDialect, model.ModelID)
	for _, field := range []string{"thinking", "reasoning", "reasoning_effort", "enable_thinking", "output_config"} {
		if wire == protocol.Response && field == "reasoning" {
			continue
		}
		if len(native.Fields[field]) != 0 && (model.SupportsThinking != nil || resolved != dialect.Passthrough || model.CanDisableThinking != nil || len(model.EffortLevels) != 0) {
			return false
		}
	}
	return true
}

func (request *Request) PatchNativeResponsesThinking(fields map[string]json.RawMessage, prepared *rosetta.ChatRequest, model *routing.UpstreamModel) {
	if request.Native.Compact || len(fields["reasoning"]) == 0 {
		return
	}
	if model.SupportsThinking != nil && !*model.SupportsThinking {
		delete(fields, "reasoning")
		return
	}
	level := request.wireLevel(prepared)
	value := string(level)
	if prepared.Thinking != nil && prepared.Thinking.EffortRaw != "" {
		value = prepared.Thinking.EffortRaw
	}
	if value == "" || value == request.RawEffort {
		return
	}
	var reasoning map[string]json.RawMessage
	if json.Unmarshal(fields["reasoning"], &reasoning) == nil && reasoning != nil {
		reasoning["effort"], _ = json.Marshal(value)
		fields["reasoning"], _ = json.Marshal(reasoning)
	}
}

func PatchNativeKimiTools(fields map[string]json.RawMessage, wire string) {
	var tools []json.RawMessage
	if json.Unmarshal(fields["tools"], &tools) != nil {
		return
	}
	changed := false
	for index, raw := range tools {
		if replacement := patchNativeKimiTool(raw, wire, 0); replacement != nil {
			tools[index], changed = replacement, true
		}
	}
	if changed {
		fields["tools"], _ = json.Marshal(tools)
	}
}

func patchNativeKimiTool(raw json.RawMessage, wire string, depth int) json.RawMessage {
	if depth >= 16 {
		return nil
	}
	var tool map[string]json.RawMessage
	if json.Unmarshal(raw, &tool) != nil || tool == nil {
		return nil
	}
	var kind string
	_ = json.Unmarshal(tool["type"], &kind)
	if wire == protocol.Response && kind == "namespace" {
		var inner []json.RawMessage
		if json.Unmarshal(tool["tools"], &inner) != nil {
			return nil
		}
		changed := false
		for index, entry := range inner {
			if replacement := patchNativeKimiTool(entry, wire, depth+1); replacement != nil {
				inner[index], changed = replacement, true
			}
		}
		if !changed {
			return nil
		}
		tool["tools"], _ = json.Marshal(inner)
	} else {
		if kind != "function" && !(wire == protocol.Anthropic && (kind == "" || kind == "custom")) {
			return nil
		}
		container, key := tool, "parameters"
		switch wire {
		case protocol.Chat:
			container = nil
			if json.Unmarshal(tool["function"], &container) != nil || container == nil {
				return nil
			}
		case protocol.Anthropic:
			key = "input_schema"
		}
		patched := dialect.KimiToolSchema(container[key])
		if bytes.Equal(patched, container[key]) {
			return nil
		}
		container[key] = patched
		if wire == protocol.Chat {
			tool["function"], _ = json.Marshal(container)
		}
	}
	result, _ := json.Marshal(tool)
	return result
}
