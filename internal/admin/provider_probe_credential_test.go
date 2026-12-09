package admin

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/crypto"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// 已保存的凭据只能探测它所属上游的已配置地址。
//
// 这条边界保护的是「凭据明文只进不出」：没有它，任意管理员会话都能让
// 服务端解密库里的上游 API Key 并发往任意主机，响应码还能当内网探针。
func TestProbeProtocols_StoredCredentialIsBoundToItsProvider(t *testing.T) {
	st := newTestStore(t)
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	h := NewProviderHandler(st, masterKey, config.Default())

	srv, recs := newProbeUpstream(t, map[string]int{
		"/v1/chat/completions": http.StatusOK,
		"/v1/responses":        http.StatusOK,
		"/v1/messages":         http.StatusOK,
	})

	ctx := context.Background()
	const providerID = "prov-probe"
	if err := st.CreateProvider(ctx, &store.Provider{
		ID: providerID, Slug: "prov-probe", Name: "probe provider",
		Protocol: "chat", Endpoint: srv.URL, Enabled: true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	encrypted, err := crypto.Encrypt([]byte("sk-stored-secret"), masterKey)
	if err != nil {
		t.Fatalf("encrypt credential: %v", err)
	}
	const credentialID = "cred-probe"
	if err := st.CreateCredential(ctx, &store.Credential{
		ID: credentialID, ProviderID: providerID, Label: "default",
		APIKeyEnc: encrypted, Enabled: true, Weight: 1, Status: "healthy",
	}); err != nil {
		t.Fatalf("create credential: %v", err)
	}

	// 1) 探测一个不属于该 provider 的地址：必须 400，且不能发出任何请求。
	rec, _ := probeProtocols(t, h, map[string]string{
		"endpoint":      "http://127.0.0.1:1",
		"credential_id": credentialID,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("foreign endpoint must be rejected, got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := len(recs.all()); got != 0 {
		t.Fatalf("rejected probe still hit the network: %d requests", got)
	}

	// 2) 探测该 provider 自己的地址：放行，并使用解密后的存量密钥。
	rec, _ = probeProtocols(t, h, map[string]string{
		"endpoint":      srv.URL,
		"credential_id": credentialID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("own endpoint should be allowed, got %d body=%s", rec.Code, rec.Body.String())
	}
	request := findByPath(recs.all(), "/v1/chat/completions")
	if request == nil {
		t.Fatalf("probe did not reach provider endpoint: %+v", recs.all())
	}
	if got := request.Header.Get("Authorization"); got != "Bearer sk-stored-secret" {
		t.Fatalf("stored credential was not used, Authorization=%q", got)
	}
}
