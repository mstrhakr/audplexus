package library

import (
	"strings"
	"testing"
	"time"
)

func TestAudibleCooldownServerGuidance(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		retryAfter string
		want       time.Time
	}{
		{"seconds", "7200", now.Add(2 * time.Hour)},
		{"date", "Thu, 17 Dec 2026 15:00:00 GMT", now.Add(3 * time.Hour)},
		{"zero", "0", now},
		{"past date", "Wed, 16 Dec 2026 12:00:00 GMT", now},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := audibleCooldownDeadline(now, tt.retryAfter, 10, func(int64) int64 {
				t.Fatal("server guidance must not use fallback jitter")
				return 0
			})
			if err != nil || !got.Equal(tt.want) {
				t.Fatalf("deadline = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestAudibleCooldownFallbackAndOverflow(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, header := range []string{"", "invalid", "-10"} {
		first, err := audibleCooldownDeadline(now, header, 1, func(n int64) int64 { return n - 1 })
		if err != nil || !first.Equal(now.Add(time.Minute)) {
			t.Fatalf("first fallback for %q = %v, %v", header, first, err)
		}
		capped, err := audibleCooldownDeadline(now, header, 100, func(n int64) int64 { return n - 1 })
		if err != nil || !capped.Equal(now.Add(time.Hour)) {
			t.Fatalf("capped fallback for %q = %v, %v", header, capped, err)
		}
		earliest, err := audibleCooldownDeadline(now, header, 1, func(int64) int64 { return 0 })
		if err != nil || !earliest.Equal(now.Add(30*time.Second)) {
			t.Fatalf("earliest fallback for %q = %v, %v", header, earliest, err)
		}
	}
	if _, err := audibleCooldownDeadline(now, strings.Repeat("9", 30), 1, func(int64) int64 { return 0 }); err == nil {
		t.Fatal("unrepresentable server guidance must not cause an early retry")
	}
}
