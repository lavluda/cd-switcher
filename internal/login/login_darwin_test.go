package login

import (
	"os"
	"path/filepath"
	"testing"
)

// The app calls Enable on every start. Talking to launchd there would stop
// the copy launchd itself started at login, or start a second one.
func TestEnableAndDisableLeaveLaunchdAlone(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+":/bin")
	called := filepath.Join(bin, "called")
	script := "#!/bin/sh\necho \"$@\" >>'" + called + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "launchctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	if _, err := os.Stat(plist); err != nil {
		t.Fatal(err)
	}
	if err := Disable(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Fatal("plist left behind")
	}
	if b, _ := os.ReadFile(called); len(b) > 0 {
		t.Fatalf("launchctl was called:\n%s", b)
	}
}
