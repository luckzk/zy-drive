// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeOpenWithApps(t *testing.T) {
	got := normalizeOpenWithApps([]OpenWithApp{
		{Name: "TextEdit", Path: "/System/Applications/TextEdit.app"},
		{Name: "ZyDrive", Path: "/Applications/ZyDrive.app", IsDefault: true},
		{Name: "Preview", Path: "/System/Applications/Preview.app", IsDefault: true},
		{Name: "TextEdit", Path: "/System/Applications/TextEdit.app"},
		{Name: "", Path: "/Applications/Ghost.app"},
		{Name: "NoPath", Path: ""},
		{Name: "Other", Path: "/Applications/Other.app", IsDefault: true},
	})
	want := []OpenWithApp{
		{Name: "Preview", Path: "/System/Applications/Preview.app", IsDefault: true},
		{Name: "TextEdit", Path: "/System/Applications/TextEdit.app"},
		{Name: "Other", Path: "/Applications/Other.app"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalize = %+v, want %+v", got, want)
	}
	if got := normalizeOpenWithApps(nil); len(got) != 0 {
		t.Fatalf("normalize(nil) = %+v, want empty", got)
	}
}

func TestListOpenWithAppsFallbackAndHook(t *testing.T) {
	a := newTestApp(t)
	apps, err := a.ListOpenWithApps(context.Background(), "a.docx")
	if err != nil || len(apps) != 1 || apps[0].Path != "" || !apps[0].IsDefault {
		t.Fatalf("no-hook list = %+v, %v; want single default entry", apps, err)
	}
	a.SetOpenWithAppsHook(func(ctx context.Context, fileName string) ([]OpenWithApp, error) {
		if fileName != "a.docx" {
			t.Fatalf("hook fileName = %q", fileName)
		}
		return []OpenWithApp{{Name: "Word", Path: "/Applications/Word.app", IsDefault: true}}, nil
	})
	apps, err = a.ListOpenWithApps(context.Background(), "a.docx")
	if err != nil || len(apps) != 1 || apps[0].Name != "Word" {
		t.Fatalf("hook list = %+v, %v", apps, err)
	}
	a.SetOpenWithAppsHook(func(ctx context.Context, fileName string) ([]OpenWithApp, error) {
		return nil, errors.New("shell gone")
	})
	if _, err := a.ListOpenWithApps(context.Background(), "a.docx"); err == nil {
		t.Fatal("hook error must surface")
	}
}

func TestOpenWithCommand(t *testing.T) {
	cases := []struct {
		goos, path, appPath string
		wantName            string
		wantArgs            []string
	}{
		{"darwin", "/tmp/a.docx", "/Applications/Word.app", "open", []string{"-a", "/Applications/Word.app", "/tmp/a.docx"}},
		{"darwin", "/tmp/a.docx", "", "open", []string{"/tmp/a.docx"}},
		{"windows", `C:\tmp\a.docx`, "", "cmd", []string{"/c", "start", "", `C:\tmp\a.docx`}},
		{"linux", "/tmp/a.docx", "", "xdg-open", []string{"/tmp/a.docx"}},
	}
	for _, c := range cases {
		name, args := openWithCommand(c.goos, c.path, c.appPath)
		if name != c.wantName || !reflect.DeepEqual(args, c.wantArgs) {
			t.Fatalf("openWithCommand(%s) = %s %v, want %s %v", c.goos, name, args, c.wantName, c.wantArgs)
		}
	}
}

// TestRunLauncherWaitsForExitCode: a launcher that fails must
// surface as an error — Start()-only reported "已用 X 打开" for
// apps that then refused the file.
func TestRunLauncherWaitsForExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh not available")
	}
	if err := runLauncher("sh", "-c", "exit 0"); err != nil {
		t.Fatalf("exit 0 launcher: %v", err)
	}
	err := runLauncher("sh", "-c", "echo nope >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("failing launcher err = %v, want exit error carrying stderr for the log", err)
	}
}
