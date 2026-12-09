package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

func TestModelCapabilitiesUsesSelectedConnectionAndKey(t *testing.T) {
	defaultHits := 0
	defaultServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defaultHits++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"probe-model","context_length":1000}]}`)
	}))
	t.Cleanup(defaultServer.Close)

	selectedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("capability path = %q, want /v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-second" {
			t.Errorf("capability auth = %q, want selected key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{
			"id":"probe-model",
			"context_length":200000,
			"max_output_tokens":64000,
			"supports_thinking":true,
			"reasoning_supported_efforts":["low","high"]
		}]}`)
	}))
	t.Cleanup(selectedServer.Close)

	st := probeTestStore(t, defaultServer.URL+"/v1", true)
	ctx := t.Context()
	provider, err := st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	provider.Connections = []store.ProviderConnection{
		{Protocol: "chat", Endpoint: defaultServer.URL + "/v1"},
		{Protocol: "response", Endpoint: selectedServer.URL + "/v1"},
	}
	provider.Protocol = "chat"
	provider.Endpoint = provider.Connections[0].Endpoint
	if err := st.UpdateProvider(ctx, provider.ID, provider); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCredential(ctx, &store.Credential{
		ID: "c2", ProviderID: "p1", Label: "second",
		APIKeyEnc: encryptTestCredential(t, "sk-second"), Enabled: true, Weight: 1, Status: "healthy",
	}); err != nil {
		t.Fatal(err)
	}
	model, err := st.GetUpstreamModel(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	model.ConnectionProtocol = "response"
	model.CredentialID = "c2"
	if err := st.UpdateUpstreamModel(ctx, model.ID, model); err != nil {
		t.Fatal(err)
	}

	handler := NewModelHandler(st, testCredentialKey, config.Default())
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/admin/api/models/m1/capabilities",
		strings.NewReader(`{"model_id":"probe-model","connection_protocol":"response","credential_id":"c2"}`))
	request.Header.Set("Content-Type", "application/json")
	handler.Capabilities(recorder, request, "m1")

	var response modelCapabilityResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode %s: %v", recorder.Body, err)
	}
	if recorder.Code != http.StatusOK || response.Status != "ok" {
		t.Fatalf("capabilities = %d %+v", recorder.Code, response)
	}
	if response.ContextWindow != 200000 || response.MaxOutputTokens != 64000 {
		t.Fatalf("capacity = %d/%d, want selected connection values", response.ContextWindow, response.MaxOutputTokens)
	}
	if response.EffortLevels != "low,high" || response.SupportsThinking == nil || !*response.SupportsThinking {
		t.Fatalf("thinking = %q / %v, want low,high / true", response.EffortLevels, response.SupportsThinking)
	}
	if defaultHits != 0 {
		t.Fatalf("default connection was queried %d times; selected connection must be used", defaultHits)
	}
}
