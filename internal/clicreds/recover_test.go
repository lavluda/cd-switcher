package clicreds

import (
	"errors"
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

// After a failed Restore the live login is still the previous account's, so
// callers must be told not to save it under the new one.
func TestPendingUntilRestoreFinishes(t *testing.T) {
	items, _ := fakeKeychain(t)
	state := t.TempDir()
	items[liveService] = `{"claudeAiOauth":{"refreshToken":"A"}}`
	items[storedService("b")] = `{"claudeAiOauth":{"refreshToken":"B"}}`
	if Pending(state) {
		t.Fatal("pending before any switch")
	}
	works := write
	write = func(_, _, _ string) error { return errors.New("locked") }
	if _, err := Restore(state, "b"); err == nil || !Pending(state) {
		t.Fatalf("err = %v, pending = %v after a failed restore", err, Pending(state))
	}
	write = works
	if _, err := Restore(state, "b"); err != nil || Pending(state) {
		t.Fatalf("err = %v, pending = %v after a finished restore", err, Pending(state))
	}
	if got := items[liveService]; got != `{"claudeAiOauth":{"refreshToken":"B"}}` {
		t.Fatalf("live = %s", got)
	}
}
