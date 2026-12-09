package wake_test

import (
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

func TestDefaultInFlightTTLIs30s(t *testing.T) {
	if got := wake.DefaultConfig().InFlightTTL; got != 30*time.Second {
		t.Fatalf("InFlightTTL default = %v, want 30s", got)
	}
}
