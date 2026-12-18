package library

import (
	"context"
	"testing"
)

func TestResolveAutoQueueModePreservesLegacyPreference(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	mode, err := ResolveAutoQueueMode(ctx, db, AutoQueueDiscovered)
	if err != nil || mode != AutoQueueDiscovered {
		t.Fatalf("default mode = %q, %v; want discovered", mode, err)
	}

	if err := db.SetSetting(ctx, SettingKeyAutoQueueNewBooks, "true"); err != nil {
		t.Fatal(err)
	}
	mode, err = ResolveAutoQueueMode(ctx, db, AutoQueueOff)
	if err != nil || mode != AutoQueueMissing {
		t.Fatalf("legacy enabled mode = %q, %v; want missing", mode, err)
	}

	if err := db.SetSetting(ctx, SettingKeyAutoQueueMode, string(AutoQueueDiscovered)); err != nil {
		t.Fatal(err)
	}
	mode, err = ResolveAutoQueueMode(ctx, db, AutoQueueOff)
	if err != nil || mode != AutoQueueDiscovered {
		t.Fatalf("explicit mode = %q, %v; want discovered", mode, err)
	}

	if err := db.SetSetting(ctx, SettingKeyAutoQueueMode, "invalid"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveAutoQueueMode(ctx, db, AutoQueueOff); err == nil {
		t.Fatal("invalid explicit mode should return an error")
	}
}
