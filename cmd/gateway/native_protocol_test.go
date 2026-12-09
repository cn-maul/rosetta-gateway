package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/ingress"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
)

func TestNativeChatAndMessagesPreserveExtensions(t *testing.T) {
	for _, test := range []struct {
		name, path, wire, request, response string
		codec                               ingress.Codec
		inputTokens                         int64
	}{
		{"chat", "/v1/chat/completions", "chat", `{"model":"flash","messages":[{"role":"user","content":"hi"}],"vendor_option":{"keep":true}}`, `{"id":"chat_native","model":"test-model","choices":[{"message":{"role":"assistant","content":"hello","vendor_metadata":{"keep":true}}}],"usage":{"prompt_tokens":8,"completion_tokens":2}}`, ingress.NewOpenAIChat(), 8},
		{"messages", "/v1/messages", "anthropic", `{"model":"flash","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"vendor_option":{"keep":true}}`, `{"id":"msg_native","model":"test-model","content":[{"type":"vendor_metadata","keep":true}],"usage":{"input_tokens":4,"cache_read_input_tokens":3,"cache_creation_input_tokens":1,"output_tokens":2}}`, ingress.NewAnthropicMessages(), 8},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := newFakeUpstream(t, func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != test.path {
					t.Errorf("path: %s", request.URL.Path)
				}
				if test.wire == "anthropic" && (request.Header.Get("x-api-key") != "sk-test" || request.Header.Get("Authorization") != "") {
					t.Error("Messages did not use the upstream x-api-key")
				}
				fmt.Fprint(writer, test.response)
			})
			handler, db, _ := buildHarnessProtocolsFull(t, []harnessChain{{slug: "test", url: upstream.URL(), protocol: test.wire, native: true}}, false, test.codec)
			response := e2ePost(handler, test.path, testAccessKey, test.request)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"vendor_metadata"`) || !strings.Contains(response.Body.String(), `"model":"flash"`) || !strings.Contains(upstream.LastBody(), `"vendor_option":{"keep":true}`) {
				t.Fatalf("native response %d: %s; upstream %s", response.Code, response.Body, upstream.LastBody())
			}
			rows := e2eWaitUsageCount(t, db, "k1", 1)
			if rows[0].TotalTokens != test.inputTokens+2 {
				t.Fatalf("native usage: %+v", rows[0])
			}
		})
	}
}

func TestNativeResponsesPreserveItemsAndContinueAfterSwitch(t *testing.T) {
	first := newFakeUpstream(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") == "Bearer "+testAccessKey {
			t.Error("gateway access key sent upstream")
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_native\",\"model\":\"first-model\"}}\n\n")
		fmt.Fprint(writer, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"opaque\"}}\n\n")
		fmt.Fprint(writer, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_native\",\"model\":\"first-model\",\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n")
	})
	second := newFakeUpstream(t, replyOK("wrong target"))
	chain := []harnessChain{{slug: "first", url: first.URL(), protocol: "response", native: true}, {slug: "second", url: second.URL()}}
	handler, db, pool := buildHarnessProtocolsFull(t, chain, false, ingress.NewResponses())
	body := `{"model":"flash","stream":true,"input":"hi","tools":[{"type":"web_search"}]}`
	response := e2ePost(handler, "/v1/responses", testAccessKey, body)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"encrypted_content":"opaque"`) || !strings.Contains(response.Body.String(), `"model":"flash"`) || strings.Contains(response.Body.String(), `"first-model"`) {
		t.Fatalf("native stream status=%d body=%s", response.Code, response.Body)
	}
	rows := e2eWaitUsageCount(t, db, "k1", 1)
	if rows[0].TotalTokens != 8 {
		t.Fatalf("native stream usage: %+v", rows[0])
	}
	updated := *snapshot.Get()
	graph := harnessRouteGraph(chain, false)
	graph.Routes[0].PreferredModelID = "second/m"
	graph.Providers[0].Endpoint = " " + first.URL() + " "
	updated.Routes = routing.Compile(graph)
	snapshot.Swap(&updated)
	response = e2ePost(handler, "/v1/responses", testAccessKey, `{"model":"flash","stream":true,"input":"next","previous_response_id":"resp_native","tools":[{"type":"web_search"}]}`)
	if response.Code != http.StatusOK || first.Count() != 2 || second.Count() != 0 {
		t.Fatalf("continuation status=%d calls=%d/%d body=%s", response.Code, first.Count(), second.Count(), response.Body)
	}
	for _, call := range first.Calls() {
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(call.Body), &body); err != nil {
			t.Fatal(err)
		}
		if string(body["model"]) != `"first-model"` || string(body["tools"]) != `[{"type":"web_search"}]` {
			t.Fatalf("upstream native request changed: %s %s", body["model"], body["tools"])
		}
	}
	if !strings.Contains(first.LastBody(), `"previous_response_id":"resp_native"`) {
		t.Fatalf("continuation not forwarded: %s", first.LastBody())
	}
	response = e2ePost(handler, "/v1/responses", testAccessKey, `{"model":"flash","input":"next","previous_response_id":"other"}`)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "previous_response_not_found") || first.Count() != 2 {
		t.Fatalf("unknown continuation status=%d calls=%d body=%s", response.Code, first.Count(), response.Body)
	}
	updatedConfig := config.Default()
	updatedConfig.Bootstrap.Providers = []config.BootstrapProvider{{
		Slug: "first", Protocol: "response", Endpoint: second.URL(),
		Credentials: []config.BootstrapCredential{{Label: "k", APIKey: "sk-first"}},
	}}
	if err := pool.BuildFromConfig(updatedConfig); err != nil {
		t.Fatal(err)
	}
	mixed := *snapshot.Get()
	mixed.Clients = pool.ClientView()
	snapshot.Swap(&mixed)
	response = e2ePost(handler, "/v1/responses", testAccessKey, `{"model":"flash","input":"next","previous_response_id":"resp_native"}`)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "previous_response_not_found") || first.Count() != 2 || second.Count() != 0 {
		t.Fatalf("changed connection status=%d calls=%d/%d body=%s", response.Code, first.Count(), second.Count(), response.Body)
	}
}

