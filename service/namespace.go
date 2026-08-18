package service

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

// ParseNamespaceModel splits a request model name into `(namespace, upstreamModel, ok)`.
// The split happens on the first `/`. To avoid mistaking ordinary model names that
// contain a slash (e.g. `meta/llama-3`) for namespace routing, the function only
// reports `ok=true` when the first segment is a *registered* channel namespace.
//
// Examples (assuming namespace `a` is registered):
//
//	"a/gpt-4"           -> ("a", "gpt-4", true)
//	"a/provider/model"  -> ("a", "provider/model", true)   // §37: only the first `/` splits
//	"gpt-4"             -> ("",  "gpt-4", false)
//	"meta/llama-3"      -> ("",  "meta/llama-3", false)     // not a registered namespace
func ParseNamespaceModel(modelName string, registered map[string]int) (namespace, upstreamModel string, ok bool) {
	if modelName == "" {
		return "", modelName, false
	}
	idx := strings.Index(modelName, "/")
	if idx <= 0 {
		// no slash, or leading slash — treat as ordinary model name
		return "", modelName, false
	}
	ns := modelName[:idx]
	if registered == nil {
		return "", modelName, false
	}
	if _, exists := registered[ns]; !exists {
		// First segment is not a registered namespace: keep the model as-is so
		// that legitimate `meta/llama-3` style names still work as ordinary
		// models (risk 6 in the implementation plan).
		return "", modelName, false
	}
	upstream := modelName[idx+1:]
	if upstream == "" {
		// `a/` with empty model — not a valid namespace request
		return "", modelName, false
	}
	return ns, upstream, true
}

// ResolveNamespaceModel inspects the request model, splits it into
// `(namespace, upstream)` when applicable, and stores three context keys:
//
//   - ContextKeyNamespace:    the namespace (`a`) when matched, "" otherwise
//   - ContextKeyOriginalModel: the stripped model (`gpt-4`) used for billing
//   - ContextKeyRoutingModel:  the raw request model used for channel
//     selection (`a/gpt-4` when matched, raw otherwise)
//
// For ordinary (non-namespace) requests OriginalModel == RoutingModel == raw,
// preserving the legacy behavior. The function is intentionally side-effect
// only and returns nothing so the distributor call site stays at one line.
func ResolveNamespaceModel(c *gin.Context, requestModel string) {
	if requestModel == "" {
		return
	}
	registered := model.GetRegisteredNamespaces()
	ns, upstream, matched := ParseNamespaceModel(requestModel, registered)
	if !matched {
		common.SetContextKey(c, constant.ContextKeyNamespace, "")
		common.SetContextKey(c, constant.ContextKeyOriginalModel, requestModel)
		common.SetContextKey(c, constant.ContextKeyRoutingModel, requestModel)
		return
	}
	common.SetContextKey(c, constant.ContextKeyNamespace, ns)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, upstream)
	common.SetContextKey(c, constant.ContextKeyRoutingModel, requestModel)
}
