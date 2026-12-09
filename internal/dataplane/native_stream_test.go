package dataplane

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
)

// newTestNativeStream 构造一个只依赖内存输入的 nativeStream。
func newTestNativeStream(input, wire, alias string) *nativeStream {
	scanner := bufio.NewScanner(strings.NewReader(input))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	return &nativeStream{scanner: scanner, wire: wire, alias: alias}
}

// nextFrame 读出下一帧，返回复制后的 Raw（避免调用方持有被复用的缓冲）。
func nextFrame(t *testing.T, stream *nativeStream) (string, rosettaEvent) {
	t.Helper()
	if !stream.Next() {
		t.Fatalf("Next() = false, err = %v", stream.Err())
	}
	event := stream.Event()
	return string(event.Raw), rosettaEvent{Type: event.Type, Text: event.Text, ID: event.ID}
}

// rosettaEvent 是测试里只关心的字段副本。
type rosettaEvent struct {
	Type rosetta.EventType
	Text string
	ID   string
}

func TestNativeStream_SingleLineDeltaReusesOriginalBytes(t *testing.T) {
	stream := newTestNativeStream(
		"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n",
		protocol.Response, "public-model")

	raw, event := nextFrame(t, stream)
	if event.Text != "hi" {
		t.Fatalf("text = %q, want hi", event.Text)
	}
	// 单行且无 model 改写：必须原样复用上游字节，只在前后补 event/data 前缀。
	if want := "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n"; raw != want {
		t.Fatalf("raw frame changed:\n got %q\nwant %q", raw, want)
	}
}

// 上游把一段 JSON 拆成多个 data: 行时，必须重新编码成**单行** data 帧。
// 否则 appendSSEFrame 只给第一行加前缀，下游只能解析到半截 JSON。
func TestNativeStream_MultiLineDataIsReencodedToSingleLine(t *testing.T) {
	stream := newTestNativeStream(
		"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta",`+"\n"+
			`data: "delta":"hi"}`+"\n\n",
		protocol.Response, "public-model")

	raw, event := nextFrame(t, stream)
	if event.Text != "hi" {
		t.Fatalf("text = %q, want hi", event.Text)
	}
	// 帧内只应有 event 行 + 一行 data + 空行。
	if got := strings.Count(raw, "\n"); got != 3 {
		t.Fatalf("frame must stay single-line data, got %d newlines: %q", got, raw)
	}
	payload := strings.TrimPrefix(raw, "event: response.output_text.delta\ndata: ")
	payload = strings.TrimSuffix(payload, "\n\n")
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &object); err != nil {
		t.Fatalf("re-encoded payload is not valid JSON: %v (%q)", err, payload)
	}
}

// model 别名必须同时改写顶层与 response/message 内嵌对象。
func TestNativeStream_AliasesNestedModel(t *testing.T) {
	stream := newTestNativeStream(
		"event: response.created\n"+
			`data: {"type":"response.created","model":"upstream-model","response":{"id":"r1","model":"upstream-model"}}`+"\n\n",
		protocol.Response, "public-model")

	raw, event := nextFrame(t, stream)
	if event.ID != "r1" {
		t.Fatalf("event id = %q, want r1", event.ID)
	}
	if strings.Contains(raw, "upstream-model") {
		t.Fatalf("upstream model leaked into downstream frame: %q", raw)
	}
	if got := strings.Count(raw, `"model":"public-model"`); got != 2 {
		t.Fatalf("both top-level and nested model must be aliased, got %d in %q", got, raw)
	}
}

// 帧缓冲跨帧复用：后一帧不能覆盖前一帧已经交出去的 Raw。
func TestNativeStream_FrameBuffersDoNotAliasAcrossFrames(t *testing.T) {
	stream := newTestNativeStream(
		"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","delta":"first"}`+"\n\n"+
			"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","delta":"second"}`+"\n\n",
		protocol.Response, "public-model")

	first, _ := nextFrame(t, stream)
	second, _ := nextFrame(t, stream)
	if !strings.Contains(first, `"first"`) {
		t.Fatalf("first frame mutated after second Next(): %q", first)
	}
	if !strings.Contains(second, `"second"`) {
		t.Fatalf("second frame = %q", second)
	}
}

// 空 delta 帧（只带签名的 thinking 收尾、首帧的 role）不能宣告 TextDelta，
// 否则「上游给了终止事件却零内容」的判定会失效；但 Raw 必须照常透传。
func TestNativeStream_EmptyDeltaIsForwardedButNotTextDelta(t *testing.T) {
	stream := newTestNativeStream(
		"event: content_block_delta\n"+
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`+"\n\n",
		protocol.Anthropic, "public-model")

	raw, event := nextFrame(t, stream)
	if event.Type == rosetta.EventTextDelta {
		t.Fatalf("signature-only frame must not be classified as text delta (text = %q)", event.Text)
	}
	if !strings.Contains(raw, `"signature_delta"`) {
		t.Fatalf("raw frame must still be forwarded verbatim: %q", raw)
	}
}
