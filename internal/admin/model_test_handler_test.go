package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/store"
	"github.com/cn-maul/rosetta-gateway/internal/upstream"
)

func TestModelProtocolsUseModelEndpointAndConfiguredWire(t *testing.T) {
	providerDefault := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(providerDefault.Close)
	modelServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body.Model != "probe-model" {
			t.Errorf("probe body: %+v, %v", body, err)
		}
		if request.URL.Path != "/sub/v1/responses" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"id":"resp_test","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`)
	}))
	t.Cleanup(modelServer.Close)
	db := probeTestStore(t, providerDefault.URL, true)
	ctx := t.Context()
	model, err := db.GetUpstreamModel(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	model.Endpoint, model.Protocol = modelServer.URL+"/sub/v1", "response"
	if err := db.UpdateUpstreamModel(ctx, model.ID, model); err != nil {
		t.Fatal(err)
	}
	probe := probeHandler(t, db)
	recorder := httptest.NewRecorder()
	probe.TestProtocols(recorder, httptest.NewRequest(http.MethodPost, "/admin/api/models/m1/protocols/test", nil), model.ID)
	var results []modelProtocolTestResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &results); err != nil || recorder.Code != http.StatusOK || len(results) != 3 {
		t.Fatalf("probe response %d: %s (%v)", recorder.Code, recorder.Body, err)
	}
	if results[0].Protocol != "chat" || results[0].Status != "error" || results[1].Protocol != "response" || results[1].Status != "ok" || results[1].OutputTokens != 1 || results[2].Protocol != "anthropic" || results[2].Status != "error" {
		t.Fatalf("unexpected probe results: %+v", results)
	}
	pool := upstream.NewPool(slog.Default())
	if err := pool.BuildFromStore(ctx, db, testCredentialKey, config.Default()); err != nil {
		t.Fatal(err)
	}
	client, _, _, err := pool.ClientView().SelectModelClient("probe", model.ID, model.ModelID, "", "", [32]byte{})
	if err != nil || client.Endpoint() != model.Endpoint || pool.ClientView().ModelProtocol("probe", model.ID) != "response" {
		t.Fatalf("runtime override: client=%v err=%v", client, err)
	}
}

// ---------------------------------------------------------------------------
// 单模型可用性探测（ModelHandler.Test）
//
// # 这批测试要守住的三件事
//
//  1. **真的发了推理请求，且是给对的那个模型**。这是本端点的全部价值：
//     它存在的理由就是 ListModels 证明不了「某个 model_id 能推理」。
//     所以 fake 上游必须断言收到的 model 与 max_tokens —— 只断言响应体的话，
//     一个「压根没打上游、直接回 ok」的实现也能全绿（这正是 provider 级
//     测试当年踩过的假信号形态）。
//  2. **不存在的模型是 404，不是 200 + error**。两者对调用方的含义不同：
//     前者是「你调错了」，后者是「模型不可用」。
//  3. **绝不碰外网**。全部走 httptest 假上游；缺凭据的用例连假上游都不该被
//     碰到（用计数器断言 0 次请求）。
// ---------------------------------------------------------------------------

// probeUpstream 是一个记录请求的假上游，只实现探测会用到的那一个端点。
type probeUpstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []map[string]any
	paths    []string
	hits     int
}

// recordingProbeUpstream 起一个假上游：记录收到的 JSON body 与路径，
// 并按 status/body 回应。status=0 表示按 200 + 一个合法的最小补全回应。
func recordingProbeUpstream(t *testing.T, status int, body string) *probeUpstream {
	t.Helper()
	u := &probeUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)

		u.mu.Lock()
		u.hits++
		u.requests = append(u.requests, m)
		u.paths = append(u.paths, r.URL.Path)
		u.mu.Unlock()

		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// 最小的合法 OpenAI Chat 补全：一个 token 的输出 + usage。
		// usage 刻意给输出 1，与 max_tokens=1 的意图一致。
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"h"},"finish_reason":"length"}],
			"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *probeUpstream) hitCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *probeUpstream) lastRequest(t *testing.T) map[string]any {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.requests) == 0 {
		t.Fatal("假上游一次请求都没收到")
	}
	return u.requests[len(u.requests)-1]
}

