package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/snapshot"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

func TestPreferredRouteModel(t *testing.T) {
	database := newTestStore(t)
	ctx := context.Background()
	handler := NewRouteHandler(database)
	chain := []store.RouteTarget{
		{ProviderID: "p1", UpstreamModelID: "m1", Enabled: true},
		{ProviderID: "p2", UpstreamModelID: "m2", Enabled: true},
		{ProviderID: "p2", UpstreamModelID: "m3", Enabled: true},
	}
	if err := database.CreateUpstreamModel(ctx, &store.UpstreamModel{ID: "m3", ProviderID: "p2", ModelID: "beta-fast"}); err != nil {
		t.Fatal(err)
	}
	if err := database.ReplaceRouteTargets(ctx, "r1", chain); err != nil {
		t.Fatal(err)
	}
	before, err := database.ListRouteTargets(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	send := func(body string, admin bool, expected int) {
		t.Helper()
		request := jsonRequest(http.MethodPut, "/admin/api/routes/r1/preferred-model", bytes.NewBufferString(body))
		request.SetPathValue("id", "r1")
		if admin {
			request = asAdmin(request)
		} else {
			request = asUser(request, "reader")
		}
		response := httptest.NewRecorder()
		handler.SetPreferredModel(response, request)
		if response.Code != expected {
			t.Fatalf("status = %d, want %d: %s", response.Code, expected, response.Body)
		}
	}
	assertOrder := func(expected []string) {
		t.Helper()
		snap, err := snapshot.RebuildFromDB(ctx, database, nil)
		if err != nil {
			t.Fatal(err)
		}
		result, err := snap.Routes.Resolve("flash")
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for index := range result.Len() {
			order = append(order, result.Candidate(index).UpstreamModel.ID)
		}
		if !reflect.DeepEqual(order, expected) {
			t.Fatalf("candidate order = %v, want %v", order, expected)
		}
	}
	send(`{"model_id":"m3"}`, false, http.StatusForbidden)
	send(`{"model_id":"m3"}`, true, http.StatusNoContent)
	send(`{"model_id":"missing"}`, true, http.StatusConflict)
	assertOrder([]string{"m3", "m1", "m2"})
	after, err := database.ListRouteTargets(ctx, "r1")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("manual switch changed stored targets: %v, %v", after, err)
	}
	send(`{"model_id":""}`, true, http.StatusNoContent)
	assertOrder([]string{"m1", "m2", "m3"})
	send(`{"model_id":"m3"}`, true, http.StatusNoContent)
	chain[0], chain[1] = chain[1], chain[0]
	if err := database.ReplaceRouteTargets(ctx, "r1", chain); err != nil {
		t.Fatal(err)
	}
	assertOrder([]string{"m3", "m2", "m1"})
	chain[2].Enabled = false
	if err := database.ReplaceRouteTargets(ctx, "r1", chain); err != nil {
		t.Fatal(err)
	}
	assertOrder([]string{"m2", "m1"})
	send(`{"model_id":"m3"}`, true, http.StatusConflict)
	route, err := database.GetRoute(ctx, "r1")
	if err != nil || route.PreferredModelID != "" {
		t.Fatalf("expected automatic selection after disabling preferred target: %+v, %v", route, err)
	}
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(t.TempDir()+"/gw.db", logger)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	_ = st.CreateProvider(ctx, &store.Provider{ID: "p1", Slug: "p1", Name: "Alpha", Endpoint: "http://a", Enabled: true, Protocol: "chat"})
	_ = st.CreateProvider(ctx, &store.Provider{ID: "p2", Slug: "p2", Name: "Beta", Endpoint: "http://b", Enabled: true, Protocol: "chat"})
	_ = st.CreateUpstreamModel(ctx, &store.UpstreamModel{ID: "m1", ProviderID: "p1", ModelID: "alpha-chat"})
	_ = st.CreateUpstreamModel(ctx, &store.UpstreamModel{ID: "m2", ProviderID: "p2", ModelID: "beta-chat"})
	_ = st.CreateRoute(ctx, &store.Route{ID: "r1", PublicName: "flash", ProviderID: "p1", UpstreamModelID: "m1", Enabled: true})
	// 建一把**真实存在**的 asAdmin 身份行（id 与 testhelpers 里的 asAdmin 一致）。
	// Create 的归属恒等于 me.ID，而 access_keys.user_id 有外键约束，
	// 身份只活在 context 里会在落库时撞 FOREIGN KEY（表现为 500）。
	_ = st.CreateUser(ctx, &store.User{
		ID: "admin-test", Username: "admin-test", PasswordHash: "x",
		Role: store.RoleAdmin, Status: store.UserStatusActive, AuthVersion: 1,
	})
	return st
}

func TestRouteTargetReplaceAndList(t *testing.T) {
	st := newTestStore(t)
	h := NewRouteTargetHandler(st)
	ctx := context.Background()

	body := `{"targets":[{"provider_id":"p2","upstream_model_id":"m2"},{"provider_id":"p1","upstream_model_id":"m1","enabled":false}]}`
	req := jsonRequest(http.MethodPut, "/admin/api/routes/r1/targets", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.Replace(rec, req, "r1")
	if rec.Code != http.StatusOK {
		t.Fatalf("replace code = %d, body=%s", rec.Code, rec.Body.String())
	}

	targets, _ := st.ListRouteTargets(ctx, "r1")
	if len(targets) != 2 || targets[0].ProviderID != "p2" || targets[1].ProviderID != "p1" {
		t.Fatalf("chain order wrong: %+v", targets)
	}
	if !targets[0].Enabled || targets[1].Enabled {
		t.Fatalf("enabled flags wrong: %+v", targets)
	}

	// GET 应补齐 provider/model 展示字段。
	req2 := httptest.NewRequest(http.MethodGet, "/admin/api/routes/r1/targets", nil)
	rec2 := httptest.NewRecorder()
	h.List(rec2, req2, "r1")
	if rec2.Code != http.StatusOK {
		t.Fatalf("list code = %d", rec2.Code)
	}
	var resp []routeTargetResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp) != 2 || resp[0].ProviderName != "Beta" || resp[0].ModelID != "beta-chat" {
		t.Fatalf("enrichment wrong: %+v", resp)
	}
}

func TestRouteTargetReplaceValidation(t *testing.T) {
	st := newTestStore(t)
	h := NewRouteTargetHandler(st)

	cases := []struct {
		name string
		body string
	}{
		{"empty chain", `{"targets":[]}`},
		{"cross-provider model", `{"targets":[{"provider_id":"p1","upstream_model_id":"m2"}]}`},
		{"missing provider", `{"targets":[{"provider_id":"nope","upstream_model_id":"m1"}]}`},
		{"missing model", `{"targets":[{"provider_id":"p1","upstream_model_id":"nope"}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := jsonRequest(http.MethodPut, "/admin/api/routes/r1/targets", bytes.NewBufferString(c.body))
			rec := httptest.NewRecorder()
			h.Replace(rec, req, "r1")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	// 未知 route → 404
	req := jsonRequest(http.MethodPut, "/admin/api/routes/zzz/targets", bytes.NewBufferString(`{"targets":[{"provider_id":"p1","upstream_model_id":"m1"}]}`))
	rec := httptest.NewRecorder()
	h.Replace(rec, req, "zzz")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}
