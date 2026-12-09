package dataplane

import (
	"log/slog"
	"slices"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/ingress"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/routing"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

func TestSelectAttemptCandidates(t *testing.T) {
	graph := routing.Graph{
		Routes: []routing.Route{{ID: "route", PublicName: "public", Enabled: true}},
	}
	for position, name := range []string{"first", "second", "third", "fourth"} {
		graph.Providers = append(graph.Providers, routing.ProviderRef{
			ID: name, Slug: name, Endpoint: "https://" + name + ".example", Protocol: "auto", Enabled: true,
		})
		graph.Models = append(graph.Models, routing.UpstreamModel{ID: name, ProviderID: name, ModelID: name + "-model"})
		graph.Targets = append(graph.Targets, routing.Target{
			ID: name, RouteID: "route", ProviderID: name, UpstreamModelID: name, Position: position, Enabled: true,
		})
	}
	binding := continuationBinding{targetID: "second", providerID: "second", endpoint: "https://second.example", modelID: "second-model"}
	wrongEndpoint := binding
	wrongEndpoint.endpoint = "https://old.example"
	tests := []struct {
		name       string
		failover   bool
		limit      int
		cooling    []string
		format     string
		previous   string
		binding    continuationBinding
		bound      bool
		secondWire string
		want       []string
	}{
		{name: "head only", limit: 3, want: []string{"first"}},
		{name: "budget caps healthy chain", failover: true, limit: 2, want: []string{"first", "second"}},
		{name: "scan beyond cooling prefix", failover: true, limit: 2, cooling: []string{"first", "second"}, want: []string{"third", "fourth"}},
		{name: "healthy tail excludes cooling prefix", failover: true, limit: 2, cooling: []string{"first", "second", "third"}, want: []string{"fourth"}},
		{name: "all cooling keeps compatible chain order", failover: true, limit: 2, format: "json_object", cooling: []string{"first", "second", "third", "fourth"}, want: []string{"second", "third"}},
		{name: "json object skips detected Anthropic", failover: true, limit: 2, format: "json_object", want: []string{"second", "third"}},
		{name: "json schema retains Anthropic", failover: true, limit: 2, format: "json_schema", want: []string{"first", "second"}},
		{name: "incompatible head with failover disabled", limit: 2, format: "json_object"},
		{name: "bound target bypasses attempt budget and cooling filter", failover: true, limit: 1, cooling: []string{"second"}, previous: "resp_test", binding: binding, bound: true, want: []string{"second"}},
		{name: "binding survives a change of preferred target", limit: 2, previous: "resp_test", binding: binding, bound: true, want: []string{"second"}},
		{name: "missing binding", failover: true, limit: 2, previous: "resp_test"},
		{name: "endpoint changed", failover: true, limit: 2, previous: "resp_test", binding: wrongEndpoint, bound: true},
		{name: "resolved protocol changed", failover: true, limit: 2, previous: "resp_test", binding: binding, bound: true, secondWire: protocol.Chat},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			graph.Routes[0].FailoverEnabled = test.failover
			resolution, err := routing.Compile(graph).Resolve("public")
			if err != nil {
				t.Fatal(err)
			}
			secondWire := test.secondWire
			if secondWire == "" {
				secondWire = protocol.Response
			}
			pool := upstream.NewPool(slog.New(slog.DiscardHandler))
			clients := pool.Install(map[string]*upstream.ProviderEntry{
				"first":  {Protocol: protocol.Anthropic},
				"second": {Protocol: secondWire},
				"third":  {Protocol: protocol.Chat},
				"fourth": {Protocol: protocol.Chat},
			}, upstream.LiveTargets{})
			for _, target := range test.cooling {
				pool.RecordTargetFailure(target, 0, 1)
			}
			handler := &Handler{pool: pool}
			request := &ingress.Request{OutputFormat: test.format, PreviousResponseID: test.previous}
			var scratch [4]routing.Candidate
			candidates := handler.selectAttemptCandidates(scratch[:0], resolution, clients, request, test.binding, test.bound, test.limit)
			var names []string
			for _, candidate := range candidates {
				names = append(names, candidate.TargetID)
			}
			if !slices.Equal(names, test.want) {
				t.Fatalf("target order = %v, want %v", names, test.want)
			}
		})
	}
}
