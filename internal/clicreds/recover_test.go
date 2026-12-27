package clicreds

import (
	"os"
	"path/filepath"
	"testing"
)

// A crash while the journal was being written leaves it empty. That names no
// account, and must not be read as one that is signed out.
func TestRecoverIgnoresEmptyJournal(t *testing.T) {
	items, _ := fakeKeychain(t)
	state := t.TempDir()
	const live = `{"claudeAiOauth":{"refreshToken":"A"}}`
	items[liveService] = live
	journal := filepath.Join(state, journalName)
	os.WriteFile(journal, nil, 0o600)
	if err := Recover(state); err != nil {
		t.Fatal(err)
	}
	if items[liveService] != live {
		t.Fatalf("live login changed: %q", items[liveService])
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("empty journal left behind")
	}
}
