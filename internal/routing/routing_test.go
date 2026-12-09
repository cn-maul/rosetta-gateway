package routing

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/effort"
)

func testGraph() Graph {
	return Graph{
		Providers: []ProviderRef{{ID: "pA", Slug: "alpha", Enabled: true}, {ID: "pB", Slug: "beta", Enabled: true}},
		Models: []UpstreamModel{
			{ID: "mA", ProviderID: "pA", ModelID: "alpha-chat", MaxOutputTokens: 1024},
			{ID: "mB", ProviderID: "pB", ModelID: "beta-chat", MaxOutputTokens: 4096},
		},
		Routes: []Route{{ID: "r1", PublicName: "flash", ProviderID: "pA", UpstreamModelID: "mA", Enabled: true, FailoverEnabled: true}},
		Targets: []Target{
			{ID: "t1", RouteID: "r1", ProviderID: "pB", UpstreamModelID: "mB", Position: 1, Enabled: true},
			{ID: "t0", RouteID: "r1", ProviderID: "pA", UpstreamModelID: "mA", Position: 0, Enabled: true},
		},
	}
}

func TestResolveCandidateOrder(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		edit  func(*Graph)
		ids   []string
		limit int
	}{
		{name: "legacy route without targets", edit: func(graph *Graph) { graph.Targets = nil }, ids: []string{"r1#synth"}, limit: 1024},
		{name: "stable order by position", ids: []string{"t0", "t1"}, limit: 4096},
		{name: "preferred model", edit: func(graph *Graph) { graph.Routes[0].PreferredModelID = "mB" }, ids: []string{"t1", "t0"}, limit: 4096},
		{name: "disabled target", edit: func(graph *Graph) { graph.Targets[1].Enabled = false }, ids: []string{"t1"}, limit: 4096},
		{name: "disabled provider", edit: func(graph *Graph) { graph.Providers[1].Enabled = false }, ids: []string{"t0"}, limit: 1024},
		{name: "mismatched provider and model", edit: func(graph *Graph) { graph.Targets[0].UpstreamModelID = "mA" }, ids: []string{"t0"}, limit: 1024},
		{name: "no available target", edit: func(graph *Graph) {
			for index := range graph.Targets {
				graph.Targets[index].Enabled = false
			}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			graph := testGraph()
			if testCase.edit != nil {
				testCase.edit(&graph)
			}
			resolution, err := Compile(graph).Resolve("flash")
			if len(testCase.ids) == 0 {
				if err != ErrModelNotFound {
					t.Fatalf("resolve: %v, want model not found", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]string, 0, resolution.Len())
			for position := range resolution.Len() {
				ids = append(ids, resolution.Candidate(position).TargetID)
			}
			if !slices.Equal(ids, testCase.ids) || resolution.MaxOutputTokens() != testCase.limit {
				t.Fatalf("targets %v, limit %d, want %v, %d", ids, resolution.MaxOutputTokens(), testCase.ids, testCase.limit)
			}
		})
	}
}

func TestResolveNamedRouteShadowsDirectName(t *testing.T) {
	graph := testGraph()
	name := "beta/beta-chat"
	resolution, err := Compile(graph).Resolve(name)
	if err != nil || resolution.Len() != 1 || resolution.Candidate(0).UpstreamModel.ID != "mB" {
		t.Fatalf("direct resolution = %+v, %v", resolution, err)
	}
	graph.Routes[0].PublicName = name
	resolution, err = Compile(graph).Resolve(name)
	if err != nil || resolution.Route.ID != "r1" || resolution.Candidate(0).UpstreamModel.ID != "mA" {
		t.Fatalf("named resolution = %+v, %v", resolution, err)
	}
	for index := range graph.Targets {
		graph.Targets[index].Enabled = false
	}
	if _, err := Compile(graph).Resolve(name); err != ErrModelNotFound {
		t.Fatalf("empty route was bypassed: %v", err)
	}
	graph.Routes[0].Enabled = false
	if _, err := Compile(graph).Resolve(name); err != ErrModelNotFound {
		t.Fatalf("disabled route was bypassed: %v", err)
	}
}

func TestCompileSeparatesProviderIDAndSlug(t *testing.T) {
	graph := testGraph()
	graph.Providers[1].Slug = graph.Providers[0].ID
	index := Compile(graph)
	for name, want := range map[string]string{"flash": "mA", "alpha/alpha-chat": "mA", "pA/beta-chat": "mB"} {
		resolution, err := index.Resolve(name)
		if err != nil || resolution.Candidate(0).UpstreamModel.ID != want {
			t.Errorf("%s = %+v, %v, want %s", name, resolution, err, want)
		}
	}
}

func TestCompileOwnsConfiguration(t *testing.T) {
	graph := testGraph()
	supportsThinking := true
	graph.Models[0].SupportsThinking = &supportsThinking
	graph.Models[0].EffortLevels = []effort.Level{effort.Low}
	index := Compile(graph)
	graph.Providers[0].Enabled = false
	graph.Models[0].EffortLevels[0] = effort.High
	supportsThinking = false
	graph.Routes[0].Enabled = false
	index.ListRoutes()[0].PublicName = "changed"
	resolution, err := index.Resolve("flash")
	if err != nil {
		t.Fatal(err)
	}
	candidate := resolution.Candidate(0)
	if !*candidate.UpstreamModel.SupportsThinking || candidate.UpstreamModel.EffortLevels[0] != effort.Low || !candidate.Provider.Enabled {
		t.Fatalf("compiled candidate changed with source graph: %+v", candidate)
	}
}

func TestRouteIndexConcurrentSnapshotReplacement(t *testing.T) {
	graph := testGraph()
	initial := Compile(graph)
	graph.Routes[0].PreferredModelID = "mB"
	replacement := Compile(graph)
	var current atomic.Pointer[RouteIndex]
	current.Store(initial)
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 1000 {
				resolution, err := current.Load().Resolve("flash")
				if err != nil || resolution.Len() != 2 {
					t.Errorf("incomplete resolution: %v, %v", resolution, err)
					return
				}
				want := "mA"
				if resolution.Route.PreferredModelID != "" {
					want = resolution.Route.PreferredModelID
				}
				if got := resolution.Candidate(0).UpstreamModel.ID; got != want {
					t.Errorf("first target = %s, want %s", got, want)
					return
				}
			}
		})
	}
	for range 1000 {
		current.Store(replacement)
		current.Store(initial)
	}
	readers.Wait()
}