func (u *probeUpstream) firstPath(t *testing.T) string {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.paths) == 0 {
		t.Fatal("假上游一次请求都没收到")
	}
	return u.paths[0]
}

// probeTestStore 建一个指向给定 endpoint 的 provider + 一条凭据 + 一个模型。
//
// 凭据使用与 handler 相同的当前格式主密钥加密；测试不绕过加密路径。
func probeTestStore(t *testing.T, endpoint string, withCredential bool) *store.Store {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(t.TempDir()+"/probe.db", logger)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	if err := st.CreateProvider(ctx, &store.Provider{
		ID: "p1", Slug: "probe", Name: "Probe",
		Endpoint: endpoint, Protocol: "chat", Enabled: true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if withCredential {
		if err := st.CreateCredential(ctx, &store.Credential{
			ID: "c1", ProviderID: "p1", Label: "default",
			APIKeyEnc: encryptTestCredential(t, "sk-test"), Enabled: true, Weight: 1, Status: "healthy",
		}); err != nil {
			t.Fatalf("create credential: %v", err)
		}
	}
	if err := st.CreateUpstreamModel(ctx, &store.UpstreamModel{
		ID: "m1", ProviderID: "p1", ModelID: "probe-model"}); err != nil {
		t.Fatalf("create model: %v", err)
	}
	return st
}

func probeHandler(t *testing.T, st *store.Store) *ModelHandler {
	t.Helper()
	return NewModelHandler(st, testCredentialKey, config.Default())
}

// callTest 调 handler.Test 并解出响应体。
func callTest(t *testing.T, h *ModelHandler, id string) (*httptest.ResponseRecorder, modelTestResponse) {
	return callTestQuery(t, h, id, "")
}

// callTestQuery 同上，可带 query（例如 mode=probe）。
func callTestQuery(t *testing.T, h *ModelHandler, id, query string) (*httptest.ResponseRecorder, modelTestResponse) {
	t.Helper()
	url := "/admin/api/models/" + id + "/test"
	if query != "" {
		url += "?" + query
	}
	req := jsonRequest(http.MethodPost, url, bytes.NewBufferString(`{}`))
	rec := httptest.NewRecorder()
	h.Test(rec, req, id)
	var resp modelTestResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
		}
	}
	return rec, resp
}

// 不存在的模型必须 404，而不是 200 + status="error"。
// 两者对调用方的含义不同：「你调错了 id」vs「这个模型不可用」。
// 混在一起会让前端把拼错的 id 显示成「模型测试失败」，
// 运维于是去查上游，而真正的问题是路径。
func TestModelTest_UnknownIDIs404(t *testing.T) {
	st := probeTestStore(t, "http://127.0.0.1:1", true)
	h := probeHandler(t, st)

	rec, _ := callTest(t, h, "no-such-model")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404 for unknown id, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// 缺凭据：必须在**建客户端阶段**就失败，而不是把请求发出去再报 401。
// 用假上游的命中计数器证明「一次都没打出去」—— 否则这条测试只证明了
// 「返回了错误」，而错误可能来自上游，那就完全没测到 resolveCredential。
func TestModelTest_NoCredentialFailsWithoutTouchingUpstream(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, false)
	h := probeHandler(t, st)

	rec, resp := callTest(t, h, "m1")
	if rec.Code != http.StatusOK {
		t.Fatalf("probe failure must still be HTTP 200 (it is a result, not an API error), got %d", rec.Code)
	}
	if resp.Status != "error" {
		t.Fatalf("want status=error, got %q", resp.Status)
	}
	if !strings.Contains(resp.Message, "没有可用凭据") {
		t.Fatalf("message should name the real cause (no credential), got %q", resp.Message)
	}
	if n := up.hitCount(); n != 0 {
		t.Fatalf("无凭据时不该发出任何上游请求，实际发了 %d 次", n)
	}
}

