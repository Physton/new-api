package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNamespaceAbilitiesPreserveSlashInUpstreamModel locks down the namespace
// ability expansion for upstream model names that themselves contain a slash
// (e.g. `deepseek/deepseek-v4-flash`). The namespaced row must be
// `{ns}/{model}` (e.g. `aa/deepseek/deepseek-v4-flash`) instead of being
// dropped, while a model already prefixed with the channel's own namespace
// must not be double-prefixed.
func TestNamespaceAbilitiesPreserveSlashInUpstreamModel(t *testing.T) {
	require.NoError(t, DB.Exec("DELETE FROM abilities").Error)
	require.NoError(t, DB.Exec("DELETE FROM channels").Error)

	namespace := "aa"
	namespaceEnabled := true
	channel := &Channel{
		Id:               9001,
		Type:             constant.ChannelTypeOpenAI,
		Key:              "ns-key",
		Status:           common.ChannelStatusEnabled,
		Name:             "namespace-channel",
		Models:           "deepseek/deepseek-v4-flash,gpt-4,aa/already-prefixed",
		Group:            "default",
		Namespace:        &namespace,
		NamespaceEnabled: &namespaceEnabled,
	}
	require.NoError(t, DB.Create(channel).Error)
	require.NoError(t, channel.UpdateAbilities(nil))

	var models []string
	require.NoError(t, DB.Table("abilities").
		Where("channel_id = ?", channel.Id).
		Distinct("model").
		Pluck("model", &models).Error)
	got := make(map[string]struct{}, len(models))
	for _, m := range models {
		got[m] = struct{}{}
	}

	// Bare slash-containing upstream model stays registered as-is.
	assert.Contains(t, got, "deepseek/deepseek-v4-flash")
	// The namespace row keeps the full slash-containing upstream name.
	assert.Contains(t, got, "aa/deepseek/deepseek-v4-flash")
	// Ordinary models still get both bare and namespaced rows.
	assert.Contains(t, got, "gpt-4")
	assert.Contains(t, got, "aa/gpt-4")
	// A model already prefixed with the channel namespace is not double-prefixed.
	assert.NotContains(t, got, "aa/aa/already-prefixed")
}
