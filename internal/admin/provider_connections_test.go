package admin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

func TestProviderConnectionsShareCredentialsAndModelKeySelection(t *testing.T) {
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/chat/v1/chat/completions":
			fmt.Fprint(writer, `{"id":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"chat"},"finish_reason":"stop"}]}`)
		case "/response/v1/responses":
			if request.Header.Get("Authorization") != "Bearer sk-second" {
				t.Errorf("Responses did not use the model-selected key: %q", request.Header.Get("Authorization"))
			}
			fmt.Fprint(writer, `{"id":"resp","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"response"}]}]}`)
		case "/messages/v1/messages":
			// 直接调用与协议探测都可能走到这里；Key 选择由下面
			// SelectModelClient 返回的 credential id 精确断言。
			fmt.Fprint(writer, `{"id":"msg","type":"message","role":"assistant","content":[{"type":"text","text":"messages"}],"stop_reason":"end_turn"}`)
		default:
			t.Errorf("unexpected upstream path: %s", request.URL.Path)
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(upstreamServer.Close)
	ctx := t.Context()
	st := probeTestStore(t, upstreamServer.URL+"/chat/v1", true)
	settings := config.Default()
	providers := NewProviderHandler(st, testCredentialKey, settings)
	models := NewModelHandler(st, testCredentialKey, settings)

	provider, err := st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	provider.DefaultCredentialID = "c1"
	if err := st.UpdateProvider(ctx, provider.ID, provider); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCredential(ctx, &store.Credential{
		ID: "c2", ProviderID: "p1", Label: "second",
		APIKeyEnc: encryptTestCredential(t, "sk-second"), Enabled: true, Weight: 1, Status: "healthy",
	}); err != nil {
		t.Fatal(err)
	}

	update := func(payload string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPatch, "/providers/p1", strings.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		providers.Update(recorder, request, "p1")
		return recorder
	}
	payload := fmt.Sprintf(`{"default_credential_id":"c1","connections":[{"protocol":"chat","endpoint":%q},{"protocol":"response","endpoint":%q},{"protocol":"anthropic","endpoint":%q}]}`,
		upstreamServer.URL+"/chat/v1", upstreamServer.URL+"/response/v1", upstreamServer.URL+"/messages/v1")
	if recorder := update(payload); recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "api_key_enc") {
		t.Fatalf("save connections: %d %s", recorder.Code, recorder.Body)
	}

	responseModel := &store.UpstreamModel{
		ID: "response", ProviderID: "p1", ModelID: "responses-model",
		ConnectionProtocol: "response", CredentialID: "c2", NativeProtocol: true,
	}
	for _, model := range []*store.UpstreamModel{responseModel, {ID: "messages", ProviderID: "p1", ModelID: "messages-model", ConnectionProtocol: "anthropic"}} {
		if err := st.CreateUpstreamModel(ctx, model); err != nil {
			t.Fatal(err)
		}
	}
	if recorder := update(`{"connections":[]}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("removed all connections: %d %s", recorder.Code, recorder.Body)
	}
	if recorder := update(`{"default_credential_id":"missing"}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("foreign default credential accepted: %d %s", recorder.Code, recorder.Body)
	}

	pool := upstream.NewPool(slog.New(slog.DiscardHandler))
	if err := pool.BuildFromStore(ctx, st, testCredentialKey, settings); err != nil {
		t.Fatal(err)
	}
	view := pool.ClientView()
	for _, entry := range []struct {
		id, wire, endpoint, credential string
	}{
		{"m1", "chat", "/chat/v1", "c1"},
		{"response", "response", "/response/v1", "c2"},
		{"messages", "anthropic", "/messages/v1", "c1"},
	} {
		client, credentialID, _, err := view.SelectModelClient("probe", entry.id, entry.id, "", "", [32]byte{})
		if err != nil || client.Endpoint() != upstreamServer.URL+entry.endpoint || view.ModelProtocol("probe", entry.id) != entry.wire {
			t.Fatalf("%s connection: %v", entry.id, err)
		}
		if credentialID != entry.credential {
			t.Fatalf("%s credential = %q, want %q", entry.id, credentialID, entry.credential)
		}
		if entry.id == "response" {
			response, err := view.OpenNative(ctx, "probe", credentialID, client.Endpoint(), entry.wire, false, false, []byte(`{"model":"responses-model","input":"test"}`))
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
		} else if _, err := client.Chat(ctx, &rosetta.ChatRequest{Model: entry.id, Messages: []rosetta.Message{rosetta.User("test")}, MaxOutputTokens: 16}); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := snapshot.RebuildFromDB(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := snap.Routes.Resolve("probe/responses-model")
	if err != nil || resolved.Candidate(0).Endpoint() != upstreamServer.URL+"/response/v1" {
		t.Fatalf("routing snapshot endpoint: %v", err)
	}
	recorder := httptest.NewRecorder()
	models.TestProtocols(recorder, httptest.NewRequest(http.MethodPost, "/models/response/protocols/test", nil), responseModel.ID)
	var results []modelProtocolTestResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &results); err != nil || len(results) != 3 {
		t.Fatalf("probe response: %s (%v)", recorder.Body, err)
	}
	for _, result := range results {
		if result.Status != "ok" {
			t.Fatalf("%s probe failed: %+v", result.Protocol, result)
		}
	}

	pool.MarkCredentialCooldown("c2", time.Minute)
	if _, _, _, err := view.SelectModelClient("probe", "response", "responses-model", "", "", [32]byte{}); err == nil {
		t.Fatal("a model-selected key must not silently fall back to another key")
	}
	if _, credentialID, _, err := view.SelectModelClient("probe", "messages", "messages-model", "", "", [32]byte{}); err != nil || credentialID != "c1" {
		t.Fatalf("provider default key after c2 cooldown = %q, err=%v", credentialID, err)
	}
}
