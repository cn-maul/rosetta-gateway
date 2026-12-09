package inwire

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const defaultMaxBodyBytes = 32 * 1024 * 1024

// preallocBodyBytes 是按 Content-Length 预分配时的**上限**。
//
// 头里的长度是客户端声明的，不可信：声明 32 MiB 却一个字节都不发，
// 也能让服务端在读到第一个字节之前就分配满整个上限。非流式路径在
// 预检（RPM/配额）之后、且没有并发准入上限，N 个并发慢请求就是
// N×maxBytes —— 旧实现用 io.ReadAll 渐进扩容，攻击者必须**真的**
// 上传那么多字节才有同样效果。超过这个值时退回渐进扩容：多几轮
// 拷贝，远好过被一个头部打爆内存。
const preallocBodyBytes = 64 << 10

var ErrNativeOnly = errors.New("feature requires a native protocol target")

func decodeRequestBody(req *http.Request, maxBytes int64, dst any) error {
	body, err := readRequestBody(req, maxBytes)
	if err != nil {
		return err
	}
	if err := decodeTopLevelObject(body, dst); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	return nil
}

func readRequestBody(req *http.Request, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxBodyBytes
	}
	// 按 Content-Length 预分配：大 prompt（几十 KB 到几 MB）在 io.ReadAll
	// 的默认扩容策略下要经历多轮翻倍拷贝。上限仍然由 LimitReader 兜底，
	// 声明的长度不可信（可能远大于实际，也可能为 -1），所以预分配量
	// 另有一个小上限（见 preallocBodyBytes）。
	reader := io.Reader(io.LimitReader(req.Body, maxBytes+1))
	if req.ContentLength > 0 && req.ContentLength <= maxBytes {
		size := req.ContentLength + 1
		if size > preallocBodyBytes {
			size = preallocBodyBytes
		}
		buf := bytes.NewBuffer(make([]byte, 0, size))
		if _, err := io.Copy(buf, reader); err != nil {
			return nil, fmt.Errorf("read body: %w", err)
		}
		body := buf.Bytes()
		if int64(len(body)) > maxBytes {
			return nil, &http.MaxBytesError{Limit: maxBytes}
		}
		return body, nil
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > maxBytes {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	return body, nil
}

func ReadNativeObject(req *http.Request, maxBytes int64) ([]byte, map[string]json.RawMessage, error) {
	body, err := readRequestBody(req, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	var object map[string]json.RawMessage
	if err := decodeTopLevelObject(body, &object); err != nil {
		return nil, nil, err
	}
	if object == nil {
		return nil, nil, errors.New("request body must be a JSON object")
	}
	for name := range object {
		switch strings.ToLower(name) {
		case "model", "stream", "max_tokens", "max_completion_tokens", "max_output_tokens", "previous_response_id", "conversation", "store", "input", "messages", "instructions", "tools", "prompt_cache_key", "reasoning", "reasoning_effort", "thinking", "enable_thinking", "output_config", "response_format", "text", "background", "n", "stream_options":
			if name != strings.ToLower(name) {
				return nil, nil, fmt.Errorf("%s must use its canonical field name", name)
			}
		}
	}
	return body, object, nil
}

// ErrDuplicateJSONKey 表示请求体顶层对象里出现了重复键。
//
// 为什么要拒绝而不是「后者覆盖前者」：
//
//   - 这是 JSON 请求走私的经典载体。{"model":"cheap","model":"expensive"} 在
//     不同解析器里可能得到不同答案 —— 网关按一个模型记账/鉴权，上游按另一个
//     模型推理。两边都「成功」，差额没人发现。
//   - 三个下游协议（OpenAI Chat / Responses / Anthropic Messages）都以顶层对象
//     承载 model 字段，所以这是三个入口的共同风险，不是某一个协议的特例。
//
// 只检查顶层键，不递归检查嵌套对象：顶层才承载 model / stream / max_tokens 这类
// 决定路由与计费的字段；递归扫描会给每个请求多一次完整解码，热路径上不划算。
var ErrDuplicateJSONKey = errors.New("request body contains duplicate top-level keys")

// decodeTopLevelObject 把请求体解码成结构体，并在此之前拒绝重复顶层键。
//
// 顶层扫描使用 jsontext.SkipValue：它遍历并校验嵌套值语法，但不会像
// json.RawMessage 那样把整段值复制到新的缓冲区。随后仍用 Unmarshal 填充
// 业务结构体，但重复键检查本身不再额外分配约 body 大小的临时数据。
func decodeTopLevelObject(body []byte, dst any) error {
	if err := rejectDuplicateTopLevelKeys(body); err != nil {
		return err
	}
	return json.Unmarshal(body, dst)
}

func rejectDuplicateTopLevelKeys(body []byte) error {
	// AllowDuplicateNames(true) 关闭 jsontext 自己的“全对象递归去重”，
	// 因为本函数只对决定路由/计费的顶层字段负责；嵌套 schema 中出现重复名
	// 由最终 Unmarshal 的语义处理。顶层集合这里仍显式检查。
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true))

	tok, err := dec.ReadToken()
	if err != nil {
		// 交给随后的 Unmarshal 精确报错（空 body、非对象等）。
		return nil
	}
	if tok.Kind() != '{' {
		// 顶层不是对象：也交给 Unmarshal 报「cannot unmarshal ...」，
		// 由调用方的 400 分支处理，不在这里抢答。
		return nil
	}

	// 顶层键通常不到十个，按 8 预分配：避免一次扩容，同时让常见的
	// 「无重复」路径只付一次小 map 分配。
	seen := make(map[string]struct{}, 8)
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return nil
		}
		if keyTok.Kind() != '"' {
			return nil
		}
		key := keyTok.String()
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateJSONKey, key)
		}
		seen[key] = struct{}{}

		if err := dec.SkipValue(); err != nil {
			return nil
		}
	}

	// 读掉收尾的 '}'。读不到说明 body 被截断，同样交给 Unmarshal 报错。
	if _, err := dec.ReadToken(); err != nil {
		return nil
	}
	return nil
}
