package outwire

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cn-maul/rosetta"
)

// 上游元信息必须透传到 OpenAI chat 响应。
//
// system_fingerprint / service_tier / logprobs 都是 rosetta 已经解析好的
// 字段（ChatResponse 上的注释明确写了「so a gateway can forward it rather
// than silently dropping it」）。网关此前没有对应字段，读一次就丢 ——
// 这三项恰好是「客户端显式要了却拿不到、且没有任何报错」的那一类。
func TestWriteNonStreamResponse_ForwardsUpstreamMetadata(t *testing.T) {
	logprobs := json.RawMessage(`{"content":[{"token":"OK","logprob":-0.1,"bytes":[79,75],"top_logprobs":[]}]}`)
	resp := &rosetta.ChatResponse{
		ID:                "up-1",
		Model:             "upstream-model",
		Content:           []rosetta.Block{{Type: rosetta.BlockText, Text: "OK"}},
		SystemFingerprint: "fp_upstream_1",
		ServiceTier:       "flex",
		Logprobs:          logprobs,
	}

	rec := httptest.NewRecorder()
	WriteNonStreamResponse(rec, resp, "public-model")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var got struct {
		SystemFingerprint string `json:"system_fingerprint"`
		ServiceTier       string `json:"service_tier"`
		Choices           []struct {
			Logprobs json.RawMessage `json:"logprobs"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body: %v (%s)", err, rec.Body.String())
	}
	if got.SystemFingerprint != "fp_upstream_1" {
		t.Fatalf("system_fingerprint = %q, want fp_upstream_1", got.SystemFingerprint)
	}
	if got.ServiceTier != "flex" {
		t.Fatalf("service_tier = %q, want flex", got.ServiceTier)
	}
	if len(got.Choices) != 1 || string(got.Choices[0].Logprobs) != string(logprobs) {
		t.Fatalf("choices[0].logprobs = %s, want %s", got.Choices[0].Logprobs, logprobs)
	}
}

// 上游没有这些字段时不能凭空造出来（omitempty + 空 RawMessage）。
func TestWriteNonStreamResponse_OmitsAbsentMetadata(t *testing.T) {
	resp := &rosetta.ChatResponse{
		ID:      "up-2",
		Content: []rosetta.Block{{Type: rosetta.BlockText, Text: "OK"}},
	}

	rec := httptest.NewRecorder()
	WriteNonStreamResponse(rec, resp, "public-model")

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	for _, key := range []string{"system_fingerprint", "service_tier"} {
		if _, exists := raw[key]; exists {
			t.Fatalf("%s must be omitted when the upstream did not send it", key)
		}
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(raw["choices"], &choices); err != nil {
		t.Fatalf("decode choices: %v", err)
	}
	if _, exists := choices[0]["logprobs"]; exists {
		t.Fatal("logprobs must be omitted when the upstream did not send it")
	}
}
