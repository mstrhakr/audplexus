package library

import (
	"context"
	"fmt"
	"strings"

	"github.com/mstrhakr/audplexus/internal/database"
)

const (
	// SettingKeyAutoQueueNewBooks controls whether sync runs automatically queue
	// books that end up in "new" status.
	SettingKeyAutoQueueNewBooks = "sync_auto_queue_new"
	SettingKeyAutoQueueMode     = "sync_auto_queue_mode"

	// SettingKeyCoverageBasis controls whether coverage percentages use all
	// library items or only available items (all minus unavailable).
	SettingKeyCoverageBasis = "coverage_basis"

	CoverageBasisAll       = "all"
	CoverageBasisAvailable = "available"
)

type AutoQueueMode string

const (
	AutoQueueOff        AutoQueueMode = "off"
	AutoQueueDiscovered AutoQueueMode = "discovered"
	AutoQueueMissing    AutoQueueMode = "missing"
)

func ParseAutoQueueMode(value string) (AutoQueueMode, bool) {
	mode := AutoQueueMode(strings.TrimSpace(strings.ToLower(value)))
	switch mode {
	case AutoQueueOff, AutoQueueDiscovered, AutoQueueMissing:
		return mode, true
	default:
		return "", false
	}
}

// ResolveAutoQueueMode preserves the legacy boolean until an explicit mode
// has been saved. A legacy enabled setting meant Queue Missing.
func ResolveAutoQueueMode(ctx context.Context, db database.Database, fallback AutoQueueMode) (AutoQueueMode, error) {
	value, err := db.GetSetting(ctx, SettingKeyAutoQueueMode)
	if err != nil {
		return "", fmt.Errorf("read auto-queue mode: %w", err)
	}
	if value != "" {
		mode, ok := ParseAutoQueueMode(value)
		if !ok {
			return "", fmt.Errorf("invalid auto-queue mode %q", value)
		}
		return mode, nil
	}

	legacy, err := db.GetSetting(ctx, SettingKeyAutoQueueNewBooks)
	if err != nil {
		return "", fmt.Errorf("read legacy auto-queue setting: %w", err)
	}
	switch strings.TrimSpace(strings.ToLower(legacy)) {
	case "true", "1":
		return AutoQueueMissing, nil
	case "false", "0":
		return AutoQueueOff, nil
	case "":
		if mode, ok := ParseAutoQueueMode(string(fallback)); ok {
			return mode, nil
		}
		return AutoQueueOff, nil
	default:
		return "", fmt.Errorf("invalid legacy auto-queue setting %q", legacy)
	}
}
