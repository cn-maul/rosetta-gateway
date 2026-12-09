package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

type ProviderConnection struct {
	Protocol string `json:"protocol"`
	Endpoint string `json:"endpoint"`
}

type ProviderConnectionInUseError struct{ Protocol string }

func (err *ProviderConnectionInUseError) Error() string {
	return fmt.Sprintf("%s 连接仍有模型在使用，请先切换这些模型", err.Protocol)
}

var ErrProviderConnectionMissing = errors.New("所选协议连接不存在，请刷新后选择")
var ErrProviderCredentialMissing = errors.New("所选 API Key 不存在或不属于该上游，请刷新后选择")

func encodeProviderConnections(connections []ProviderConnection) (string, error) {
	if len(connections) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(connections)
	return string(encoded), err
}

// normalizeProviderConnections 把旧库里的「默认连接 + 附加连接」平移成
// 「有序连接列表」：旧实现把默认连接单独存在 providers.protocol/endpoint，
// connections 只存附加协议；新语义要求第一条就是默认连接。读路径统一
// 归一化，避免升级后把旧的附加 Responses 连接误当成默认。
func normalizeProviderConnections(provider *Provider) {
	if provider.Protocol == "" {
		return
	}
	defaultConnection := ProviderConnection{Protocol: provider.Protocol, Endpoint: provider.Endpoint}
	if len(provider.Connections) == 0 {
		provider.Connections = []ProviderConnection{defaultConnection}
		return
	}
	if provider.Connections[0] == defaultConnection {
		return
	}
	normalized := make([]ProviderConnection, 0, len(provider.Connections)+1)
	normalized = append(normalized, defaultConnection)
	for _, connection := range provider.Connections {
		if connection.Protocol == provider.Protocol {
			continue
		}
		normalized = append(normalized, connection)
	}
	provider.Connections = normalized
}

func (provider Provider) Connection(protocol string) (ProviderConnection, bool) {
	index := slices.IndexFunc(provider.Connections, func(connection ProviderConnection) bool { return connection.Protocol == protocol })
	if index < 0 {
		return ProviderConnection{}, false
	}
	return provider.Connections[index], true
}

func (provider Provider) ModelConnection(model UpstreamModel) (ProviderConnection, bool) {
	if model.ConnectionProtocol != "" {
		return provider.Connection(model.ConnectionProtocol)
	}
	// 旧的模型级 protocol/endpoint 覆盖仍然保留，避免历史配置在升级后
	// 静默改道。新配置应只选择一条提供商连接（ConnectionProtocol）。
	if model.Protocol != "" || model.Endpoint != "" {
		return ProviderConnection{Protocol: cmp.Or(model.Protocol, provider.Protocol), Endpoint: cmp.Or(model.Endpoint, provider.Endpoint)}, true
	}
	if len(provider.Connections) > 0 {
		return provider.Connections[0], true
	}
	return ProviderConnection{Protocol: provider.Protocol, Endpoint: provider.Endpoint}, true
}

func validateModelConnection(ctx context.Context, query execer, model *UpstreamModel) error {
	if model.ConnectionProtocol != "" {
		var valid bool
		// 旧库的默认连接只写在 protocol/endpoint 两列，connections 仍是 []。
		// 读取时会归一化成完整列表，但这里查的是原始行，必须把旧默认列
		// 一并算进去，否则给旧上游的模型显式选中默认协议会误报连接不存在。
		err := query.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM providers
			WHERE providers.id = ?
			  AND (providers.protocol = ? OR EXISTS (
				SELECT 1 FROM json_each(providers.connections)
				WHERE json_extract(json_each.value, '$.protocol') = ?
			  ))
		)`, model.ProviderID, model.ConnectionProtocol, model.ConnectionProtocol).Scan(&valid)
		if err == nil && !valid {
			return ErrProviderConnectionMissing
		}
		if err != nil {
			return err
		}
	}
	if model.CredentialID != "" {
		var valid bool
		err := query.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM provider_credentials
			WHERE id = ? AND provider_id = ?)`, model.CredentialID, model.ProviderID).Scan(&valid)
		if err == nil && !valid {
			return ErrProviderCredentialMissing
		}
		if err != nil {
			return err
		}
	}
	return nil
}
