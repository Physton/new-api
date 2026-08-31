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

// TestNamespaceChannelSelectionViaMemoryCache locks down the fix for the bug
// where /v1/models listed `unlimit/glm-5.2` (because the abilities table had
// the namespaced row) but actual chat requests failed with
// "No available channel for model unlimit/glm-5.2" because the in-memory
// group2model2channels cache used by GetRandomSatisfiedChannel only knew the
// bare `glm-5.2` name.
//
// The namespace channel (A) and a sibling non-namespace channel (B) both
// expose `glm-5.2` under group `vibecoding`. A namespace request
// `unlimit/glm-5.2` must resolve to channel A only (precise routing), while a
// bare `glm-5.2` request must still load-balance across A and B.
func TestNamespaceChannelSelectionViaMemoryCache(t *testing.T) {
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		require.NoError(t, DB.Exec("DELETE FROM abilities").Error)
		require.NoError(t, DB.Exec("DELETE FROM channels").Error)
		InitChannelCache()
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
	})

	require.NoError(t, DB.Exec("DELETE FROM abilities").Error)
	require.NoError(t, DB.Exec("DELETE FROM channels").Error)

	namespace := "unlimit"
	namespaceEnabled := true
	channelA := &Channel{
		Id:               9101,
		Type:             constant.ChannelTypeOpenAI,
		Key:              "ns-key",
		Status:           common.ChannelStatusEnabled,
		Name:             "namespace-channel-A",
		Models:           "glm-5.2",
		Group:            "vibecoding",
		Namespace:        &namespace,
		NamespaceEnabled: &namespaceEnabled,
	}
	require.NoError(t, DB.Create(channelA).Error)
	require.NoError(t, channelA.UpdateAbilities(nil))

	channelB := &Channel{
		Id:     9102,
		Type:   constant.ChannelTypeOpenAI,
		Key:    "plain-key",
		Status: common.ChannelStatusEnabled,
		Name:   "plain-channel-B",
		Models: "glm-5.2",
		Group:  "vibecoding",
	}
	require.NoError(t, DB.Create(channelB).Error)
	require.NoError(t, channelB.UpdateAbilities(nil))

	// Rebuild the in-memory cache so the namespaced entries are registered.
	InitChannelCache()

	// Namespace request must resolve to channel A only (precise routing).
	got, err := GetRandomSatisfiedChannel("vibecoding", "unlimit/glm-5.2", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, channelA.Id, got.Id, "namespace request unlimit/glm-5.2 must route to the namespace channel A")

	// Bare model request must still find a channel (A or B) — regression guard
	// that the namespace registration did not break bare model load balancing.
	got, err = GetRandomSatisfiedChannel("vibecoding", "glm-5.2", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Contains(t, []int{channelA.Id, channelB.Id}, got.Id)

	// A namespace that is not registered must not be split — `other/glm-5.2`
	// has no channel and must return nil (not fall back to bare `glm-5.2`).
	got, err = GetRandomSatisfiedChannel("vibecoding", "other/glm-5.2", 0, nil)
	require.NoError(t, err)
	assert.Nil(t, got, "unregistered namespace prefix must not fall back to bare model")
}
