package routing

import (
	"cmp"
	"slices"
)

type Graph struct {
	Providers []ProviderRef
	Models    []UpstreamModel
	Routes    []Route
	Targets   []Target
}

func Compile(graph Graph) *RouteIndex {
	index := &RouteIndex{
		named:          make(map[string]Resolution, len(graph.Routes)),
		direct:         make(map[string]Resolution, len(graph.Models)),
		routes:         slices.Clone(graph.Routes),
		upstreamModels: make([]UpstreamModelRef, 0, len(graph.Models)),
	}
	providers := make(map[string]*ProviderRef, len(graph.Providers))
	providerDefs := slices.Clone(graph.Providers)
	for index := range providerDefs {
		provider := &providerDefs[index]
		providers[provider.ID] = provider
	}
	models := make(map[string]*UpstreamModel, len(graph.Models))
	modelDefs := slices.Clone(graph.Models)
	for index := range modelDefs {
		model := &modelDefs[index]
		if model.SupportsThinking != nil {
			value := *model.SupportsThinking
			model.SupportsThinking = &value
		}
		if model.CanDisableThinking != nil {
			value := *model.CanDisableThinking
			model.CanDisableThinking = &value
		}
		model.EffortLevels = slices.Clone(model.EffortLevels)
		models[model.ID] = model
	}
	directCandidates := make([]Candidate, 0, len(modelDefs))
	for modelIndex := range modelDefs {
		model := &modelDefs[modelIndex]
		provider := providers[model.ProviderID]
		if provider == nil || provider.Slug == "" {
			continue
		}
		index.upstreamModels = append(index.upstreamModels, UpstreamModelRef{
			ProviderSlug: provider.Slug, ModelID: model.ModelID, Enabled: provider.Enabled,
		})
		if provider.Enabled {
			index.native = index.native || model.NativeProtocol || model.NativeResponsesCompact
			name := provider.Slug + "/" + model.ModelID
			offset := len(directCandidates)
			directCandidates = append(directCandidates, Candidate{TargetID: name + "#synth", Provider: provider, UpstreamModel: model})
			index.direct[name] = Resolution{
				Route:           Route{PublicName: name, ProviderID: provider.ID, UpstreamModelID: model.ID, Enabled: true},
				candidates:      directCandidates[offset : offset+1 : offset+1],
				maxOutputTokens: max(0, model.MaxOutputTokens),
			}
		}
	}
	slices.SortFunc(index.routes, func(left, right Route) int {
		return cmp.Compare(left.PublicName, right.PublicName)
	})
	slices.SortFunc(index.upstreamModels, func(left, right UpstreamModelRef) int {
		if order := cmp.Compare(left.ProviderSlug, right.ProviderSlug); order != 0 {
			return order
		}
		return cmp.Compare(left.ModelID, right.ModelID)
	})

	targetsByRoute := make(map[string][]Target, len(graph.Routes))
	for _, target := range graph.Targets {
		targetsByRoute[target.RouteID] = append(targetsByRoute[target.RouteID], target)
	}
	for _, route := range index.routes {
		resolution := Resolution{Route: route}
		if route.Enabled {
			resolution.candidates = compileCandidates(route, targetsByRoute[route.ID], providers, models)
			for _, candidate := range resolution.candidates {
				resolution.maxOutputTokens = max(resolution.maxOutputTokens, candidate.UpstreamModel.MaxOutputTokens)
			}
		}
		index.named[route.PublicName] = resolution
	}
	return index
}

func compileCandidates(route Route, targets []Target, providers map[string]*ProviderRef, models map[string]*UpstreamModel) []Candidate {
	if len(targets) == 0 {
		targets = []Target{{ID: route.ID + "#synth", ProviderID: route.ProviderID, UpstreamModelID: route.UpstreamModelID, Enabled: true}}
	}
	slices.SortStableFunc(targets, func(left, right Target) int { return cmp.Compare(left.Position, right.Position) })
	candidates := make([]Candidate, 0, len(targets))
	for _, target := range targets {
		provider, model := providers[target.ProviderID], models[target.UpstreamModelID]
		if !target.Enabled || provider == nil || !provider.Enabled || model == nil || model.ProviderID != provider.ID {
			continue
		}
		candidates = append(candidates, Candidate{
			TargetID: target.ID, Provider: provider, UpstreamModel: model,
		})
	}
	if route.PreferredModelID != "" {
		index := slices.IndexFunc(candidates, func(candidate Candidate) bool {
			return candidate.UpstreamModel.ID == route.PreferredModelID
		})
		if index > 0 {
			preferred := candidates[index]
			copy(candidates[1:index+1], candidates[:index])
			candidates[0] = preferred
		}
	}
	return candidates
}
