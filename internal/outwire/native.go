package outwire

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sync"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
)

func WriteNativeResponse(w http.ResponseWriter, body []byte, id string) NonStreamWriteResult {
	result := writeNonStreamPayload(w, body)
	result.ResponseID, result.UpstreamResponseID = id, id
	return result
}

type NativeSink struct {
	writer     http.ResponseWriter
	mu         sync.Mutex
	err        error
	terminal   bool
	wrote      bool
	responseID string
	// deadline 按需为底层连接续写截止时间，见 writeDeadlineRefresh。
	deadline writeDeadlineState
}

func NewNativeSink(writer http.ResponseWriter) *NativeSink { return &NativeSink{writer: writer} }

func (sink *NativeSink) Event(event *rosetta.Event) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if event.ID != "" {
		sink.responseID = event.ID
	}
	sink.terminal = sink.terminal || event.Type == rosetta.EventMessageEnd
	// 只看**真的带了内容**的事件。
	//
	// 原生通道把上游帧原样透传，而 OpenAI 的流几乎每帧都有非空 choices：
	// 首帧的 delta 只有 role、尾帧的 delta 为空。若按事件类型直接置位，
	// 一条**完全空**的回答也会被判成「写过内容」，于是 handler 里那条
	// 「流结束但零内容」的 WARN 永远不会触发 —— 排障线索正好在这一类
	// 上游异常上丢失。OpenAI sink 一直是按 ev.Text != "" 判的，这里对齐。
	switch event.Type {
	case rosetta.EventTextDelta, rosetta.EventThinkingDelta:
		if event.Text != "" || event.Signature != "" {
			sink.wrote = true
		}
	case rosetta.EventToolCall:
		sink.wrote = true
	}
	if len(event.Raw) != 0 {
		sink.write(event.Raw)
	}
}

func (sink *NativeSink) Finish(_ string, _ rosetta.StopReason, _ rosetta.Usage, _ bool) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.deadline.clear(sink.writer)
}

func (sink *NativeSink) Keepalive() {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !sink.terminal {
		sink.write([]byte(": keepalive\n\n"))
	}
}

func (sink *NativeSink) write(frame []byte) {
	if sink.err != nil {
		return
	}
	sink.deadline.refresh(sink.writer)
	count, err := sink.writer.Write(frame)
	if err == nil && count != len(frame) {
		err = fmt.Errorf("short downstream write: wrote %d of %d bytes", count, len(frame))
	}
	if err == nil {
		err = http.NewResponseController(sink.writer).Flush()
	}
	sink.err = err
}

func (sink *NativeSink) WroteContent() bool                       { return sink.wrote }
func (sink *NativeSink) SawTerminal() bool                        { return sink.terminal }
func (sink *NativeSink) DownstreamResponseID() string             { return sink.responseID }
func (sink *NativeSink) DownstreamResponseIDFromUpstream() string { return sink.responseID }

func (sink *NativeSink) WriteError() error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return sink.err
}

type NativeUsage struct {
	Prompt        int64 `json:"prompt_tokens"`
	Completion    int64 `json:"completion_tokens"`
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
	Total         int64 `json:"total_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	InputDetails  struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	PromptDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	OutputDetails struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	CompletionDetails struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (usage NativeUsage) Tokens(wire string) rosetta.Usage {
	input := max(usage.Input, usage.Prompt, 0)
	output := max(usage.Output, usage.Completion, 0)
	if wire == protocol.Anthropic {
		input = SumNativeTokens(SumNativeTokens(input, max(usage.CacheRead, 0)), max(usage.CacheCreation, 0))
	}
	return rosetta.Usage{
		InputTokens: input, OutputTokens: output, TotalTokens: max(usage.Total, SumNativeTokens(input, output)),
		CachedInputTokens:    max(usage.CacheRead, usage.InputDetails.Cached, usage.PromptDetails.Cached, 0),
		CachedCreationTokens: max(usage.CacheCreation, 0),
		ReasoningTokens:      max(usage.OutputDetails.Reasoning, usage.CompletionDetails.Reasoning, 0),
	}
}

func SumNativeTokens(left, right int64) int64 {
	return left + min(right, math.MaxInt64-left)
}

// NativeModelAlias 把上游返回的 model 换成对外别名，并报告是否发生了改写。
//
// 返回值让调用方能跳过「没有 model 的帧」的整对象重编码 —— 流式路径里
// 绝大多数帧都不带 model，却要为每一帧付一次 Marshal。
func NativeModelAlias(object map[string]json.RawMessage, alias string) bool {
	if _, exists := object["model"]; !exists {
		return false
	}
	encoded, err := json.Marshal(alias)
	if err != nil {
		return false
	}
	object["model"] = encoded
	return true
}
