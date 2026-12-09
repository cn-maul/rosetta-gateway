package store

import (
	"errors"
	"testing"
)

func TestProviderConnectionsNormalizeLegacyDefaults(t *testing.T) {
	ctx := t.Context()
	st := testStore(t, t.TempDir()+"/gw.db")

	create := func(id string, connections []ProviderConnection) {
		t.Helper()
		if err := st.CreateProvider(ctx, &Provider{
			ID: id, Slug: id, Name: id, Enabled: true,
			Protocol: "chat", Endpoint: "https://chat.example/v1",
			Connections: connections,
		}); err != nil {
			t.Fatal(err)
		}
	}

	create("extras", []ProviderConnection{
		{Protocol: "response", Endpoint: "https://response.example/v1"},
		{Protocol: "anthropic", Endpoint: "https://messages.example/v1"},
	})
	create("duplicate", []ProviderConnection{
		{Protocol: "chat", Endpoint: "https://stale-chat.example/v1"},
		{Protocol: "response", Endpoint: "https://response.example/v1"},
	})
	create("empty", nil)

	cases := []struct {
		id   string
		want []ProviderConnection
	}{
		{"extras", []ProviderConnection{
			{Protocol: "chat", Endpoint: "https://chat.example/v1"},
			{Protocol: "response", Endpoint: "https://response.example/v1"},
			{Protocol: "anthropic", Endpoint: "https://messages.example/v1"},
		}},
		{"duplicate", []ProviderConnection{
			{Protocol: "chat", Endpoint: "https://chat.example/v1"},
			{Protocol: "response", Endpoint: "https://response.example/v1"},
		}},
		{"empty", []ProviderConnection{
			{Protocol: "chat", Endpoint: "https://chat.example/v1"},
		}},
	}
	for _, tc := range cases {
		provider, err := st.GetProvider(ctx, tc.id)
		if err != nil {
			t.Fatalf("%s: %v", tc.id, err)
		}
		if provider == nil || len(provider.Connections) != len(tc.want) {
			t.Fatalf("%s: connections = %+v", tc.id, provider)
		}
		for index, want := range tc.want {
			if provider.Connections[index] != want {
				t.Fatalf("%s[%d] = %+v, want %+v", tc.id, index, provider.Connections[index], want)
			}
		}
	}
}

func TestModelConnectionValidationAcceptsLegacyDefault(t *testing.T) {
	ctx := t.Context()
	st := testStore(t, t.TempDir()+"/gw.db")

	if err := st.CreateProvider(ctx, &Provider{
		ID: "legacy", Slug: "legacy", Name: "legacy", Enabled: true,
		Protocol: "response", Endpoint: "https://response.example/v1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUpstreamModel(ctx, &UpstreamModel{
		ID: "m1", ProviderID: "legacy", ModelID: "gpt-demo",
		ConnectionProtocol: "response",
	}); err != nil {
		t.Fatalf("explicitly selecting the legacy default connection: %v", err)
	}
	if err := st.CreateUpstreamModel(ctx, &UpstreamModel{
		ID: "m2", ProviderID: "legacy", ModelID: "gpt-demo",
		ConnectionProtocol: "chat",
	}); !errors.Is(err, ErrProviderConnectionMissing) {
		t.Fatalf("unconfigured connection error = %v, want %v", err, ErrProviderConnectionMissing)
	}
}
