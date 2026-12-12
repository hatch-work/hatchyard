package console

import (
	"testing"
	"time"
)

// The test consoles connect with a short dial timeout (newEnvWith); a real
// one, which never sets it, waits the full gatewayTimeout, and a setting
// longer than that is not taken.
func TestGatewayDialTimeout(t *testing.T) {
	for _, tc := range []struct {
		set, want time.Duration
	}{
		{0, gatewayTimeout},
		{500 * time.Millisecond, 500 * time.Millisecond},
		{time.Minute, gatewayTimeout},
	} {
		s := &Server{gatewayDialTimeout: tc.set}
		if got := s.dialTimeout(); got != tc.want {
			t.Errorf("gatewayDialTimeout %v: dial timeout %v, want %v", tc.set, got, tc.want)
		}
	}
	if gatewayTimeout != 10*time.Second {
		t.Errorf("gatewayTimeout is %v, want 10s", gatewayTimeout)
	}
}
