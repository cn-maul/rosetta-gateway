package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/protocol"
)

const NativeResponseLimit = 32 << 20

func (view *ClientView) OpenNative(ctx context.Context, slug, credentialID, endpoint, wire string, compact, stream bool, body []byte) (*http.Response, error) {
	provider := view.providers[slug]
	if provider == nil || !provider.Enabled {
		return nil, rosetta.ErrInvalidRequest
	}
	var key string
	var found bool
	for _, credential := range provider.Credentials {
		if credential.ID == credentialID {
			key = credential.APIKey
			found = true
			break
		}
	}
	if !found {
		return nil, rosetta.ErrInvalidRequest
	}
	var path string
	switch wire {
	case protocol.Chat:
		path = "/chat/completions"
	case protocol.Response:
		path = "/responses"
		if compact {
			path += "/compact"
		}
	case protocol.Anthropic:
		path = "/messages"
	default:
		return nil, rosetta.ErrInvalidRequest
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil || endpointURL.Host == "" || endpointURL.User != nil || endpointURL.RawQuery != "" || endpointURL.Fragment != "" || (endpointURL.Scheme != "https" && endpointURL.Scheme != "http") {
		return nil, rosetta.ErrInvalidRequest
	}
	basePath := strings.TrimRight(endpointURL.Path, "/")
	if basePath == "" {
		basePath = "/v1"
	}
	endpointURL.Path, endpointURL.RawPath = basePath+path, ""
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, rosetta.ErrInvalidRequest
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if stream {
		request.Header.Set("Accept", "text/event-stream")
	}
	if wire == protocol.Anthropic {
		request.Header.Set("anthropic-version", rosetta.AnthropicVersion)
		request.Header.Set("x-api-key", key)
	} else if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	timeout := provider.Timeout
	if stream {
		timeout = 0
	}
	client, err := probeHTTPClientFor(provider.ProxyURL, timeout)
	if err != nil {
		return nil, rosetta.ErrInvalidRequest
	}
	client = withHTTPTransport(client, withAttemptTraceTransport(transportFor(client)))
	client = withConversationAffinityTransport(client, endpoint, wire, slug)
	response, err := client.Do(request)
	if err != nil {
		if urlError, ok := err.(*url.Error); ok {
			err = urlError.Err
		}
		return nil, &rosetta.TransportError{Err: err}
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		return nil, NativeAPIError(response.StatusCode, response.Header, raw)
	}
	return response, nil
}

func NativeAPIError(status int, header http.Header, raw []byte) *rosetta.APIError {
	var payload struct {
		Error struct {
			Code  string `json:"code"`
			Type  string `json:"type"`
			Param string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &payload)
	return &rosetta.APIError{StatusCode: status, Code: payload.Error.Code, Type: payload.Error.Type,
		Param: payload.Error.Param, Message: http.StatusText(status), RetryAfter: modelRetryAfter(header)}
}

func modelRetryAfter(header http.Header) time.Duration {
	if millis, err := strconv.ParseInt(header.Get("Retry-After-Ms"), 10, 64); err == nil && millis > 0 {
		return time.Duration(min(millis, 60000)) * time.Millisecond
	}
	value := header.Get("Retry-After")
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
		return time.Duration(min(seconds, 60)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return min(time.Minute, max(0, time.Until(date)))
	}
	return 0
}
