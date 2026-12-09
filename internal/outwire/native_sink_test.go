package outwire

import (
	"net/http/httptest"
	"testing"

	"github.com/cn-maul/rosetta"
)

// 原生透传通道里，空 delta 帧不能被算成「写过内容」。
//
// OpenAI 的流几乎每帧都有非空 choices：首帧 delta 只有 role，尾帧 delta
// 为空。若按事件类型直接置位，一条**完全空**的回答也会被判定成有内容，
// 于是 handler 里那条「流结束但零内容」的 WARN 永远不触发 —— 而它正是
// 上游异常最需要的那条线索。
func TestNativeSink_EmptyDeltasAreNotContent(t *testing.T) {
	sink := NewNativeSink(httptest.NewRecorder())

	// 首帧：只有 role。raw 必须原样透传，但不能算内容。
	sink.Event(&rosetta.Event{
		Type: rosetta.EventTextDelta,
		Raw:  []byte(`data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}`),
	})
	if sink.WroteContent() {
		t.Fatal("role-only delta must not count as content")
	}

	// 尾帧：delta 为空，只有 finish_reason。
	sink.Event(&rosetta.Event{
		Type: rosetta.EventTextDelta,
		Raw:  []byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`),
	})
	if sink.WroteContent() {
		t.Fatal("empty delta must not count as content")
	}

	// 真正的文本增量必须算内容。
	sink.Event(&rosetta.Event{Type: rosetta.EventTextDelta, Text: "hi"})
	if !sink.WroteContent() {
		t.Fatal("non-empty text delta must count as content")
	}
}
