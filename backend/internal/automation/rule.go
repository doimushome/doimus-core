package automation

import (
	"github.com/doimus/backend/internal/registry"
)

// Type aliases keep the automation package's public API stable while the
// canonical definitions live in the registry package (so the storage layer can
// reuse the typed rule without an import cycle).
type When = registry.When
type ThenAction = registry.ThenAction
type ReportStateAction = registry.ReportStateAction
type NotifyAction = registry.NotifyAction
type NotifyActionButton = registry.NotifyActionButton
type WaitAction = registry.WaitAction
type RuleMetadata = registry.RuleMetadata
type AutomationRule = registry.AutomationRule

// IsGroup is provided by the alias target's method. No redefinition needed.