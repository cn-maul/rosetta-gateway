package ingress

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/effort"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
)

func TestNativeResponsesUsesExistingThinkingPolicy(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"flash","input":"hi","reasoning":{"effort":"xhigh","summary":"detailed"},"tools":[{"type":"web_search"}]}`))
	decoded, err := DecodeWithNative(NewResponses(), request, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	model := &routing.UpstreamModel{ModelID: "gpt-5", NativeProtocol: true, EffortLevels: []effort.Level{effort.Low, effort.High}}
	if !decoded.UseNative(model, protocol.Response) || decoded.UseNative(model, protocol.Chat) {
		t.Fatal("native request not restricted to Responses")
	}
	prepared := decoded.BuildRosetta()
	prepared.Model = model.ModelID
	decoded.ApplyThinkingCapability(prepared, model, protocol.Response)
	decoded.ApplyProtocolThinking(prepared, model, protocol.Response)
	decoded.PatchNativeResponsesThinking(decoded.Native.Fields, prepared, model)
	if got := string(decoded.Native.Fields["reasoning"]); got != `{"effort":"high","summary":"detailed"}` {
		t.Fatalf("reasoning = %s", got)
	}
	if got := string(decoded.Native.Fields["tools"]); got != `[{"type":"web_search"}]` {
		t.Fatalf("tools = %s", got)
	}
}

func TestNativeRequestRejectsUnboundResourceReferences(t *testing.T) {
	for _, body := range []string{
		`{"model":"flash","input":"hi","conversation":"conv_foreign"}`,
		`{"model":"flash","input":[{"type":"item_reference","id":"msg_foreign"}]}`,
		`{"model":"flash","MODEL":"another","input":"hi"}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		if _, err := DecodeWithNative(NewResponses(), request, 0, false); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

func TestNativeKimiToolsPreserveNamespaceAndHostedTools(t *testing.T) {
	fields := map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"web_search"},{"type":"namespace","name":"ns","tools":[{"type":"function","name":"choose","parameters":{"enum":["a","b"]}}]}]`)}
	PatchNativeKimiTools(fields, protocol.Response)
	for _, expected := range []string{`{"type":"web_search"}`, `"type":"namespace"`, `"parameters":{"enum":["a","b"],"type":"string"}`} {
		if !strings.Contains(string(fields["tools"]), expected) {
			t.Fatalf("missing %s in %s", expected, fields["tools"])
		}
	}
}
