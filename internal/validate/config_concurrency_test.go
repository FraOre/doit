package validate

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestConcurrentDeveloperLimit(t *testing.T) {
	if got := defaultLimits().ConcurrentDevelopers; got != 1 {
		t.Fatalf("default developer concurrency = %d, want 1", got)
	}
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"1", 1},
		{fmt.Sprint(MaxConcurrentDevelopers), MaxConcurrentDevelopers},
		{"0", 0},
		{fmt.Sprint(MaxConcurrentDevelopers + 1), 0},
		{"\"2\"", 0},
		{"null", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			limits := defaultLimits()
			raw := json.RawMessage(fmt.Sprintf(`{"concurrent_developers":%s}`, tc.value))
			err := parseLimits(raw, &limits)
			if tc.want == 0 {
				if err == nil {
					t.Fatalf("accepted invalid developer concurrency %s", tc.value)
				}
			} else if err != nil || limits.ConcurrentDevelopers != tc.want {
				t.Fatalf("developer concurrency = %d, want %d: %v", limits.ConcurrentDevelopers, tc.want, err)
			}
		})
	}
}
