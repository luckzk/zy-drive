// SPDX-License-Identifier: MPL-2.0
package coldstart

import (
	"bytes"
	"log"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	mu.Lock()
	shell, t0, marked = "", time.Time{}, map[string]bool{}
	mu.Unlock()
	return &buf
}

func TestDisabledByDefault(t *testing.T) {
	buf := capture(t)
	os.Unsetenv("ZYDRIVE_COLD_START_PROBE")
	Start("swift")
	Mark("first-rpc")
	if buf.Len() != 0 {
		t.Fatalf("disabled probe logged: %s", buf.String())
	}
}

func TestStagesLoggedOnce(t *testing.T) {
	buf := capture(t)
	t.Setenv("ZYDRIVE_COLD_START_PROBE", "1")
	os.Unsetenv("ZYDRIVE_COLD_START_T0_MS")
	Start("swift")
	Mark("core-ready")
	Mark("core-ready")
	Mark("first-rpc")
	out := buf.String()
	for _, want := range []string{
		"[cold-start] shell=swift stage=process-start elapsed_ms=",
		"[cold-start] shell=swift stage=core-ready elapsed_ms=",
		"[cold-start] shell=swift stage=first-rpc elapsed_ms=",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "stage=core-ready") != 1 {
		t.Fatalf("core-ready logged more than once:\n%s", out)
	}
}

func TestShellT0Override(t *testing.T) {
	buf := capture(t)
	t.Setenv("ZYDRIVE_COLD_START_PROBE", "1")
	t.Setenv("ZYDRIVE_COLD_START_T0_MS",
		strconv.FormatInt(time.Now().Add(-2*time.Second).UnixMilli(), 10))
	Start("swift")
	if !strings.Contains(buf.String(), "elapsed_ms=2") {
		t.Fatalf("t0 override not applied (want ~2000ms): %s", buf.String())
	}
}
