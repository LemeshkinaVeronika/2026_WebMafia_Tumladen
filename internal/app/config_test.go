package app

import (
	"testing"
	"time"
)

func TestMatchTimerRecoveryInterval(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    time.Duration
		wantErr bool
	}{
		{"", 5 * time.Second, false},
		{"2s", 2 * time.Second, false},
		{"0s", 0, true},
		{"-1s", 0, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("JWT_SECRET", "test-secret")
			t.Setenv("MATCH_TIMER_RECOVERY_INTERVAL", tc.value)
			cfg, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatal("non-positive recovery interval must fail configuration")
				}
				return
			}
			if err != nil || cfg.MatchTimerRecoveryInterval != tc.want {
				t.Fatalf("Load() = (%#v, %v), want interval %s", cfg, err, tc.want)
			}
		})
	}
}
