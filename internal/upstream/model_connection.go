package upstream

import (
	"context"
	"log/slog"

	"github.com/cn-maul/rosetta"
	"github.com/cn-maul/rosetta-gateway/internal/config"
	"github.com/cn-maul/rosetta-gateway/internal/store"
)

type modelConnection struct {
	endpoint string
	protocol string
}

func configureModelConnections(ctx context.Context, provider *ProviderEntry, definition store.Provider, cfg *config.Config, models []store.UpstreamModel, infos []rosetta.ModelInfo, logger *slog.Logger) {
	if len(models) == 0 {
		return
	}
	for _, model := range models {
		resolved, ok := definition.ModelConnection(model)
		if !ok {
			if provider.modelConnections == nil {
				provider.modelConnections = make(map[string]modelConnection)
			}
			provider.modelConnections[model.ID] = modelConnection{}
			continue
		}
		connection := modelConnection{resolved.Endpoint, resolved.Protocol}
		if model.CredentialID != "" {
			if provider.modelCredentials == nil {
				provider.modelCredentials = make(map[string]string)
			}
			provider.modelCredentials[model.ID] = model.CredentialID
		}
		if connection.endpoint == provider.Endpoint && connection.protocol == provider.Protocol {
			continue
		}
		if provider.modelConnections == nil {
			provider.modelConnections = make(map[string]modelConnection)
		}
		provider.modelConnections[model.ID] = connection
		for _, credential := range provider.Credentials {
			addModelClient(ctx, provider, credential, connection, cfg, infos, logger)
		}
	}
}

func addModelClient(ctx context.Context, provider *ProviderEntry, credential *CredentialEntry, connection modelConnection, cfg *config.Config, infos []rosetta.ModelInfo, logger *slog.Logger) {
	if _, exists := credential.connections[connection]; exists {
		return
	}
	entry := *provider
	entry.Endpoint, entry.Protocol = connection.endpoint, connection.protocol
	client, err := buildClient(ctx, &entry, credential.APIKey, cfg, infos...)
	if err != nil {
		logger.Warn("failed to build model connection", "provider", provider.Slug, "protocol", connection.protocol, "error", err)
	}
	if credential.connections == nil {
		credential.connections = make(map[modelConnection]*rosetta.Client)
	}
	credential.connections[connection] = client
}
