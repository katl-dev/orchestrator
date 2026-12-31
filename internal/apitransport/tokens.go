package apitransport

import (
	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
)

// DecodeTokens converts and validates a usage map received on the wire.
func DecodeTokens(byModel map[string]*apiv1.Tokens) (map[string]agent.Tokens, bool) {
	usage := make(map[string]agent.Tokens, len(byModel))
	for model, tokens := range byModel {
		value := agent.Tokens{
			Input:              tokens.GetInput(),
			Output:             tokens.GetOutput(),
			CacheRead:          tokens.GetCacheRead(),
			CacheWriteShort:    tokens.GetCacheWriteShort(),
			CacheWriteLong:     tokens.GetCacheWriteLong(),
			CacheWriteUnstated: tokens.GetCacheWriteUnstated(),
		}
		if value.Input < 0 || value.Output < 0 || value.CacheRead < 0 || value.CacheWriteShort < 0 ||
			value.CacheWriteLong < 0 || value.CacheWriteUnstated < 0 {
			return nil, false
		}
		usage[model] = value
	}
	return usage, true
}
