package admin

import (
	"testing"

	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// providerOwnsEndpoint 是「已保存凭据只能探测所属上游地址」这条安全边界的
// 唯一判定点：一旦它对不该匹配的地址返回 true，库里解密出来的上游密钥就会
// 被发往任意主机（响应码还会变成内网端口/存活探测器）。
func TestProviderOwnsEndpoint_MatchesOnlyConfiguredEndpoints(t *testing.T) {
	provider := &store.Provider{
		Endpoint: "https://api.example.com/v1",
		Connections: []store.ProviderConnection{
			{Endpoint: "https://api.example.com/v1/anthropic"},
		},
	}

	for _, endpoint := range []string{
		"https://api.example.com/v1",
		"https://api.example.com/v1/", // 尾斜杠归一
		"  https://api.example.com/v1  ",
		"https://api.example.com/v1/anthropic",
	} {
		if !providerOwnsEndpoint(provider, endpoint) {
			t.Errorf("providerOwnsEndpoint(%q) = false, want true", endpoint)
		}
	}

	for _, endpoint := range []string{
		"", // 空地址不是任何一条已配置地址
		"   ",
		"https://evil.example.com/v1",    // 不同主机
		"https://api.example.com/v2",     // 不同路径
		"https://api.example.com/v1/../", // 不做路径归一
		"http://api.example.com/v1",      // 不同 scheme
	} {
		if providerOwnsEndpoint(provider, endpoint) {
			t.Errorf("providerOwnsEndpoint(%q) = true, want false", endpoint)
		}
	}
}

// auto 协议的上游 provider.Endpoint 允许为空（地址挂在 connections 上）。
// 此时「请求里不传 endpoint」不能因为与空串相等而通过归属校验。
func TestProviderOwnsEndpoint_EmptyProviderEndpointOwnsNothing(t *testing.T) {
	provider := &store.Provider{
		Endpoint: "",
		Connections: []store.ProviderConnection{
			{Endpoint: "https://api.example.com/v1"},
		},
	}

	if providerOwnsEndpoint(provider, "") {
		t.Fatal("empty endpoint must not be treated as owned")
	}
	if !providerOwnsEndpoint(provider, "https://api.example.com/v1") {
		t.Fatal("configured connection endpoint must be owned")
	}
}
