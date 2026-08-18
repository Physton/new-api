package model

import (
	"errors"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

// namespacePattern restricts namespace identifiers to lowercase ASCII letters,
// digits, hyphen and underscore. The regex is anchored so that callers do not
// need to double-check the match scope.
var namespacePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

// NormalizeNamespace trims surrounding whitespace and lowercases the namespace
// value so that `Provider-A` and `provider-a` cannot be registered by two
// different channels at the same time. Returns the empty string when the input
// is empty or whitespace-only.
func NormalizeNamespace(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsValidNamespace reports whether a normalized namespace satisfies the
// `^[a-z0-9_-]+$` pattern enforced by the API contract.
func IsValidNamespace(namespace string) bool {
	if namespace == "" {
		return false
	}
	return namespacePattern.MatchString(namespace)
}

// GetRegisteredNamespaces returns the set of currently-registered channel
// namespaces (lowercased) keyed by namespace name. The value is the channel id
// that owns the namespace. It scans the in-memory `channelsIDM` cache under a
// read lock, which is O(n) in the number of channels and intentionally avoids
// touching `InitChannelCache`/`CacheUpdateChannel` to keep upstream merge
// conflicts minimal (see implementation plan §4.10).
//
// When the in-memory cache is disabled (common.MemoryCacheEnabled == false) or
// not yet populated, the function falls back to a DB query so that namespace
// routing still works on workers that disabled the memory cache.
func GetRegisteredNamespaces() map[string]int {
	if common.MemoryCacheEnabled {
		channelSyncLock.RLock()
		if channelsIDM != nil {
			result := make(map[string]int, len(channelsIDM))
			for _, channel := range channelsIDM {
				if channel == nil || !channel.IsNamespaceEnabled() {
					continue
				}
				ns := channel.GetNamespace()
				if ns == "" {
					continue
				}
				// Namespace uniqueness is enforced by ValidateNamespaceUniqueness
				// at write time, so first-wins here is just a defensive guard.
				if _, exists := result[ns]; !exists {
					result[ns] = channel.Id
				}
			}
			channelSyncLock.RUnlock()
			return result
		}
		channelSyncLock.RUnlock()
	}

	// Fallback: query DB directly.
	var channels []Channel
	err := DB.Select("id, namespace, namespace_enabled").Find(&channels).Error
	if err != nil {
		common.SysError("GetRegisteredNamespaces: failed to query channels: " + err.Error())
		return map[string]int{}
	}
	result := make(map[string]int, len(channels))
	for i := range channels {
		c := channels[i]
		if !c.IsNamespaceEnabled() {
			continue
		}
		ns := c.GetNamespace()
		if ns == "" {
			continue
		}
		if _, exists := result[ns]; !exists {
			result[ns] = c.Id
		}
	}
	return result
}

// ValidateNamespaceUniqueness checks that no other channel (excluding the one
// identified by excludeId) has registered the same namespace. Callers must
// pass an already-normalized namespace value.
func ValidateNamespaceUniqueness(namespace string, excludeId int) error {
	if namespace == "" {
		return nil
	}
	var count int64
	err := DB.Model(&Channel{}).
		Where("namespace = ? AND id != ?", namespace, excludeId).
		Count(&count).Error
	if err != nil {
		return err
	}
	if count > 0 {
		return errors.New("namespace already in use by another channel")
	}
	return nil
}
