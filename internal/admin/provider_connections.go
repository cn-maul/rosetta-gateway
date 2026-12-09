package admin

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cn-maul/rosetta-gateway/internal/protocol"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

// @ts-type ProviderConnectionInput
type providerConnectionInput struct {
	Protocol string `json:"protocol"`
	Endpoint string `json:"endpoint"`
}

// @ts-type ProviderConnection
type providerConnectionResponse struct {
	Protocol string `json:"protocol"`
	Endpoint string `json:"endpoint"`
}

func (handler *ProviderHandler) applyProviderConnections(provider *store.Provider, input *[]providerConnectionInput) error {
	if input == nil {
		return nil
	}
	if len(*input) == 0 {
		return errors.New("至少保留一个协议连接")
	}
	seen := make(map[string]bool, len(*input))
	connections := make([]store.ProviderConnection, 0, min(len(*input), 3))
	for _, entry := range *input {
		wire := protocol.Normalize(entry.Protocol)
		if _, ok := protocol.ToSDK(wire); !ok {
			return errors.New("协议连接只支持 Chat、Responses 或 Messages")
		}
		if seen[wire] {
			return fmt.Errorf("协议连接 %s 重复", wire)
		}
		seen[wire] = true
		endpoint := strings.TrimSpace(entry.Endpoint)
		if err := validateProbeEndpoint(endpoint); err != nil {
			return fmt.Errorf("%s: %w", wire, err)
		}
		connections = append(connections, store.ProviderConnection{Protocol: wire, Endpoint: endpoint})
	}
	provider.Connections = connections
	// 兼容旧字段与旧数据：第一条连接就是默认连接。数据面与管理面仍有
	// 少量路径只读 provider.Protocol/Endpoint，两处必须同步。
	provider.Protocol = connections[0].Protocol
	provider.Endpoint = connections[0].Endpoint
	return nil
}
