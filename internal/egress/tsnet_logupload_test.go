package egress

import (
	"os"
	"testing"
)

func TestDisableTsnetLogUpload(t *testing.T) {
	t.Setenv("TS_NO_LOGS_NO_SUPPORT", "")
	disableTsnetLogUpload()
	if got := os.Getenv("TS_NO_LOGS_NO_SUPPORT"); got != "true" {
		t.Fatalf("TS_NO_LOGS_NO_SUPPORT = %q, want true", got)
	}
}
