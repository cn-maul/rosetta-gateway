package store

import (
	"cmp"
	"context"
	"database/sql"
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

// ConnectionHealth 是一条连接协议最近一次实测的结论。
//
// 它不是运行时健康度：冷却/可用凭据另有一套状态。这里只记录
// 「管理员点过测试，并且当时这条协议通/不通」。
type ConnectionHealth struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	TestedAt  int64  `json:"tested_at"` // 毫秒时间戳，与库内其它时间列同口径
	Message   string `json:"message,omitempty"`
}

// SetProviderConnectionHealth 记录一条连接协议的实测结论。
func (s *Store) SetProviderConnectionHealth(ctx context.Context, providerID, protocol string, health ConnectionHealth) error {
	if protocol == "" {
		return nil
	}
	return s.SetProviderConnectionHealthBatch(ctx, providerID, map[string]ConnectionHealth{protocol: health})
}

// SetProviderConnectionHealthBatch 在同一事务里写入多条协议的实测结论。
//
// 为什么必须是事务内读-改-写：connection_health 是一个 JSON 对象。两次探测
// （例如表单里的「检测协议」与详情页的「测试连接」并发）各自读到旧值再整体
// 写回时，后写的会覆盖先写的 —— 不报错，只是另一条协议的结论凭空消失。
func (s *Store) SetProviderConnectionHealthBatch(ctx context.Context, providerID string, health map[string]ConnectionHealth) error {
	if providerID == "" || len(health) == 0 {
		return nil
	}
	return s.RunTx(ctx, func(ctx context.Context, tx Tx) error {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT connection_health FROM providers WHERE id = ?`, providerID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		merged := make(map[string]ConnectionHealth)
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &merged); err != nil {
				// 坏 JSON 从空 map 重建：不静默保留半截状态，也不让一次
				// 探测把整列写坏卡死（下次探测会重新覆盖成合法值）。
				merged = make(map[string]ConnectionHealth)
			}
		}
		for protocol, item := range health {
			merged[protocol] = item
		}
		encoded, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE providers SET connection_health = ? WHERE id = ?`, string(encoded), providerID)
		return err
	})
}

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
