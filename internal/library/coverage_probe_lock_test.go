package library

import (
	"context"
	"errors"
	"testing"
)

func TestLibraryCoverageProbeExcludesSync(t *testing.T) {
	service := NewSyncService(nil, nil, "")
	if _, err := service.QuickSyncForLibraryCoverageProbe(context.Background()); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("probe sync without lock error = %v, want %v", err, ErrSyncInProgress)
	}
	if !service.BeginLibraryCoverageProbe() {
		t.Fatal("first coverage probe should acquire the lock")
	}
	if service.BeginLibraryCoverageProbe() {
		t.Fatal("second coverage probe acquired the lock")
	}
	if _, err := service.runSync(context.Background(), SyncModeQuick); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("runSync error = %v, want %v", err, ErrSyncInProgress)
	}

	service.EndLibraryCoverageProbe()
	if !service.BeginLibraryCoverageProbe() {
		t.Fatal("coverage probe lock was not released")
	}
	service.EndLibraryCoverageProbe()
}
