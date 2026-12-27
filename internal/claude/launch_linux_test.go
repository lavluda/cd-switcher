package claude

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A Claude started here is our child. Left unreaped after it exits, it stays
// in the process list as "claude-desktop" and the next Quit never finishes.
func TestLaunchedClaudeIsReaped(t *testing.T) {
	if running, err := IsRunning(); err != nil || running {
		t.Skipf("Claude Desktop is running here (%v)", err)
	}
	b, err := os.ReadFile("/bin/true")
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude-desktop"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if err := launch(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if running, err := IsRunning(); err == nil && !running {
			return
		}
	}
	t.Fatal("exited Claude Desktop still counts as running")
}
