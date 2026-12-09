package store

import (
	"testing"
)

func TestCredentialCreationKeepsEarliestDefault(t *testing.T) {
	ctx := t.Context()
	st := testStore(t, t.TempDir()+"/gw.db")
	if err := st.CreateProvider(ctx, &Provider{
		ID: "p1", Slug: "p1", Name: "p1", Enabled: true,
		Protocol: "chat", Endpoint: "https://chat.example/v1",
	}); err != nil {
		t.Fatal(err)
	}

	create := func(id string) {
		t.Helper()
		if err := st.CreateCredentialWithDefault(ctx, &Credential{
			ID: id, ProviderID: "p1", Label: id, APIKeyEnc: []byte("enc"),
			Enabled: true, Weight: 1, Status: "healthy",
		}); err != nil {
			t.Fatal(err)
		}
	}
	create("c1")
	create("c2")

	provider, err := st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if provider.DefaultCredentialID != "c1" {
		t.Fatalf("adding c2 changed default to %q, want c1", provider.DefaultCredentialID)
	}

	// 用户清空默认后，自动选择必须是「最早添加」而不是「最近启用」。
	if _, err := st.db.ExecContext(ctx,
		`UPDATE provider_credentials SET created_at = CASE id WHEN 'c1' THEN 1 ELSE 2 END WHERE provider_id = 'p1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx,
		`UPDATE providers SET default_credential_id = '' WHERE id = 'p1'`); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureProviderDefaultCredential(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	provider, err = st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if provider.DefaultCredentialID != "c1" {
		t.Fatalf("auto default = %q, want earliest c1", provider.DefaultCredentialID)
	}
}
