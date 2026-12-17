package library

import (
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	audibleCooldownBase = time.Minute
	audibleCooldownMax  = time.Hour
)

// audibleCooldownDeadline honors server guidance without capping it. The
// exponential bound applies only to fallback delays when guidance is absent
// or invalid.
func audibleCooldownDeadline(now time.Time, retryAfter string, failures int, jitter func(int64) int64) (time.Time, error) {
	value := strings.TrimSpace(retryAfter)
	if value != "" {
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
			if seconds == 0 {
				value = ""
			} else {
				// A persisted timestamp must be representable by the database and
				// RFC3339; refusing an impossible deadline is safer than retrying early.
				maxSeconds := uint64(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC).Unix() - now.Unix())
				if seconds > maxSeconds {
					return time.Time{}, fmt.Errorf("Retry-After exceeds the supported timestamp range")
				}
				return time.Unix(now.Unix()+int64(seconds), int64(now.Nanosecond())).UTC(), nil
			}
		} else if allDecimalDigits(value) {
			return time.Time{}, fmt.Errorf("Retry-After exceeds the supported timestamp range")
		}
		if deadline, err := http.ParseTime(value); err == nil {
			if deadline.After(now) {
				return deadline.UTC(), nil
			}
			value = ""
		}
	}

	delay := audibleCooldownBase
	for i := 1; i < failures && delay < audibleCooldownMax; i++ {
		delay *= 2
		if delay > audibleCooldownMax {
			delay = audibleCooldownMax
		}
	}
	// Equal jitter avoids zero-delay retries while retaining the cap.
	half := delay / 2
	return now.Add(half + time.Duration(jitter(int64(delay-half)+1))).UTC(), nil
}

func allDecimalDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func audibleCooldownJitter(n int64) int64 {
	return rand.Int63n(n)
}
