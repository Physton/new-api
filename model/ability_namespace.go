package model

import (
	"strings"

	"github.com/QuantumNous/new-api/common"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GetNamespacedModels returns the `{namespace}/{model}` names this channel
// exposes when namespace routing is enabled. Models that already carry this
// channel's own namespace prefix are skipped to avoid double-prefixing
// (mirrors the skip logic previously inlined in appendNamespaceAbilities).
// Models that merely contain a slash deeper in the name (e.g.
// `deepseek/deepseek-v4-flash`) are ordinary upstream model names and are
// still prefixed so the namespaced row `a/deepseek/deepseek-v4-flash` is
// registered. Returns nil when namespace routing is disabled or the channel
// has no models.
//
// This helper is shared by two registration paths so they stay in sync:
//
//   - appendNamespaceAbilities writes the namespaced rows into the abilities
//     table (used by /v1/models and the DB-fallback channel selection).
//   - InitChannelCache writes the namespaced entries into the in-memory
//     group2model2channels cache (used by GetRandomSatisfiedChannel, the hot
//     path for channel selection when the memory cache is enabled).
//
// Without the in-memory registration a namespace request like `a/gpt-4`
// would be listed by /v1/models (abilities table has the row) but rejected
// with "No available channel for model a/gpt-4" because the in-memory cache
// only knew the bare `gpt-4` name.
func (channel *Channel) GetNamespacedModels() []string {
	if !channel.IsNamespaceEnabled() {
		return nil
	}
	namespace := channel.GetNamespace()
	if namespace == "" {
		return nil
	}
	models := channel.GetModels()
	if len(models) == 0 {
		return nil
	}
	result := make([]string, 0, len(models))
	for _, model := range models {
		if model == "" {
			continue
		}
		// Skip models that are already prefixed with this channel's own
		// namespace — protects against double-prefixing when an admin
		// manually writes `a/gpt-4` into the Models CSV.
		if strings.HasPrefix(model, namespace+"/") {
			continue
		}
		result = append(result, namespace+"/"+model)
	}
	return result
}

// appendNamespaceAbilities duplicates this channel's abilities under the
// `{namespace}/{model}` form so that namespace routing (`a/gpt-4` -> channel A)
// works through the existing abilities table without bypass.
//
// The function is a no-op when the channel has not opted into namespace
// routing (NamespaceEnabled == false || Namespace == ""). It is invoked as a
// one-line hook at the end of AddAbilities/UpdateAbilities, which means every
// existing caller (channel create/edit, FixAbility, EditChannelByTag,
// upstream model sync) automatically keeps the namespace rows in sync without
// changes to their function bodies.
//
// The `tx` argument is the same DB/tx passed by the caller so namespace rows
// participate in the caller's transaction. `useDB` lets callers pre-resolve
// the DB to use (matching the AddAbilities pattern); when both are nil the
// function silently returns to avoid operating outside a transaction.
func (channel *Channel) appendNamespaceAbilities(tx *gorm.DB, useDB *gorm.DB) error {
	namespacedModels := channel.GetNamespacedModels()
	if len(namespacedModels) == 0 {
		return nil
	}
	groups := channel.GetGroups()
	if len(groups) == 0 {
		return nil
	}

	// Reuse the same OnConflict-do-nothing semantics as AddAbilities so that
	// re-running FixAbility or re-saving an unchanged channel does not fail
	// on duplicate primary keys (Group, Model, ChannelId).
	db := useDB
	if db == nil {
		db = tx
	}
	if db == nil {
		return nil
	}

	abilities := make([]Ability, 0, len(namespacedModels)*len(groups))
	seen := make(map[string]struct{}, len(abilities))
	for _, namespacedModel := range namespacedModels {
		for _, group := range groups {
			key := group + "|" + namespacedModel
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			abilities = append(abilities, Ability{
				Group:     group,
				Model:     namespacedModel,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			})
		}
	}
	if len(abilities) == 0 {
		return nil
	}
	for _, chunk := range lo.Chunk(abilities, 50) {
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error; err != nil {
			return err
		}
	}
	return nil
}
