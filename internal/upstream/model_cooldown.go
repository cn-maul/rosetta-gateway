package upstream

import (
	"crypto/sha256"
	"slices"
	"time"

	"github.com/cn-maul/rosetta"
)

const maxModelCooldowns = 8192

type modelCooldownKey struct {
	credentialID, model string
	connection          modelConnection
	version             [32]byte
}

func (p *Pool) filterModelCredentials(credentials []*CredentialEntry, connection modelConnection, model string, clientFor func(*CredentialEntry) *rosetta.Client) []*CredentialEntry {
	now := time.Now()
	return slices.DeleteFunc(credentials, func(credential *CredentialEntry) bool {
		client := clientFor(credential)
		if client == nil {
			return true
		}
		if len(p.modelCooldowns) == 0 {
			return false
		}
		key := modelCooldownKey{credential.ID, model, modelConnection{client.Endpoint(), connection.protocol}, sha256.Sum256([]byte(credential.APIKey))}
		return now.Before(p.modelCooldowns[key])
	})
}

func (p *Pool) MarkModelCooldown(credentialID string, version [32]byte, endpoint, protocol, model string, duration time.Duration) {
	if duration <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := modelCooldownKey{credentialID, model, modelConnection{endpoint, protocol}, version}
	if p.modelCooldowns == nil {
		p.modelCooldowns = make(map[modelCooldownKey]time.Time)
	}
	now := time.Now()
	if _, exists := p.modelCooldowns[key]; !exists && len(p.modelCooldowns) >= maxModelCooldowns {
		var oldestKey modelCooldownKey
		var oldest time.Time
		for candidate, until := range p.modelCooldowns {
			if !now.Before(until) {
				delete(p.modelCooldowns, candidate)
			} else if oldest.IsZero() || until.Before(oldest) {
				oldestKey, oldest = candidate, until
			}
		}
		if len(p.modelCooldowns) >= maxModelCooldowns {
			delete(p.modelCooldowns, oldestKey)
		}
	}
	if until := now.Add(duration); until.After(p.modelCooldowns[key]) {
		p.modelCooldowns[key] = until
	}
}
