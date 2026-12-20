// SPDX-License-Identifier: MPL-2.0
package crashlog

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenCapturesStderrAndRedactsPrevious: a previous
// run's raw crash dump (with a token-bearing URL) is
// masked at startup, the marker lands, plain os.Stderr
// writes are captured, and the file is 0600.
func TestOpenCapturesStderrAndRedactsPrevious(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	prev := "panic: boom https://example.com/cb?access_token=FAKESECRET123&x=1\n" +
		"goroutine 1 [running]:\n"
	if err := os.WriteFile(path, []byte(prev), 0o644); err != nil {
		t.Fatal(err)
	}
	sink, err := Open(dir, "9.9.9-test")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stderr, "raw stderr line")
	sink.Close()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if strings.Contains(got, "FAKESECRET123") {
		t.Fatalf("previous crash dump not redacted:\n%s", got)
	}
	if !strings.Contains(got, "panic: boom") || !strings.Contains(got, "access_token=***") {
		t.Fatalf("redaction ate the diagnostic skeleton:\n%s", got)
	}
	if !strings.Contains(got, "zy-drive desktop 9.9.9-test") {
		t.Fatalf("startup marker missing:\n%s", got)
	}
	if !strings.Contains(got, "raw stderr line") {
		t.Fatalf("os.Stderr write not captured:\n%s", got)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("perm = %o, want 600", perm)
	}
}

// TestOpenRotatesOversized: past 10MB the old file moves
// to .1 (redacted) and a fresh capture starts.
func TestOpenRotatesOversized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	big := strings.Repeat("x", maxSize+1) + "\n"
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	sink, err := Open(dir, "9.9.9-test")
	if err != nil {
		t.Fatal(err)
	}
	sink.Close()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 4096 || !strings.Contains(string(raw), "started") {
		t.Fatalf("fresh capture should hold only the marker, got %d bytes", len(raw))
	}
}

// TestCrashHelperProcess is re-exec'ed by
// TestUnhandledPanicLandsInFile; in a normal run it does
// nothing.
func TestCrashHelperProcess(t *testing.T) {
	dir := os.Getenv("CRASHLOG_TEST_DIR")
	if dir == "" {
		return
	}
	if _, err := Open(dir, "9.9.9-test"); err != nil {
		fmt.Fprintln(os.Stderr, "open failed:", err)
		os.Exit(3)
	}
	panic("simulated fatal: concurrent map iteration and map write")
}

// TestUnhandledPanicLandsInFile proves the whole point:
// an unhandled panic's runtime dump — which bypasses the
// standard logger — ends up in desktop-stderr.log.
func TestUnhandledPanicLandsInFile(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), "CRASHLOG_TEST_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("helper should have crashed; output:\n%s", out)
	}
	raw, rerr := os.ReadFile(filepath.Join(dir, FileName))
	if rerr != nil {
		t.Fatal(rerr)
	}
	got := string(raw)
	if !strings.Contains(got, "panic: simulated fatal: concurrent map iteration and map write") {
		t.Fatalf("panic dump missing from capture file:\n%s", got)
	}
	if !strings.Contains(got, "goroutine") {
		t.Fatalf("goroutine stack missing from capture file:\n%s", got)
	}
}
