package switcher

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lavluda/cd-switcher/internal/profile"
)

// twoAccounts returns a switcher with accounts a (active, live) and b saved.
func twoAccounts(t *testing.T) (sw *Switcher, store *profile.Store, cfg *profile.Config, live string) {
	t.Helper()
	tmp := t.TempDir()
	live = filepath.Join(tmp, "live")
	store, err := profile.NewStoreAt(filepath.Join(tmp, "cfg"))
	if err != nil {
		t.Fatal(err)
	}
	sw, cfg = newWith(store, live, &fakeApp{}), &profile.Config{}
	for _, id := range []string{"b", "a"} {
		write(t, filepath.Join(live, "Cookies"), "session="+id)
		write(t, filepath.Join(live, "z", "state"), id)
		if err := sw.CaptureAs(cfg, profile.Profile{ID: id, Label: id}); err != nil {
			t.Fatal(err)
		}
	}
	return sw, store, cfg, live
}

func snapshotSession(t *testing.T, store *profile.Store, id string) string {
	t.Helper()
	return read(t, filepath.Join(store.ProfileDir(id), "Cookies"))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// afterCrash reloads the config from disk, as the next launch would.
func afterCrash(t *testing.T, store *profile.Store, live string) (*Switcher, *profile.Config) {
	t.Helper()
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return newWith(store, live, &fakeApp{}), cfg
}

// A crash at any point of a switch must not save one account's data under the
// other's name on the next switch.
func TestCrashDuringSwitchKeepsAccountsApart(t *testing.T) {
	for _, step := range []string{"backed up", "restored"} {
		t.Run(step, func(t *testing.T) {
			sw, store, cfg, live := twoAccounts(t)
			must(t, sw.CaptureActive(cfg))
			must(t, sw.beginSwap(cfg))
			must(t, profile.BackupLive(live, sw.backupDir()))
			if step == "restored" {
				must(t, profile.Restore(store.ProfileDir("b"), live))
			}

			sw, cfg = afterCrash(t, store, live)
			if err := sw.SwitchTo(cfg, "b", true); err != nil {
				t.Fatal(err)
			}
			if got := snapshotSession(t, store, "a"); got != "session=a" {
				t.Errorf("a's saved login is now %q", got)
			}
			if got := sessionKey(t, live); got != "session=b" {
				t.Errorf("live = %q, want b", got)
			}
		})
	}
}

func TestCrashDuringAddAccountKeepsActive(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	must(t, sw.CaptureActive(cfg))
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))

	sw, cfg = afterCrash(t, store, live)
	if err := sw.SwitchTo(cfg, "b", true); err != nil {
		t.Fatal(err)
	}
	if got := snapshotSession(t, store, "a"); got != "session=a" {
		t.Errorf("a's saved login is now %q", got)
	}
}

// Cancelling an unsaved login has no snapshot to fall back on, only the backup.
func TestCrashWithUnsavedLoginRestoresBackup(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	if err := sw.PrepareCleanLogin(cfg); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(live, "Cookies"), "session=new")
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))
	must(t, profile.Restore(store.ProfileDir("a"), live))

	sw, cfg = afterCrash(t, store, live)
	if err := sw.Recover(cfg); err != nil {
		t.Fatal(err)
	}
	if got := sessionKey(t, live); got != "session=new" || cfg.Swapping {
		t.Errorf("live = %q, swapping = %v", got, cfg.Swapping)
	}
}

// A backup that stops halfway must put back what it already moved.
func TestFailedBackupIsUndone(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs file permissions that bind")
	}
	sw, store, cfg, live := twoAccounts(t)
	// Neither OS moves this directory: Linux because its ".." would change,
	// macOS because of the immutable flag.
	stuck := filepath.Join(live, "z")
	if runtime.GOOS == "darwin" {
		must(t, exec.Command("chflags", "uchg", stuck).Run())
		t.Cleanup(func() { _ = exec.Command("chflags", "nouchg", stuck).Run() })
	} else {
		must(t, os.Chmod(stuck, 0o500))
		t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	}
	if err := sw.SwitchTo(cfg, "b", true); err == nil {
		t.Fatal("switch should have failed")
	}
	if got := sessionKey(t, live); got != "session=a" || cfg.ActiveProfile != "a" {
		t.Errorf("live = %q, active = %q", got, cfg.ActiveProfile)
	}
	if disk, _ := store.Load(); disk.Swapping {
		t.Error("an undone switch is still marked as interrupted")
	}
}

// Side by side, the profile directory is the account's real data and the live
// directory a stale copy: adding an account must not copy the stale one over.
func TestAddAccountSideBySideKeepsWindowData(t *testing.T) {
	sw, store, cfg, _ := twoAccounts(t)
	if err := sw.SetMode(cfg, profile.ModeParallel); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(store.ProfileDir("a"), "Cookies"), "session=a, refreshed")
	if err := sw.PrepareCleanLogin(cfg); err != nil {
		t.Fatal(err)
	}
	if got := snapshotSession(t, store, "a"); got != "session=a, refreshed" {
		t.Errorf("a's window data was replaced with %q", got)
	}
}

