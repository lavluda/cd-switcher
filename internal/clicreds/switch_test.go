package clicreds

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var ids = []string{"a", "b", "c"}

func yes(Question) bool { return true }

// fakeKeychain swaps the Keychain for a map and home for a temp dir.
func fakeKeychain(t *testing.T) (items map[string]string, h string) {
	t.Helper()
	items = map[string]string{}
	h = t.TempDir()
	if err := os.MkdirAll(filepath.Join(h, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldR, oldW, oldD, oldH := read, write, remove, home
	t.Cleanup(func() { read, write, remove, home = oldR, oldW, oldD, oldH })
	read = func(s, _ string) (string, bool, error) { v, ok := items[s]; return v, ok, nil }
	write = func(s, _, d string) error { items[s] = d; return nil }
	remove = func(s, _ string) error { delete(items, s); return nil }
	home = func() (string, error) { return h, nil }
	return items, h
}

func profileDoc(t *testing.T, h string) map[string]json.RawMessage {
	t.Helper()
	doc, err := readJSONFile(filepath.Join(h, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// compact makes indented JSON comparable as text.
func compact(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}

func TestSwitchMovesAccountKeysOnly(t *testing.T) {
	items, h := fakeKeychain(t)
	state := t.TempDir()
	cfg := filepath.Join(h, ".claude.json")

	// Account A is signed in to the CLI, with a machine-wide MCP grant.
	items[liveService] = `{"claudeAiOauth":{"refreshToken":"A"},"organizationUuid":"orgA","mcpOAuth":{"srv":"M1"}}`
	os.WriteFile(cfg, []byte(`{"oauthAccount":{"emailAddress":"a@x"},"projects":{"p":1},"modelAccessCache":{"x":1}}`), 0o600)
	if err := Save(state, "a", ids, yes); err != nil {
		t.Fatal(err)
	}

	// Account B has never signed in: switching to it signs the CLI out but
	// keeps the MCP grant and unrelated settings.
	if found, err := Restore(state, "a", "b", ids); err != nil || found {
		t.Fatalf("restore b: found=%v err=%v", found, err)
	}
	if got := items[liveService]; got != `{"mcpOAuth":{"srv":"M1"}}` {
		t.Fatalf("live after signed-out restore = %s", got)
	}
	doc := profileDoc(t, h)
	if _, ok := doc["oauthAccount"]; ok {
		t.Fatal("oauthAccount kept for a signed-out account")
	}
	if _, ok := doc["modelAccessCache"]; ok {
		t.Fatal("account cache kept")
	}
	if compact(doc["projects"]) != `{"p":1}` {
		t.Fatalf("unrelated key changed: %s", doc["projects"])
	}

	// Meanwhile a new MCP grant lands; switching back to A restores A's login
	// and profile without losing it.
	items[liveService] = `{"mcpOAuth":{"srv":"M2"}}`
	if found, err := Restore(state, "b", "a", ids); err != nil || !found {
		t.Fatalf("restore a: found=%v err=%v", found, err)
	}
	live, _ := parseObject(items[liveService])
	if string(live["mcpOAuth"]) != `{"srv":"M2"}` || string(live["claudeAiOauth"]) != `{"refreshToken":"A"}` || string(live["organizationUuid"]) != `"orgA"` {
		t.Fatalf("live after restore a = %s", items[liveService])
	}
	if got := compact(profileDoc(t, h)["oauthAccount"]); got != `{"emailAddress":"a@x"}` {
		t.Fatalf("oauthAccount = %s", got)
	}
	if _, err := os.Stat(filepath.Join(state, journalName)); !os.IsNotExist(err) {
		t.Fatal("journal left after a finished switch")
	}
	for _, l := range []string{".claude/.oauth_refresh.lock", ".claude.lock", ".claude/.storage-write.lock", ".claude.json.lock"} {
		if _, err := os.Stat(filepath.Join(h, l)); !os.IsNotExist(err) {
			t.Fatalf("lock %s left behind", l)
		}
	}
}

func TestSaveWithoutLoginClearsStored(t *testing.T) {
	items, _ := fakeKeychain(t)
	state := t.TempDir()
	items[storedService("a")] = `{"claudeAiOauth":{"refreshToken":"old"}}`
	items[liveService] = `{"mcpOAuth":{}}`
	setOwner(state, "a")
	if err := Save(state, "c", ids, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := items[storedService("a")]; !ok {
		t.Fatal("login lost by signing out to sign in to another account")
	}
	if err := Save(state, "a", ids, yes); err != nil {
		t.Fatal(err)
	}
	if _, ok := items[storedService("a")]; ok {
		t.Fatal("stale login kept for an account the CLI is signed out of")
	}
}

func TestRecoverFinishesInterruptedSwitch(t *testing.T) {
	items, h := fakeKeychain(t)
	state := t.TempDir()
	items[storedService("a")] = `{"claudeAiOauth":{"refreshToken":"A"},"` + profileKey + `":{"emailAddress":"a@x"}}`
	// Crash after the journal was written, before anything else.
	os.WriteFile(filepath.Join(state, journalName), []byte("a"), 0o600)
	if err := Recover(state, "a", ids); err != nil {
		t.Fatal(err)
	}
	if items[liveService] != `{"claudeAiOauth":{"refreshToken":"A"}}` {
		t.Fatalf("live = %s", items[liveService])
	}
	if got := compact(profileDoc(t, h)["oauthAccount"]); got != `{"emailAddress":"a@x"}` {
		t.Fatalf("oauthAccount = %s", got)
	}
	if err := Recover(state, "a", ids); err != nil { // no journal: nothing to do
		t.Fatal(err)
	}
}

func TestProfileThatIsNotJSONIsLeftAlone(t *testing.T) {
	_, h := fakeKeychain(t)
	cfg := filepath.Join(h, ".claude.json")
	os.WriteFile(cfg, []byte("not json"), 0o600)
	if err := writeProfile(cfg, nil, time.Now()); err == nil {
		t.Fatal("expected an error for a non-JSON profile")
	}
	if b, _ := os.ReadFile(cfg); string(b) != "not json" {
		t.Fatalf("file changed: %q", b)
	}
}

// The Linux and Windows store: Claude Code's credentials file is the live
// login, and the account's copy is a file under StoreDir.
func TestFileStoreSwitch(t *testing.T) {
	h := t.TempDir()
	oldR, oldW, oldD, oldH, oldS := read, write, remove, home, StoreDir
	t.Cleanup(func() { read, write, remove, home, StoreDir = oldR, oldW, oldD, oldH, oldS })
	read, write, remove = fileRead, fileWrite, fileRemove
	home = func() (string, error) { return h, nil }
	StoreDir = t.TempDir()
	live := filepath.Join(h, ".claude", ".credentials.json")
	os.MkdirAll(filepath.Dir(live), 0o700)

	os.WriteFile(live, []byte(`{"claudeAiOauth":{"a":1},"mcpOAuth":{"m":1}}`), 0o600)
	profile := filepath.Join(h, ".claude.json")
	os.WriteFile(profile, []byte(`{"oauthAccount":{"emailAddress":"one@x"}}`), 0o600)
	state, ids := t.TempDir(), []string{"one", "two", "never-saved"}
	if err := Save(state, "one", ids, yes); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(live, []byte(`{"claudeAiOauth":{"b":2},"mcpOAuth":{"m":1}}`), 0o600)
	os.WriteFile(profile, []byte(`{"oauthAccount":{"emailAddress":"two@x"}}`), 0o600)
	if err := Save(state, "two", ids, yes); err != nil {
		t.Fatal(err)
	}
	if found, err := Restore(state, "two", "one", ids); err != nil || !found {
		t.Fatalf("restore: found=%v err=%v", found, err)
	}
	doc, err := readJSONFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if compact(doc["claudeAiOauth"]) != `{"a":1}` || compact(doc["mcpOAuth"]) != `{"m":1}` {
		t.Fatalf("live after restore: %v", doc)
	}
	if found, _ := Restore(state, "one", "never-saved", ids); found {
		t.Fatal("unsaved account restored a login")
	}
	if doc, _ := readJSONFile(live); doc["claudeAiOauth"] != nil || doc["mcpOAuth"] == nil {
		t.Fatalf("unsaved account should sign out but keep machine keys: %v", doc)
	}
}