// 这是本端点的核心断言：默认走**真实对话形态**，且打的是**该模型**。
//
// 为什么默认不再是 max_tokens=1：那种请求证明不了「能对话」。上游对
// 「这个模型在你这儿能不能用」的判定，可能只在与真实形态接近的请求上
// 才显形（地区限制、免费模型限流、必须带 system 的模型）。代价是每次
// 多几十个 token，相对误判的代价可以忽略。
//
// 断言四件事：
//   - 打到 /chat/completions（是推理调用，不是 /models）；
//   - model == 该行配置的 model_id；
//   - 带 system + user 两条消息，max_tokens 大于 1；
//   - 非流式。
func TestModelTest_DefaultsToRealConversation(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	h := probeHandler(t, st)

	rec, resp := callTest(t, h, "m1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp.Status != "ok" {
		t.Fatalf("want status=ok, got %q message=%q", resp.Status, resp.Message)
	}
	// 回显：前端据此把结果与行对上，避免「点了 A 行、结果是 B 行」的错觉。
	if resp.ModelID != "probe-model" {
		t.Fatalf("response must echo the probed model_id, got %q", resp.ModelID)
	}
	if resp.OutputTokens != 1 {
		t.Fatalf("上游回报的输出 token 应原样带出，got %d", resp.OutputTokens)
	}

	if !strings.HasSuffix(up.firstPath(t), "/chat/completions") {
		t.Fatalf("探测必须打推理端点，实际打到 %q", up.firstPath(t))
	}

	body := up.lastRequest(t)
	if body["model"] != "probe-model" {
		t.Fatalf("必须用该行配置的 model_id 探测，实际 model=%v", body["model"])
	}
	// SDK 默认发 max_completion_tokens，部分上游要求 max_tokens，两种都接受。
	cap1, ok1 := body["max_completion_tokens"]
	cap2, ok2 := body["max_tokens"]
	if !ok1 && !ok2 {
		t.Fatalf("探测请求必须带输出上限，实际 body=%v", body)
	}
	got := cap1
	if ok2 {
		got = cap2
	}
	if v, isNum := got.(float64); !isNum || v <= 1 {
		t.Fatalf("对话探测的输出上限必须大于 1（否则测不出「能对话」），实际 %v", got)
	}
	// system + user：真实对话形态的一部分。
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 2 {
		t.Fatalf("对话探测必须带 system + user 两条消息，实际 %v", body["messages"])
	}
	if role, _ := messages[0].(map[string]any)["role"].(string); role != "system" {
		t.Fatalf("第一条消息应为 system，实际 %v", messages[0])
	}
	// 回显真实回答：这是「能对话」的最终证据。
	if resp.Reply == "" {
		t.Fatal("成功时应回显模型真实回答（reply）")
	}
	if s, ok := body["stream"]; ok && s == true {
		t.Fatalf("探测走非流式，不该带 stream=true；body=%v", body)
	}
}

// mode=probe 保留旧的最小请求：只要「能推理」，成本压到 1 个 token。
// 它仍然是批量/高频场景下的省点选项。
func TestModelTest_ProbeModeStaysMinimal(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	h := probeHandler(t, st)

	rec, resp := callTestQuery(t, h, "m1", "mode=probe")
	if rec.Code != http.StatusOK || resp.Status != "ok" {
		t.Fatalf("code=%d status=%q message=%q", rec.Code, resp.Status, resp.Message)
	}
	if resp.Mode != "probe" {
		t.Fatalf("响应必须回显 mode，实际 %q", resp.Mode)
	}

	body := up.lastRequest(t)
	got := body["max_completion_tokens"]
	if got == nil {
		got = body["max_tokens"]
	}
	if v, isNum := got.(float64); !isNum || v != 1 {
		t.Fatalf("probe 模式的输出上限必须是 1，实际 %v", got)
	}
	messages, _ := body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("probe 模式只发一条消息，实际 %v", body["messages"])
	}
}

// mode=无效值必须 400，而不是静默按默认模式跑。
func TestModelTest_UnknownModeIs400(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	h := probeHandler(t, probeTestStore(t, up.srv.URL, true))

	rec, _ := callTestQuery(t, h, "m1", "mode=bogus")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知 mode 应 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if n := up.hitCount(); n != 0 {
		t.Fatalf("参数非法时不该打上游，实际 %d 次", n)
	}
}

