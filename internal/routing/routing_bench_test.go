package routing

import (
	"fmt"
	"testing"
)

func benchmarkGraph(count int) Graph {
	graph := Graph{Providers: []ProviderRef{{ID: "p1", Slug: "myslug", Enabled: true}}}
	for index := range count {
		graph.Models = append(graph.Models, UpstreamModel{
			ID:         fmt.Sprintf("m%04d", index),
			ProviderID: "p1",
			ModelID:    fmt.Sprintf("model-name-%04d", index),
		})
	}
	return graph
}

// BenchmarkResolveProviderModelDirect measures lookup as the model catalog grows.
func BenchmarkResolveProviderModelDirect(b *testing.B) {
	for _, n := range []int{10, 50, 200, 1000} {
		b.Run(fmt.Sprintf("models=%d", n), func(b *testing.B) {
			index := Compile(benchmarkGraph(n))
			model := fmt.Sprintf("myslug/model-name-%04d", n-1)
			b.ResetTimer()
			b.ReportAllocs()
			for range b.N {
				if _, err := index.Resolve(model); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkResolveNamedRoute(b *testing.B) {
	for _, n := range []int{10, 200, 1000} {
		b.Run(fmt.Sprintf("models=%d", n), func(b *testing.B) {
			graph := benchmarkGraph(n)
			graph.Routes = []Route{{ID: "r1", PublicName: "flash", ProviderID: "p1", UpstreamModelID: "m0000", Enabled: true}}
			index := Compile(graph)
			b.ResetTimer()
			b.ReportAllocs()
			for range b.N {
				if _, err := index.Resolve("flash"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompile(b *testing.B) {
	for _, count := range []int{10, 200, 1000} {
		b.Run(fmt.Sprintf("models=%d", count), func(b *testing.B) {
			graph := benchmarkGraph(count)
			for offset := 0; offset+3 < count; offset += 4 {
				name := fmt.Sprintf("route-%04d", offset)
				graph.Routes = append(graph.Routes, Route{
					ID: name, PublicName: name, Enabled: true, FailoverEnabled: true,
					PreferredModelID: graph.Models[offset+3].ID,
				})
				for position := range 4 {
					model := graph.Models[offset+position]
					graph.Targets = append(graph.Targets, Target{
						ID: name + "/" + model.ID, RouteID: name, ProviderID: model.ProviderID,
						UpstreamModelID: model.ID, Position: position, Enabled: true,
					})
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				Compile(graph)
			}
		})
	}
}
