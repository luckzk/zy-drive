// SPDX-License-Identifier: MPL-2.0
package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

// The Agent's standard logger must redact (journald/log file
// is what users paste into bug reports), while ordinary
// lines pass through.
func TestInstallLogRedaction(t *testing.T) {
	defer log.SetOutput(os.Stderr)
	var buf bytes.Buffer
	installLogRedaction(&buf)
	log.Printf("changefeed: Get https://graph.microsoft.com/delta?token=SECRETDELTA123 failed")
	log.Printf("zy-drive agent on http://127.0.0.1:8080")
	out := buf.String()
	if strings.Contains(out, "SECRETDELTA123") {
		t.Errorf("agent log leaked delta token:\n%s", out)
	}
	if !strings.Contains(out, "token=***") {
		t.Errorf("agent log missing mask:\n%s", out)
	}
	if !strings.Contains(out, "zy-drive agent on http://127.0.0.1:8080") {
		t.Errorf("ordinary agent log line changed:\n%s", out)
	}
}
