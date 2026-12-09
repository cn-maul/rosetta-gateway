package store

import (
	"errors"
	"testing"
)

func TestProviderConnectionHealth_PersistsAndMerges(t *testing.T) {
	ctx := t.Context()
	st := testStore(t, t.TempDir()+"/gw.db")
	if err := st.CreateProvider(ctx, &Provider{
		ID: "p1", Slug: "p1", Name: "P1", Enabled: true,
		Protocol: "chat", Endpoint: "https://api.example/v1",
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	// 新上游必须读到空对象而不是 nil：前端拿到的永远是对象，
	// 不必区分「没测过」与「字段缺失」。
	provider, err := st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatalf("get provider: %v", err)
	}
	if provider.ConnectionHealth == nil || len(provider.ConnectionHealth) != 0 {
		t.Fatalf("新上游的连接健康应为空 map，实际 %#v", provider.ConnectionHealth)
	}

	// 分两次写不同协议：第二次不能把第一次的结论覆盖掉
	// （整列是 JSON 对象，不合并就会丢数据）。
	if err := st.SetProviderConnectionHealth(ctx, "p1", "chat", ConnectionHealth{
		OK: true, LatencyMs: 12, TestedAt: 1000,
	}); err != nil {
		t.Fatalf("set chat: %v", err)
	}
	if err := st.SetProviderConnectionHealth(ctx, "p1", "response", ConnectionHealth{
		OK: false, LatencyMs: 30, TestedAt: 2000, Message: "路径不存在（HTTP 404）",
	}); err != nil {
		t.Fatalf("set response: %v", err)
	}

	provider, err = st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatalf("get provider: %v", err)
	}
	if len(provider.ConnectionHealth) != 2 {
		t.Fatalf("两条协议的结论都必须保留，实际 %#v", provider.ConnectionHealth)
	}
	if chat := provider.ConnectionHealth["chat"]; !chat.OK || chat.LatencyMs != 12 || chat.TestedAt != 1000 {
		t.Fatalf("chat 结论被改写：%#v", chat)
	}
	if response := provider.ConnectionHealth["response"]; response.OK || response.Message == "" {
		t.Fatalf("response 结论被改写：%#v", response)
	}

	// 批量：同一事务一次写两条，覆盖已有的 chat、新增 anthropic、保留 response。
	if err := st.SetProviderConnectionHealthBatch(ctx, "p1", map[string]ConnectionHealth{
		"chat":      {OK: false, LatencyMs: 99, TestedAt: 3000, Message: "鉴权未通过（HTTP 401）"},
		"anthropic": {OK: true, LatencyMs: 7, TestedAt: 3000},
	}); err != nil {
		t.Fatalf("batch: %v", err)
	}
	provider, err = st.GetProvider(ctx, "p1")
	if err != nil {
		t.Fatalf("get provider: %v", err)
	}
	if got := provider.ConnectionHealth["chat"]; got.OK || got.LatencyMs != 99 {
		t.Fatalf("批量写入应覆盖 chat：%#v", got)
	}
	if got := provider.ConnectionHealth["anthropic"]; !got.OK {
		t.Fatalf("批量写入应新增 anthropic：%#v", got)
	}
	if _, ok := provider.ConnectionHealth["response"]; !ok {
		t.Fatal("批量写入不应删除未提及的协议")
	}
}

func TestProviderConnectionHealth_MissingProviderIsNotFound(t *testing.T) {
	ctx := t.Context()
	st := testStore(t, t.TempDir()+"/gw.db")
	err := st.SetProviderConnectionHealth(ctx, "nope", "chat", ConnectionHealth{OK: true})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的上游应返回 ErrNotFound，实际 %v", err)
	}
}