// 上游明确报错（模型下架 / 无权限 / 名字写错）→ status=error 且带上上游原因。
//
// 原因必须透传：那是管理员唯一能据以行动的信息（404 改模型名、403 开权限）。
// 这是「为什么不能用 ListModels 代替」的直接体现 —— 同一把凭据的
// /models 会照常返回 200。
func TestModelTest_UpstreamModelNotFoundSurfacesReason(t *testing.T) {
	up := recordingProbeUpstream(t, http.StatusNotFound,
		`{"error":{"message":"The model `+"`nope`"+` does not exist","type":"invalid_request_error","code":"model_not_found"}}`)
	st := probeTestStore(t, up.srv.URL, true)
	h := probeHandler(t, st)

	rec, resp := callTest(t, h, "m1")
	if rec.Code != http.StatusOK {
		t.Fatalf("上游报错是探测结论，管理接口仍应 200；got %d", rec.Code)
	}
	if resp.Status != "error" {
		t.Fatalf("want status=error, got %q", resp.Status)
	}
	if !strings.Contains(resp.Message, "does not exist") {
		t.Fatalf("上游原因必须透传给管理员，got %q", resp.Message)
	}
	if resp.InBand {
		t.Fatalf("404 是带外错误，InBand 应为 false，got true")
	}
}

// 某些中转网关用 HTTP 200 + 错误体回绝请求。此时只看状态码会把
// 「200 但没推理」判成可用 —— 这正是 InBand 字段存在的理由。
// 断言 InBand=true 且 status=error，让前端能把这种形态说明白。
func TestModelTest_InBandErrorIsNotSuccess(t *testing.T) {
	// 显式 200：下面这个 body 是错误体，但 HTTP 状态是成功。
	// 假上游必须能表达「状态码与语义不一致」这种形态，否则测不到它。
	up := recordingProbeUpstream(t, http.StatusOK,
		`{"error":{"message":"insufficient quota","type":"insufficient_quota"}}`)
	st := probeTestStore(t, up.srv.URL, true)
	h := probeHandler(t, st)

	rec, resp := callTest(t, h, "m1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if resp.Status != "error" {
		t.Fatalf("HTTP 200 + 错误体不是成功，want status=error got %q", resp.Status)
	}
	if !resp.InBand {
		t.Fatalf("InBand 必须为 true，好让前端解释「HTTP 成功却报错」")
	}
	if !strings.Contains(resp.Message, "insufficient quota") {
		t.Fatalf("原因应透传，got %q", resp.Message)
	}
}

// 模型没有启停状态，添加后即可测试。
func TestModelTest_ModelIsImmediatelyProbeable(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	ctx := context.Background()
	if err := st.UpdateUpstreamModel(ctx, "m1", &store.UpstreamModel{
		ID: "m1", ProviderID: "p1", ModelID: "probe-model",
	}); err != nil {
		t.Fatalf("update model: %v", err)
	}
	h := probeHandler(t, st)

	_, resp := callTest(t, h, "m1")
	if resp.Status != "ok" {
		t.Fatalf("模型应立即可探测，got %q message=%q", resp.Status, resp.Message)
	}
	if n := up.hitCount(); n != 1 {
		t.Fatalf("应恰好发出一次探测请求，实际 %d 次", n)
	}
}

// cfg 为 nil 时不能 panic 在请求路径上。
//
// 这条不是假想的：ModelHandler 的其它端点（Discover 之外的 Create/Update/List）
// 都不碰 h.cfg，所以既有测试与调用点一直允许传 nil
// （model_handler_test.go 里就是 NewModelHandler(st, nil, nil)）。
// Test 是第一个真正依赖 cfg 的端点（算超时 + 传给 NewProviderClient），
// 不兜底的话 nil deref 会把一个 500 变成 panic。
func TestModelTest_NilConfigDoesNotPanic(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	h := NewModelHandler(st, testCredentialKey, nil) // 刻意 nil cfg

	rec, resp := callTest(t, h, "m1")
	if rec.Code != http.StatusOK {
		t.Fatalf("nil cfg 下仍应正常返回，code=%d body=%s", rec.Code, rec.Body.String())
	}
	if resp.Status != "ok" {
		t.Fatalf("nil cfg 应回落到默认配置并完成探测，got %q message=%q", resp.Status, resp.Message)
	}
}

// ---------------------------------------------------------------------------
// 批量对话测试（POST /admin/api/providers/{id}/models/test）
// ---------------------------------------------------------------------------

