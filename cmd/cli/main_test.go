// SPDX-License-Identifier: MPL-2.0
package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
)

// CLI result output (fmt) is the user's own listing and stays
// untouched; the standard logger (provider libraries) and
// the fatal error line are redacted.
func TestCLIErrorRedaction(t *testing.T) {
	defer log.SetOutput(os.Stderr)
	var buf bytes.Buffer
	installLogRedaction(&buf)
	log.Printf("s3: Get https://bucket.example.com/k?X-Amz-Signature=SECRETSIG123: 403")
	if strings.Contains(buf.String(), "SECRETSIG123") {
		t.Errorf("cli log leaked signature:\n%s", buf.String())
	}
	got := fatalText(errors.New("s3 list: Authorization: Bearer SECRETBEARER456 rejected"))
	if strings.Contains(got, "SECRETBEARER456") || !strings.HasPrefix(got, "zy-drive: ") {
		t.Errorf("fatalText = %q, want redacted with prefix", got)
	}
	if plain := fatalText(errors.New("bucket is required")); plain != "zy-drive: bucket is required" {
		t.Errorf("fatalText ordinary = %q, want unchanged", plain)
	}
}
