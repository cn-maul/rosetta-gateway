package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// assetCache 缓存已读入、已压缩的嵌入资源。
//
// # 为什么需要它
//
// 前端产物是 go:embed 的静态文件，但 http.FileServer 对每个请求都要
// 从 FS 读一遍（内置 FS 是拷贝语义，496 KiB 的 CSS 就是 496 KiB 的
// 每请求分配），并且从不压缩。管理页首次加载约 2 MiB，其中 CSS +
// 三个大 chunk 占九成 —— gzip 后通常只剩 1/4 左右。
//
// 资源文件名带内容 hash，进程生命周期内不会变，所以「读一次、压缩一次、
// 之后只写字节」是安全且收益明确的。ETag 同时让二次访问走 304。
type assetCache struct {
	once  sync.Once
	body  []byte
	gz    []byte
	etag  string
	ctype string
	err   error
}

var (
	assetsMu sync.Mutex
	assets   = make(map[string]*assetCache)
)

// ServeFile 以「缓存 + 条件请求 + gzip」的方式提供一个嵌入静态文件。
//
// cacheControl 由调用方决定：index.html 用 no-cache（内容变即回源），
// 带 hash 的 assets 用 immutable 长缓存。
func ServeFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name, cacheControl string) {
	entry := assetFor(fsys, name)
	if entry.err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("ETag", entry.etag)
	// 同一个 URL 按 Accept-Encoding 返回不同字节，缓存必须知道这一点。
	w.Header().Set("Vary", "Accept-Encoding")
	if cacheControl != "" {
		// 304 也要带缓存策略：否则浏览器/代理可能用自己的一套启发式。
		w.Header().Set("Cache-Control", cacheControl)
	}
	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, entry.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := entry.body
	if entry.gz != nil && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		body = entry.gz
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Type", entry.ctype)
	// 显式给长度：静态资源体积已知，避免 HTTP/1.1 走 chunked。
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	//nolint:errcheck // 客户端可能在响应中途断开；与 FileServer 同语义。
	_, _ = w.Write(body)
}

func assetFor(fsys fs.FS, name string) *assetCache {
	assetsMu.Lock()
	entry := assets[name]
	if entry == nil {
		entry = &assetCache{}
		assets[name] = entry
	}
	assetsMu.Unlock()
	entry.once.Do(func() { entry.load(fsys, name) })
	// 读不到的文件**不能**留在缓存里。
	//
	// name 直接来自请求 URL（ServeFile 的调用方只校验前缀），而 /admin/
	// 是免鉴权的：把失败项也缓存下来，等于任何人不带凭据请求
	// /admin/assets/<随机串> 都能往这个 map 里塞一个永久条目。
	// 成功的条目数量受 embed FS 里的实际文件数限制，失败的不该有上限。
	if entry.err != nil {
		assetsMu.Lock()
		if assets[name] == entry {
			delete(assets, name)
		}
		assetsMu.Unlock()
	}
	return entry
}

func (a *assetCache) load(fsys fs.FS, name string) {
	a.body, a.err = fs.ReadFile(fsys, name)
	if a.err != nil {
		return
	}
	sum := sha256.Sum256(a.body)
	// 内容 hash 做 ETag：比 mtime 可靠（embed FS 的时间戳没有意义），
	// 且与文件名里的 hash 同源。
	// 弱 ETag：同一 URL 因 Accept-Encoding 会返回不同字节，严格意义上
	// 不是「同一表示」。配合 Vary: Accept-Encoding，语义正确。
	a.etag = `W/"` + hex.EncodeToString(sum[:12]) + `"`
	a.ctype = contentTypeFor(name)
	if compressible(a.ctype) {
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			if _, err = zw.Write(a.body); err == nil && zw.Close() == nil {
				a.gz = buf.Bytes()
			}
		}
	}
}

func contentTypeFor(name string) string {
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	switch path.Ext(name) {
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func compressible(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.HasPrefix(contentType, "text/") ||
		strings.Contains(contentType, "javascript") ||
		strings.Contains(contentType, "json") ||
		strings.Contains(contentType, "svg") ||
		strings.Contains(contentType, "xml")
}

// acceptsGzip 做编码协商：只有明确接受 gzip 才压缩（q=0 视为拒绝）。
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		quality := 1.0
		for _, param := range strings.Split(params, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
				quality = parsed
			}
		}
		return quality > 0
	}
	return false
}

func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || opaqueETag(candidate) == opaqueETag(etag) {
			return true
		}
	}
	return false
}

func opaqueETag(tag string) string {
	return strings.TrimPrefix(tag, "W/")
}
