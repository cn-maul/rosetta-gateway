package webui

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// 静态资源缓存层必须同时做到三件事：gzip 协商、ETag 条件请求、原始字节不变。
// 这三件事任一失效都不会让构建或现有测试变红（页面仍能打开），所以单独钉住。
func TestServeFile_GzipAndConditionalGet(t *testing.T) {
	const name = "assets/serve-file-test.js"
	// 用足够长的可压缩文本：太短的输入 gzip 头开销会让「压缩后更小」不成立。
	body := strings.Repeat(`console.log("hello gzip 0123456789");`+"\n", 200)
	fsys := fstest.MapFS{
		name: &fstest.MapFile{Data: []byte(body)},
	}

	get := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/"+name, nil)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		ServeFile(rec, req, fsys, name, "public, max-age=60")
		return rec
	}

	// 1) 支持 gzip 的客户端拿到压缩体，解压后与原文一致。
	compressed := get(map[string]string{"Accept-Encoding": "gzip, deflate"})
	if compressed.Code != http.StatusOK {
		t.Fatalf("status = %d", compressed.Code)
	}
	if got := compressed.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := compressed.Body.Len(); got >= len(body) {
		t.Fatalf("compressed body (%d B) is not smaller than raw (%d B)", got, len(body))
	}
	zr, err := gzip.NewReader(compressed.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if string(decoded) != body {
		t.Fatalf("decoded body mismatch:\n got %q\nwant %q", decoded, body)
	}
	if got := compressed.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if got := compressed.Header().Get("Content-Type"); !strings.Contains(got, "javascript") {
		t.Fatalf("Content-Type = %q", got)
	}

	// 2) 带 If-None-Match 的重复请求走 304，且仍带缓存策略与 ETag。
	etag := compressed.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag must be set")
	}
	notModified := get(map[string]string{
		"Accept-Encoding": "gzip",
		"If-None-Match":   etag,
	})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", notModified.Code)
	}
	if got := notModified.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Fatalf("304 Cache-Control = %q", got)
	}
	if notModified.Body.Len() != 0 {
		t.Fatalf("304 body must be empty, got %q", notModified.Body.String())
	}

	// 3) 不接受 gzip 的客户端拿到原始字节。
	plain := get(map[string]string{"Accept-Encoding": "identity"})
	if got := plain.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("identity request got Content-Encoding %q", got)
	}
	if plain.Body.String() != body {
		t.Fatalf("raw body mismatch:\n got %q\nwant %q", plain.Body.String(), body)
	}
}

// 读不到的资源不能留在缓存里。
//
// name 直接来自请求 URL（/admin/ 免鉴权），把失败项也缓存下来等于允许
// 任何人不带凭据往 map 里塞无限多个永久条目 —— 一次内存耗尽的 DoS。
func TestServeFile_MissingAssetIsNotCached(t *testing.T) {
	fsys := fstest.MapFS{}
	const name = "assets/definitely-missing-asset-8f3a2c.js"

	rec := httptest.NewRecorder()
	ServeFile(rec, httptest.NewRequest(http.MethodGet, "/admin/"+name, nil), fsys, name, "no-cache")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}

	assetsMu.Lock()
	_, cached := assets[name]
	assetsMu.Unlock()
	if cached {
		t.Fatalf("missing asset %q must not be cached: the key comes from the request URL", name)
	}
}