func keepOldBackup(t *testing.T, sw *Switcher) string {
	t.Helper()
	dir, err := sw.KeepOldBackup()
	must(t, err)
	return dir
}

func countReports(sw *Switcher) *int {
	n := 0
	sw.Recovered = func([]string) { n++ }
	return &n
}

// setAside returns the live folders that recovery moved out of the way.
func setAside(t *testing.T, live string) []string {
	t.Helper()
	dirs, err := filepath.Glob(live + ".recovered-*")
	must(t, err)
	return dirs
}

// The user can sign in and work in Claude after a crash, before CD-Switcher
// gets to undo the switch. That work must survive this and later switches.
func TestRecoveryKeepsWorkDoneSinceCrash(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	must(t, sw.CaptureActive(cfg))
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))
	write(t, filepath.Join(live, "Cookies"), "session=a, newer")

	sw, cfg = afterCrash(t, store, live)
	for _, id := range []string{"b", "a", "b"} {
		must(t, sw.SwitchTo(cfg, id, true))
	}
	dirs := setAside(t, live)
	if len(dirs) != 1 {
		t.Fatalf("set aside = %v, want one folder", dirs)
	}
	if got := read(t, filepath.Join(dirs[0], "Cookies")); got != "session=a, newer" {
		t.Errorf("set aside login = %q", got)
	}
}

// The active account is the one the user is most likely to click after a
// crash, and the live folder may hold the other one.
func TestClickingActiveAccountAfterCrashRecovers(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	must(t, sw.CaptureActive(cfg))
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))
	must(t, profile.Restore(store.ProfileDir("b"), live))

	sw, cfg = afterCrash(t, store, live)
	must(t, sw.SwitchTo(cfg, "a", true))
	if got := sessionKey(t, live); got != "session=a" {
		t.Errorf("Claude opened on %q", got)
	}
}

// Files only the other account has must not end up in the new one.
func TestCrashWhileCancellingAddDoesNotMixFiles(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	write(t, filepath.Join(live, "only-a"), "a")
	must(t, sw.PrepareCleanLogin(cfg))
	write(t, filepath.Join(live, "Cookies"), "session=new")
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))
	must(t, profile.Restore(store.ProfileDir("a"), live))

	sw, cfg = afterCrash(t, store, live)
	must(t, sw.CaptureAs(cfg, profile.Profile{ID: "c", Label: "c"}))
	if got := snapshotSession(t, store, "c"); got != "session=new" {
		t.Errorf("c's login = %q", got)
	}
	if _, err := os.Stat(filepath.Join(store.ProfileDir("c"), "only-a")); !os.IsNotExist(err) {
		t.Error("a's file was saved under c")
	}
}

// A backup cut short leaves the login split over two folders; recovery joins
// them, and keeps what Claude wrote over the moved half since.
func TestCrashDuringBackupJoinsLogin(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	must(t, sw.PrepareCleanLogin(cfg))
	write(t, filepath.Join(live, "Cookies"), "session=new")
	write(t, filepath.Join(live, "z", "state"), "new")
	must(t, sw.beginSwap(cfg))
	must(t, os.Mkdir(sw.backupDir()+".part", 0o700))
	must(t, os.Rename(filepath.Join(live, "Cookies"), filepath.Join(sw.backupDir()+".part", "Cookies")))
	write(t, filepath.Join(live, "Cookies"), "session=since")

	sw, cfg = afterCrash(t, store, live)
	must(t, sw.Recover(cfg))
	if got := sessionKey(t, live); got != "session=new" {
		t.Errorf("live = %q", got)
	}
	if got := read(t, filepath.Join(live, "z", "state")); got != "new" {
		t.Errorf("unmoved half = %q", got)
	}
	if dirs := setAside(t, live); len(dirs) != 1 || read(t, filepath.Join(dirs[0], "Cookies")) != "session=since" {
		t.Errorf("set aside = %v", dirs)
	}
}

// Released versions can leave their backup folder behind long after all is
// well again. It must not change anything, but may hold a login, so it is kept.
func TestOldBackupIsOnlyMovedAside(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	write(t, filepath.Join(live+".cdswitch-bak", "Cookies"), "session=old")
	write(t, filepath.Join(live, "Cookies"), "session=a, newer")

	kept := keepOldBackup(t, sw)
	if got := sessionKey(t, live); got != "session=a, newer" {
		t.Fatalf("live = %q", got)
	}
	for _, id := range []string{"b", "a", "b"} {
		must(t, sw.SwitchTo(cfg, id, true))
	}
	if got := snapshotSession(t, store, "a"); got != "session=a, newer" {
		t.Errorf("a's saved login = %q", got)
	}
	if got := read(t, filepath.Join(kept, "Cookies")); got != "session=old" {
		t.Errorf("kept backup = %q", got)
	}
	if again := keepOldBackup(t, sw); again != "" {
		t.Errorf("reported again: %s", again)
	}
}