func TestNativeResponsesCompactionRequiresEnabledTarget(t *testing.T) {
	upstream := newFakeUpstream(t, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/responses/compact":
			fmt.Fprint(writer, `{"id":"resp_compacted","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":8,"output_tokens":2}}`)
		case "/v1/responses":
			fmt.Fprint(writer, responsesJSON("resp_replay", "replayed"))
		default:
			t.Errorf("unexpected path %q", request.URL.Path)
		}
	})
	backup := newFakeUpstream(t, replyOK("wrong target"))
	chain := []harnessChain{{slug: "compact", url: upstream.URL(), protocol: "response", compact: true}, {slug: "backup", url: backup.URL()}}
	handler, db, _ := buildHarnessProtocolsFull(t, chain, false, nil)
	body := `{"model":"flash","input":[{"role":"user","content":"hi"}]}`
	response := e2ePost(handler, "/v1/responses/compact", testAccessKey, body)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"object":"response.compaction"`) {
		t.Fatalf("compaction status=%d body=%s", response.Code, response.Body)
	}
	rows := e2eWaitUsageCount(t, db, "k1", 1)
	if rows[0].TotalTokens != 10 {
		t.Fatalf("compaction usage: %+v", rows[0])
	}
	updated := *snapshot.Get()
	graph := harnessRouteGraph(chain, false)
	graph.Routes[0].PreferredModelID = "backup/m"
	updated.Routes = routing.Compile(graph)
	snapshot.Swap(&updated)
	replay := `{"model":"flash","input":[{"type":"compaction","encrypted_content":"opaque"},{"role":"user","content":"next"}]}`
	response = e2ePost(handler, "/v1/responses", testAccessKey, replay)
	if response.Code != http.StatusOK || upstream.Count() != 2 || backup.Count() != 0 || !strings.Contains(upstream.LastBody(), `"encrypted_content":"opaque"`) {
		t.Fatalf("compaction replay status=%d calls=%d/%d body=%s", response.Code, upstream.Count(), backup.Count(), response.Body)
	}
	response = e2ePost(handler, "/v1/responses", testAccessKey, strings.Replace(replay, "opaque", "unbound", 1))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "compaction_not_found") || upstream.Count() != 2 || backup.Count() != 0 {
		t.Fatalf("unbound compaction status=%d calls=%d/%d body=%s", response.Code, upstream.Count(), backup.Count(), response.Body)
	}
	updated = *snapshot.Get()
	chain[0].compact = false
	updated.Routes = routing.Compile(harnessRouteGraph(chain, false))
	snapshot.Swap(&updated)
	response = e2ePost(handler, "/v1/responses/compact", testAccessKey, body)
	if response.Code != http.StatusBadRequest || upstream.Count() != 2 {
		t.Fatalf("disabled compaction status=%d calls=%d body=%s", response.Code, upstream.Count(), response.Body)
	}
}
