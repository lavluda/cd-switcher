package clicreds

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lavluda/cd-switcher/internal/fslock"
)

// world is a CLI that accounts sign in to, with what is saved for each.
type world struct {
	t     *testing.T
	items map[string]string
	h     string
	state string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	items, h := fakeKeychain(t)
	return &world{t, items, h, t.TempDir()}
}

func login(token string) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"refreshToken":%q}}`, token)
}

// signIn makes email's login live, as /login or a token refresh does.
func (w *world) signIn(email, token string) {
	w.t.Helper()
	w.items[liveService] = login(token)
	if err := os.WriteFile(filepath.Join(w.h, ".claude.json"), []byte(fmt.Sprintf(`{"oauthAccount":{"emailAddress":%q}}`, email)), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) ok(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) restore(from, id string) error {
	_, err := Restore(w.state, from, id, ids)
	return err
}

// save answers a question with yes only when it is exactly want, and fails when
// want is not asked.
func (w *world) save(active string, want *Question) {
	w.t.Helper()
	asked := false
	w.ok(Save(w.state, active, ids, func(q Question) bool {
		asked = true
		if want == nil || q != *want {
			w.t.Errorf("asked %+v, want %+v", q, want)
			return false
		}
		return true
	}))
	if asked != (want != nil) {
		w.t.Errorf("asked = %v", asked)
	}
}

// refused saves with the answer no, and checks that nothing changed.
func (w *world) refused(active string) {
	w.t.Helper()
	before := maps.Clone(w.items)
	if err := Save(w.state, active, ids, func(Question) bool { return false }); !errors.Is(err, ErrUnknownOwner) {
		w.t.Errorf("err = %v", err)
	}
	if !maps.Equal(before, w.items) {
		w.t.Errorf("a no changed %v to %v", before, w.items)
	}
}

// saved checks an account's copy; an empty token means it has none.
func (w *world) saved(id, email, token string) {
	w.t.Helper()
	want := ""
	if token != "" {
		want = fmt.Sprintf(`{"cdswitcherOauthAccount":{"emailAddress":%q},"claudeAiOauth":{"refreshToken":%q}}`, email, token)
	}
	if got := w.items[storedService(id)]; got != want {
		w.t.Errorf("saved for %s = %s, want %s", id, got, want)
	}
}

func (w *world) live(token string) {
	w.t.Helper()
	if got := w.items[liveService]; got != login(token) {
		w.t.Errorf("live = %s, want token %s", got, token)
	}
}

// twoAccounts has a and b saved and a's login live.
func twoAccounts(t *testing.T) *world {
	w := newWorld(t)
	w.signIn("a@x", "A1")
	w.save("a", &Question{ID: "a", Email: "a@x"})
	w.ok(w.restore("a", "b"))
	w.signIn("b@x", "B1")
	w.save("b", &Question{ID: "b", Email: "b@x"})
	w.ok(w.restore("b", "a"))
	w.saved("b", "b@x", "B1")
	w.live("A1")
	return w
}

// breakWrites makes writing one item fail until the returned func is called.
func breakWrites(service string) (repair func()) {
	works := write
	write = func(s, a, d string) error {
		if s == service {
			return errors.New("locked")
		}
		return works(s, a, d)
	}
	return func() { write = works }
}

// Adding c leaves a's login live while c becomes the active account.
func TestAddedAccountDoesNotTakeLiveLogin(t *testing.T) {
	w := twoAccounts(t)
	w.save("a", nil) // before Add
	w.signIn("a@x", "A2")
	w.ok(w.restore("c", "a"))
	w.saved("c", "", "")
	w.saved("a", "a@x", "A2")
	w.live("A2")
}

// The first CLI sign-in on an added account is that account's.
func TestFirstSignInAfterAdd(t *testing.T) {
	w := twoAccounts(t)
	w.save("a", nil)
	w.signIn("c@x", "C1")
	w.refused("c")
	w.save("c", &Question{ID: "c", Email: "c@x"})
	w.ok(w.restore("c", "a"))
	w.saved("c", "c@x", "C1")
	w.saved("a", "a@x", "A1")
}

// Claude Desktop switches even when the CLI login could not be saved.
func TestFailedSaveKeepsOwner(t *testing.T) {
	w := twoAccounts(t)
	w.signIn("a@x", "A2")
	repair := breakWrites(storedService("a"))
	if err := w.restore("a", "b"); err == nil {
		t.Fatal("restored over a login that was not saved")
	}
	w.live("A2")
	repair()
	w.ok(w.restore("b", "c"))
	w.saved("b", "b@x", "B1")
	w.saved("a", "a@x", "A2")
}

func TestFailedRestore(t *testing.T) {
	for _, tc := range []struct{ name, email, token, owner string }{
		{"token renewed since", "a@x", "A2", "a"},
		{"signed in to b by hand", "b@x", "B2", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := twoAccounts(t)
			repair := breakWrites(liveService)
			if err := w.restore("a", "b"); err == nil {
				t.Fatal("restore should have failed")
			}
			if got := compact(profileDoc(t, w.h)["oauthAccount"]); got != `{"emailAddress":"a@x"}` {
				t.Errorf("a's login is live with profile %s", got)
			}
			repair()
			w.signIn(tc.email, tc.token)
			// What turning the setting off and on again does, with b active.
			w.save("b", nil)
			w.saved(tc.owner, tc.email, tc.token)
			w.ok(w.restore("b", "c"))
			w.saved(tc.owner, tc.email, tc.token)
			other := map[string][]string{"a": {"b", "b@x", "B1"}, "b": {"a", "a@x", "A1"}}[tc.owner]
			w.saved(other[0], other[1], other[2])
		})
	}
}

// Cancel switches back to a while a's own, newer login is still live.
func TestCancelAddKeepsNewestLogin(t *testing.T) {
	w := twoAccounts(t)
	w.save("a", nil)
	w.signIn("a@x", "A2")
	w.ok(w.restore("", "a"))
	w.live("A2")
	w.saved("a", "a@x", "A2")
}

// Removing the account that a restore was for must not sign the CLI out, nor
// leave anything behind for a later account with the same ID.
func TestForgetEndsItsRestore(t *testing.T) {
	w := twoAccounts(t)
	repair := breakWrites(liveService)
	if err := w.restore("a", "b"); err == nil {
		t.Fatal("restore should have failed")
	}
	repair()
	w.ok(Forget(w.state, "b"))
	w.saved("b", "", "")
	w.ok(Recover(w.state, "b", ids))
	w.live("A1")
}

func TestForgetOwner(t *testing.T) {
	w := twoAccounts(t)
	w.ok(Forget(w.state, "a"))
	if err := w.restore("c", "b"); err == nil {
		t.Fatal("replaced a login that is saved nowhere")
	}
	w.saved("a", "", "")
	w.saved("c", "", "")
	w.live("A1")
}

// A login that matches no account stays where it is, also once the active
// account is one that has no login yet.
func TestUnknownLoginIsLeftAlone(t *testing.T) {
	w := twoAccounts(t)
	w.signIn("x@x", "X1")
	for _, from := range []string{"a", "c"} {
		w.refused(from)
		if err := w.restore(from, "b"); !errors.Is(err, ErrUnknownOwner) {
			t.Fatalf("from %s: err = %v", from, err)
		}
	}
	w.live("X1")
	w.saved("a", "a@x", "A1")
	w.saved("b", "b@x", "B1")
	w.saved("c", "", "")

	// After /logout, switching works again.
	w.items[liveService] = `{}`
	os.WriteFile(filepath.Join(w.h, ".claude.json"), []byte(`{}`), 0o600)
	w.ok(w.restore("c", "b"))
	w.live("B1")
	w.saved("a", "a@x", "A1")
}

// Versions that recorded no owner could leave a's login live on another
// account.
func TestOwnerNeverRecorded(t *testing.T) {
	w := twoAccounts(t)
	os.Remove(filepath.Join(w.state, ownerName))
	w.signIn("a@x", "A2")
	w.ok(w.restore("c", "b"))
	w.saved("a", "a@x", "A2")
	w.saved("c", "", "")

	os.Remove(filepath.Join(w.state, ownerName))
	w.signIn("x@x", "X1")
	if err := w.restore("c", "a"); err == nil {
		t.Fatal("guessed whose login it is")
	}
	w.live("X1")
}

// An older version could save a's login for c. Signing in to c repairs it.
func TestWrongCopyIsReplaced(t *testing.T) {
	w := twoAccounts(t)
	os.Remove(filepath.Join(w.state, ownerName))
	w.items[storedService("c")] = w.items[storedService("a")]
	w.signIn("a@x", "A2")
	w.save("a", &Question{ID: "a", Email: "a@x", Replaces: true, OldEmail: "a@x"})
	w.ok(w.restore("a", "c"))
	w.signIn("c@x", "C1")
	w.save("c", &Question{ID: "c", Email: "c@x", Replaces: true, OldEmail: "a@x"})
	w.ok(w.restore("c", "a"))
	w.live("A2")
	w.saved("c", "c@x", "C1")
}

// An older version could stop with b's login beside a's profile.
func TestOldJournalProfileIsNotTrusted(t *testing.T) {
	for _, removed := range []bool{false, true} {
		w := twoAccounts(t)
		os.Remove(filepath.Join(w.state, ownerName))
		os.WriteFile(filepath.Join(w.state, journalName), []byte("b"), 0o600)
		w.signIn("a@x", "B2")
		if removed {
			w.ok(Forget(w.state, "b"))
			w.refused("")
			w.refused("")
			w.saved("a", "a@x", "A1")
			continue
		}
		if err := Recover(w.state, "b", ids); !errors.Is(err, ErrUnknownOwner) {
			t.Fatalf("err = %v", err)
		}
		w.refused("b")
		w.save("b", &Question{ID: "b", Replaces: true, OldEmail: "b@x"})
		w.items[liveService] = login("B3") // the switch failed, and time went by
		w.save("b", &Question{ID: "b", Replaces: true})
		w.saved("a", "a@x", "A1")
		w.ok(w.restore("b", "a"))
		w.save("a", nil)
		w.live("A1")
	}
}

// One failed read must not make a known login unknown.
func TestFailedReadKeepsOwner(t *testing.T) {
	w := twoAccounts(t)
	w.items[storedService("c")] = w.items[storedService("a")] // only the record tells them apart
	w.signIn("a@x", "A2")
	works := read
	read = func(_, _ string) (string, bool, error) { return "", false, errors.New("locked") }
	if err := Save(w.state, "a", ids, nil); err == nil || errors.Is(err, ErrUnknownOwner) {
		t.Fatalf("err = %v", err)
	}
	read = works
	w.save("a", nil)
	w.saved("a", "a@x", "A2")
}

func TestCopyWithoutProfile(t *testing.T) {
	w := twoAccounts(t)
	w.items[storedService("a")] = login("A1")
	w.signIn("a@x", "A2")
	w.save("a", &Question{ID: "a", Email: "a@x", Replaces: true})
	w.items[storedService("a")] = login("A2")
	w.save("a", nil) // the same token: the profile is filled in
	w.saved("a", "a@x", "A2")
}

// b has no copy yet, so its login cannot be told from a first one of c.
func TestFirstSignInOfAnotherAccountIsNotGuessed(t *testing.T) {
	w := twoAccounts(t)
	w.ok(Forget(w.state, "b"))
	w.ok(w.restore("a", "c"))
	w.signIn("b@x", "B2")
	w.refused("c")
	w.saved("c", "", "")
}

// The answer is about the login that was shown, not one that replaced it.
func TestLoginChangedWhileAsking(t *testing.T) {
	w := twoAccounts(t)
	w.ok(w.restore("a", "c"))
	w.signIn("c@x", "C1")
	err := Save(w.state, "c", ids, func(Question) bool { w.signIn("x@x", "X1"); return true })
	if !errors.Is(err, ErrUnknownOwner) {
		t.Fatalf("err = %v", err)
	}
	w.saved("c", "", "")
	w.signIn("c@x", "C1")
	w.ok(Save(w.state, "c", ids, func(Question) bool { w.signIn("c@x", "C2"); return true }))
	w.saved("c", "c@x", "C2")
}

// A yes after /logout has nothing to save, and must not cost the saved copy.
func TestLoggedOutWhileAsking(t *testing.T) {
	for _, live := range []string{"", `{"mcpOAuth":{}}`} {
		w := twoAccounts(t)
		w.signIn("x@x", "X1")
		err := Save(w.state, "a", ids, func(Question) bool {
			// The login goes first, the profile a moment later.
			if delete(w.items, liveService); live != "" {
				w.items[liveService] = live
			}
			return true
		})
		if !errors.Is(err, ErrUnknownOwner) {
			t.Errorf("live %q: err = %v", live, err)
		}
		w.saved("a", "a@x", "A1")
	}
}

func TestQuestionNamesOrganization(t *testing.T) {
	if got := email([]byte(`{"emailAddress":"a@x","organizationName":"Acme"}`)); got != "a@x (Acme)" {
		t.Fatalf("got %q", got)
	}
}

// Claude Desktop stays closed while Restore waits, so all waits share a limit.
func TestBusyLocksDoNotHoldUpSwitch(t *testing.T) {
	old := lockWait
	lockWait = 300 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
	for _, name := range []string{".claude/.oauth_refresh.lock", ".claude.lock", ".claude/.storage-write.lock", ".claude.json.lock"} {
		w := twoAccounts(t)
		lock := filepath.Join(w.h, name)
		w.ok(os.Mkdir(lock, 0o700))
		start := time.Now()
		if err := w.restore("a", "b"); !errors.Is(err, fslock.ErrBusy) {
			t.Errorf("%s: err = %v", name, err)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%s: waited %v", name, took)
		}
		w.live("A1")
		w.ok(os.Remove(lock))
		w.ok(Recover(w.state, "b", ids))
		w.live("B1")
	}
}

func TestSameEmailInAnotherOrganization(t *testing.T) {
	a := []byte(`{"accountUuid":"1","organizationUuid":"o1","emailAddress":"a@x"}`)
	b := []byte(`{"accountUuid":"1","organizationUuid":"o2","emailAddress":"a@x"}`)
	if sameAccount(a, b) || !sameAccount(a, a) || sameAccount(nil, nil) {
		t.Fatal("accounts not told apart")
	}
}

// A crash while the journal was being written leaves it empty, with Claude
// Desktop already on the new account.
func TestRecoverEmptyJournal(t *testing.T) {
	w := twoAccounts(t)
	w.signIn("a@x", "A2")
	journal := filepath.Join(w.state, journalName)
	os.WriteFile(journal, nil, 0o600)
	w.ok(Recover(w.state, "b", ids))
	w.live("B1")
	w.saved("a", "a@x", "A2")
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("journal left behind")
	}
}

// Cut off before or after each write to the login store, and then used or not
// until the next launch.
func TestCrashAtEveryWrite(t *testing.T) {
	for n := 0; n < 4; n++ { // two writes; even is before one, odd after
		for _, renewed := range []bool{false, true} {
			w := twoAccounts(t)
			w.signIn("a@x", "A2")
			step, works := 0, write
			crash := func() {
				if step == n {
					panic("crash")
				}
				step++
			}
			write = func(s, a, d string) error {
				crash()
				err := works(s, a, d)
				crash()
				return err
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("crash %d did not happen", n)
					}
				}()
				_ = w.restore("a", "b")
			}()
			write = works
			mine := strings.Contains(w.items[liveService], `"A2"`)
			if renewed {
				w.items[liveService] = strings.Replace(strings.Replace(w.items[liveService], "A2", "A3", 1), "B1", "B3", 1)
			}
			live := w.items[liveService]
			err := Recover(w.state, "b", ids)
			if err != nil && w.items[liveService] != live {
				t.Errorf("crash %d, renewed %v: unknown login replaced", n, renewed)
			}
			if got := w.items[storedService("a")]; strings.Contains(got, `"B`) || mine && !renewed && !strings.Contains(got, `"A2"`) {
				t.Errorf("crash %d, renewed %v: saved for a = %s", n, renewed, got)
			}
			if got := w.items[storedService("b")]; !strings.Contains(got, `"B`) {
				t.Errorf("crash %d, renewed %v: saved for b = %s", n, renewed, got)
			}
			if !renewed && (err != nil || !strings.Contains(w.items[liveService], `"B1"`)) {
				t.Errorf("crash %d: not finished: %v, live = %s", n, err, w.items[liveService])
			}
		}
	}
}