func TestModelTestBatch_TestsEveryModelOnce(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	ctx := t.Context()
	for _, item := range []struct{ id, model string }{
		{"m2", "probe-second"},
		{"m3", "probe-third"},
	} {
		if err := st.CreateUpstreamModel(ctx, &store.UpstreamModel{
			ID: item.id, ProviderID: "p1", ModelID: item.model,
		}); err != nil {
			t.Fatalf("create model %s: %v", item.id, err)
		}
	}
	h := probeHandler(t, st)

	rec := httptest.NewRecorder()
	h.TestProviderModels(rec, httptest.NewRequest(http.MethodPost,
		"/admin/api/providers/p1/models/test", nil), "p1")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp providerModelTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	if resp.Total != 3 || resp.OK != 3 || resp.Failed != 0 {
		t.Fatalf("want total=3 ok=3 failed=0, got %+v", resp)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("每个模型都要有一行结果，实际 %d 行", len(resp.Results))
	}
	seen := make(map[string]bool, 3)
	for _, item := range resp.Results {
		if seen[item.ModelID] {
			t.Fatalf("模型 %s 在结果里出现了两次", item.ModelID)
		}
		seen[item.ModelID] = true
		if item.Status != "ok" || item.Reply == "" {
			t.Fatalf("模型 %s 应有 ok + 真实回答，实际 %+v", item.ModelID, item)
		}
	}
	// 三个模型各打一次上游：批量不能漏测，也不能重复计费。
	if n := up.hitCount(); n != 3 {
		t.Fatalf("应有 3 次上游调用，实际 %d 次", n)
	}
}

// 批量测试不能把「整批一个状态」当成结果：红的那些必须逐条带上原因。
func TestModelTestBatch_ReportsPerModelFailure(t *testing.T) {
	up := recordingProbeUpstream(t, http.StatusForbidden,
		`{"error":{"message":"This model is not available in your region","type":"invalid_request_error","code":"region_restricted"}}`)
	st := probeTestStore(t, up.srv.URL, true)
	h := probeHandler(t, st)

	rec := httptest.NewRecorder()
	h.TestProviderModels(rec, httptest.NewRequest(http.MethodPost,
		"/admin/api/providers/p1/models/test", nil), "p1")
	if rec.Code != http.StatusOK {
		t.Fatalf("上游报错是测试结论，管理接口仍应 200；got %d", rec.Code)
	}
	var resp providerModelTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Failed != 1 || resp.OK != 0 || len(resp.Results) != 1 {
		t.Fatalf("want failed=1 ok=0，实际 %+v", resp)
	}
	item := resp.Results[0]
	if item.Status != "error" {
		t.Fatalf("status 应为 error，实际 %q", item.Status)
	}
	if item.HTTPStatus != http.StatusForbidden {
		t.Fatalf("必须带出上游状态码 403，实际 %d", item.HTTPStatus)
	}
	if !strings.Contains(item.Message, "not available in your region") {
		t.Fatalf("必须原样透出上游原因，实际 %q", item.Message)
	}
	if item.Hint == "" {
		t.Fatal("失败必须给下一步动作（hint），否则用户只能自己翻译英文错误")
	}
}

// 上游没有任何模型时返回空结果而不是 500。
func TestModelTestBatch_EmptyProviderReturnsEmptyList(t *testing.T) {
	up := recordingProbeUpstream(t, 0, "")
	st := probeTestStore(t, up.srv.URL, true)
	ctx := t.Context()
	// probeTestStore 建了 m1；换一个没有任何模型的上游。
	if err := st.CreateProvider(ctx, &store.Provider{
		ID: "p2", Slug: "empty", Name: "Empty",
		Endpoint: up.srv.URL, Protocol: "chat", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	h := probeHandler(t, st)
	rec := httptest.NewRecorder()
	h.TestProviderModels(rec, httptest.NewRequest(http.MethodPost,
		"/admin/api/providers/p2/models/test", nil), "p2")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp providerModelTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Total != 0 || len(resp.Results) != 0 {
		t.Fatalf("空上游应返回空列表，实际 %+v", resp)
	}
	if n := up.hitCount(); n != 0 {
		t.Fatalf("没有模型时不该打上游，实际 %d 次", n)
	}
}