// Nor may it matter that the saved login could not be read.
func TestOldBackupNeverLosesActiveLogin(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	write(t, filepath.Join(live+".cdswitch-bak", "Cookies"), "session=old")
	must(t, os.Chmod(filepath.Join(store.ProfileDir("a"), "Cookies"), 0o000))
	for range 2 {
		_ = sw.SwitchTo(cfg, "b", true)
	}
	if got := snapshotSession(t, store, "a"); got != "session=a" {
		t.Errorf("a's saved login = %q", got)
	}
}

// crashAtRename runs op and stops it dead before its nth rename. Every step
// of a switch or a recovery, config saves included, ends in a rename.
func crashAtRename(t *testing.T, n int, op func() error) (crashed bool) {
	t.Helper()
	defer func() {
		profile.Rename = os.Rename
		if r := recover(); r == "crash" {
			crashed = true
		} else if r != nil {
			panic(r)
		}
	}()
	profile.Rename = func(from, to string) error {
		if n--; n == 0 {
			panic("crash")
		}
		return os.Rename(from, to)
	}
	must(t, op())
	return false
}

// holds reports whether a Cookies file below dir has the given content.
func holds(t *testing.T, dir, want string) (found bool) {
	t.Helper()
	must(t, filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
		if err == nil && filepath.Base(p) == "Cookies" && read(t, p) == want {
			found = true
		}
		return err
	}))
	return found
}

// A switch is cut off at every step, the user works in Claude, the recovery
// is cut off at every step too, and then the user switches twice.
func TestCrashAtEveryStep(t *testing.T) {
	for _, pending := range []bool{false, true} { // cancelling Add account, or a plain switch
		target := "b"
		if pending {
			target = "a"
		}
		for n, more := 1, true; more; n++ {
			for m, again := 1, true; again; m++ {
				sw, store, cfg, live := twoAccounts(t)
				write(t, filepath.Join(live+".cdswitch-bak", "Cookies"), "session=old")
				if pending {
					must(t, sw.PrepareCleanLogin(cfg))
					write(t, filepath.Join(live, "Cookies"), "session=new")
					write(t, filepath.Join(live, "z", "state"), "new")
				}
				more = crashAtRename(t, n, func() error { return sw.SwitchTo(cfg, target, true) })
				write(t, filepath.Join(live, "Cookies"), "session=newer")

				sw, cfg = afterCrash(t, store, live)
				again = crashAtRename(t, m, func() error { return sw.SwitchTo(cfg, target, true) })
				if !holds(t, filepath.Dir(live), "session=newer") && !(pending && !again) {
					t.Errorf("pending %v, crash %d then %d: newer work lost", pending, n, m)
				}
				sw, cfg = afterCrash(t, store, live)
				must(t, sw.Recover(cfg))
				if cfg.ActiveProfile == "" {
					if got := sessionKey(t, live); got != "session=new" && got != "session=newer" {
						t.Errorf("crash %d then %d: pending login = %q", n, m, got)
					}
				}
				for _, id := range []string{"b", "a"} {
					must(t, sw.SwitchTo(cfg, id, true))
				}
				if !holds(t, live+".cdswitch-bak", "session=old") {
					t.Fatal("old backup touched")
				}
				for _, id := range []string{"a", "b"} {
					if got := snapshotSession(t, store, id); got != "session="+id && got != "session=newer" {
						t.Errorf("pending %v, crash %d then %d: %s's login = %q", pending, n, m, id, got)
					}
					if got := read(t, filepath.Join(store.ProfileDir(id), "z", "state")); got != id {
						t.Errorf("pending %v, crash %d then %d: %s's state = %q", pending, n, m, id, got)
					}
				}
			}
		}
	}
}

// While an undo keeps failing, retries add no folders and claim no success.
func TestFailingRecoveryReportsOnce(t *testing.T) {
	sw, store, cfg, live := twoAccounts(t)
	must(t, sw.CaptureActive(cfg))
	must(t, sw.beginSwap(cfg))
	must(t, profile.BackupLive(live, sw.backupDir()))
	write(t, filepath.Join(live, "Cookies"), "session=a, newer")
	sw, cfg = afterCrash(t, store, live)
	reports := countReports(sw)

	// z can no longer be put back, from the backup or from the snapshot.
	profile.Rename = func(from, to string) error {
		if to == filepath.Join(live, "z") {
			return os.ErrPermission
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { profile.Rename = os.Rename })
	unreadable := filepath.Join(store.ProfileDir("a"), "zz")
	must(t, os.WriteFile(unreadable, []byte("x"), 0o000))
	for range 3 {
		if err := sw.Recover(cfg); err == nil {
			t.Fatal("recovery should have failed")
		}
	}
	if dirs := setAside(t, live); len(dirs) != 1 || *reports != 0 {
		t.Fatalf("set aside %v, %d reports of success", dirs, *reports)
	}
	profile.Rename = os.Rename
	must(t, os.Chmod(unreadable, 0o600))
	must(t, sw.Recover(cfg))
	if dirs := setAside(t, live); len(dirs) != 1 || *reports != 1 || read(t, filepath.Join(dirs[0], "Cookies")) != "session=a, newer" {
		t.Fatalf("set aside %v, %d reports", dirs, *reports)
	}
	if got := sessionKey(t, live); got != "session=a" {
		t.Errorf("live = %q", got)
	}
}
