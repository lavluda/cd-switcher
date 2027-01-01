package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lavluda/cd-switcher/internal/clicreds"
	"github.com/lavluda/cd-switcher/internal/codex"
	"github.com/lavluda/cd-switcher/internal/harness"
	"github.com/lavluda/cd-switcher/internal/mcp"
	"github.com/lavluda/cd-switcher/internal/profile"
	"github.com/lavluda/cd-switcher/internal/provider"
)

// testApp is an app on temp folders, with every tool's home inside them.
func testApp(t *testing.T, cfg *profile.Config) (a *app, home string) {
	t.Helper()
	home = t.TempDir()
	oldHome := harness.Home
	harness.Home = func() string { return home }
	t.Cleanup(func() { harness.Home = oldHome })
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "APPDATA": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "CODEX_HOME": filepath.Join(home, ".codex")} {
		t.Setenv(k, v)
	}
	store, err := profile.NewStoreAt(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &app{store: store, cfg: cfg}, home
}

func writeTest(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Operations run with the state lock held, so taking it again hangs the app.
func TestRetryClaudeDoesNotDeadlock(t *testing.T) {
	a, home := testApp(t, &profile.Config{Profiles: []profile.Profile{{ID: "p"}}})
	for _, dir := range []string{"Library/Application Support/Claude", ".config/Claude", "Claude"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- a.safeRun(a.doRetryClaude) }()
	select {
	case err := <-done:
		if err != nil || a.sw == nil {
			t.Fatalf("err = %v, switcher = %v", err, a.sw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Retry deadlocked")
	}
}

func TestCancelAddSideBySideEndsPendingLogin(t *testing.T) {
	a, _ := testApp(t, &profile.Config{Mode: profile.ModeParallel, Profiles: []profile.Profile{{ID: "one"}, {ID: "two"}}})
	a.pendingLogin, a.loginFrom = true, "two"
	_ = a.doCancelAdd() // no Claude here, so its window cannot open
	if a.pendingLogin || a.cfg.ActiveProfile != "two" {
		t.Fatalf("pending = %v, active = %q", a.pendingLogin, a.cfg.ActiveProfile)
	}
}

// A Cancel that fails can be tried again, and must go back to the same account.
func TestFailedCancelAddKeepsOrigin(t *testing.T) {
	a, _ := testApp(t, &profile.Config{SwitchCLI: true, Profiles: []profile.Profile{{ID: "one"}, {ID: "two"}}})
	a.pendingLogin, a.loginFrom = true, "two"
	if err := a.doCancelAdd(); err == nil { // no Claude here
		t.Fatal("cancel should have failed")
	}
	if !a.pendingLogin || a.loginFrom != "two" {
		t.Fatalf("pending = %v, from = %q", a.pendingLogin, a.loginFrom)
	}
}

func TestCLIQuestion(t *testing.T) {
	got := cliQuestion(clicreds.Question{ID: "c", Email: "c@x", Replaces: true, OldEmail: "a@x"}, "Work")
	for _, want := range []string{"signed in as c@x. Save this login for “Work”?", "replaces the login saved for that account now, a@x"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if got := cliQuestion(clicreds.Question{ID: "c"}, "Work"); !strings.Contains(got, "cannot tell to which account") || strings.Contains(got, "replaces") {
		t.Errorf("unknown login: %q", got)
	}
}

// Renaming a server onto another's name is refused and must lose neither.
func TestMCPRenameClashKeepsServer(t *testing.T) {
	a, _ := testApp(t, &profile.Config{MCPServers: []mcp.Server{{Name: "one", Command: "x"}, {Name: "two", Command: "y"}}})
	if err := a.doMCPSave(mcp.Server{Name: "two", Command: "x"}, "one"); err == nil {
		t.Fatal("clash accepted")
	}
	if _, ok := a.findMCP("one"); !ok || len(a.cfg.MCPServers) != 2 {
		t.Fatalf("servers = %+v", a.cfg.MCPServers)
	}
}

// An API-key login has no account ID or email to match on.
func TestCodexImportKeylessLoginOnce(t *testing.T) {
	a, home := testApp(t, &profile.Config{})
	src := filepath.Join(home, ".codex", "auth.json")
	for i, key := range []string{"k1", "k1", "k2"} {
		writeTest(t, src, `{"OPENAI_API_KEY":"`+key+`"}`)
		ident, err := codex.ReadIdentity(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.codexImport(src, ident); err != nil {
			t.Fatal(err)
		}
		if want := []int{1, 1, 2}[i]; len(a.cfg.CodexAccounts) != want {
			t.Fatalf("after import %d: %d accounts, want %d", i+1, len(a.cfg.CodexAccounts), want)
		}
	}
}

// The tray menu's Official entry can be clicked while it is already in use.
func TestOfficialProviderTwiceKeepsOwnSettings(t *testing.T) {
	a, home := testApp(t, &profile.Config{})
	settings := filepath.Join(home, ".claude", "settings.json")
	writeTest(t, settings, `{"env":{"ANTHROPIC_MODEL":"mine"}}`)
	if err := a.doProviderUse(harness.Claude, ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settings); !strings.Contains(string(b), "mine") {
		t.Fatalf("own settings lost: %s", b)
	}
}

func TestFailedProviderSwitchKeepsSavedSettings(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs directory permissions that bind")
	}
	a, home := testApp(t, &profile.Config{ActiveProvider: map[string]string{harness.Claude: "x"},
		ProviderSaved: provider.Saved{ClaudeEnv: map[string]string{"ANTHROPIC_API_KEY": "mine"}}})
	settings := filepath.Join(home, ".claude", "settings.json")
	writeTest(t, settings, `{"env":{"ANTHROPIC_BASE_URL":"https://x"}}`)
	if err := os.Chmod(filepath.Dir(settings), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(settings), 0o700) })
	if err := a.doProviderUse(harness.Claude, ""); err == nil {
		t.Fatal("write into a read-only folder succeeded")
	}
	if a.cfg.ProviderSaved.ClaudeEnv["ANTHROPIC_API_KEY"] != "mine" {
		t.Fatal("the official settings were forgotten")
	}
}

func TestSecondInstanceIsRefused(t *testing.T) {
	a, _ := testApp(t, &profile.Config{})
	if err := a.lockInstance(); err != nil {
		t.Fatal(err)
	}
	if err := (&app{store: a.store}).lockInstance(); err == nil {
		t.Fatal("a second instance was allowed")
	}
	a.instance.Unlock()
	next := &app{store: a.store}
	if err := next.lockInstance(); err != nil {
		t.Fatalf("lock outlived its holder: %v", err)
	}
	next.instance.Unlock()
}

// A switch must not copy a saved login while its token is being rotated.
func TestOperationWaitsForTokenRefresh(t *testing.T) {
	a, _ := testApp(t, &profile.Config{ActiveProfile: "one", Profiles: []profile.Profile{{ID: "one"}, {ID: "two"}}})
	if a.claimRefresh("one") {
		t.Fatal("the active account's token belongs to Claude")
	}
	if !a.claimRefresh("two") {
		t.Fatal("an idle account should be refreshable")
	}
	ran := make(chan error, 1)
	go func() { ran <- a.safeRun(func() error { return nil }) }()
	select {
	case <-ran:
		t.Fatal("operation ran during a token refresh")
	case <-time.After(100 * time.Millisecond):
	}
	a.refreshes.Done()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
}

// A refresh can start while a dialog is open. The operation must not go on to
// copy the token that it retires.
func TestOperationWaitsForRefreshStartedDuringDialog(t *testing.T) {
	a, _ := testApp(t, &profile.Config{ActiveProfile: "one", Profiles: []profile.Profile{{ID: "one"}, {ID: "two"}}})
	ran := make(chan error, 1)
	go func() {
		ran <- a.safeRun(func() error {
			return a.unlocked(func() error {
				if !a.claimRefresh("two") {
					t.Error("an idle account should be refreshable")
				}
				return nil
			})
		})
	}()
	select {
	case <-ran:
		t.Fatal("operation went on during a token refresh")
	case <-time.After(100 * time.Millisecond):
	}
	a.refreshes.Done()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
}

// A new account can get a removed one's ID, but never its CLI login.
func TestNewAccountForgetsOldCLILogin(t *testing.T) {
	a, _ := testApp(t, &profile.Config{})
	old := forgetCLI
	t.Cleanup(func() { forgetCLI = old })
	var forgot string
	forgetCLI = func(_, id string) error { forgot = id; return nil }
	if p, err := a.newProfile("Work"); err != nil || forgot != p.ID {
		t.Fatalf("id = %q, forgot %q, err = %v", p.ID, forgot, err)
	}
	forgetCLI = func(_, _ string) error { return errors.New("locked") }
	if _, err := a.newProfile("Work"); err == nil {
		t.Fatal("account created with an old login in place")
	}
}

// Editing the provider in use applies it again. A model the user picked in
// Codex stays, unless the provider itself no longer names the one it set.
func TestSavingActiveProviderKeepsPickedModel(t *testing.T) {
	a, home := testApp(t, &profile.Config{})
	t.Setenv("PATH", t.TempDir()) // no desktop notifications
	config := filepath.Join(home, ".codex", "config.toml")
	writeTest(t, config, "model = \"official\"\n")
	model := func(want string) {
		t.Helper()
		if b, _ := os.ReadFile(config); !strings.Contains(string(b), "model = \""+want+"\"\n") {
			t.Fatalf("want model %s:\n%s", want, b)
		}
	}
	one := provider.Provider{ID: "one", Name: "One", Harness: harness.Codex, BaseURL: "https://one"}
	two := provider.Provider{ID: "two", Name: "Two", Harness: harness.Codex, BaseURL: "https://two"}
	a.cfg.Providers = []provider.Provider{one, two}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(a.doProviderUse(harness.Codex, "one"))
	b, err := os.ReadFile(config)
	must(err)
	writeTest(t, config, strings.Replace(string(b), "official", "picked", 1))
	must(a.doProviderSave(one, ""))
	model("picked")
	must(a.doProviderUse(harness.Codex, "one"))
	model("picked")
	must(a.doProviderUse(harness.Codex, "two"))
	model("official")

	two.Model = "two-model"
	must(a.doProviderSave(two, ""))
	model("two-model")
	two.Model = ""
	must(a.doProviderSave(two, ""))
	model("official")
}

// The user is told when an interrupted switch is still to be undone, and
// afterwards where their data was put.
func TestInterruptedSwitchIsReported(t *testing.T) {
	a, home := testApp(t, &profile.Config{ActiveProfile: "one", Profiles: []profile.Profile{{ID: "one"}}, Swapping: true})
	var said []string
	old := warnDialog
	warnDialog = func(msg string) { said = append(said, msg) }
	t.Cleanup(func() { warnDialog = old })
	for _, dir := range []string{"Library/Application Support/Claude", ".config/Claude", "Claude"} {
		writeTest(t, filepath.Join(home, dir, "Cookies"), "newer")
	}
	if err := a.openSwitcher(); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(a.sw.LiveDir()+".cdswitch-backup", "Cookies"), "saved")
	live := filepath.Join(a.sw.LiveDir(), "Cookies")

	a.recoverAtStart(true)
	if b, _ := os.ReadFile(live); len(said) != 1 || string(b) != "newer" {
		t.Fatalf("while Claude runs: said %q, live = %q", said, b)
	}
	a.recoverAtStart(false)
	dirs, _ := filepath.Glob(a.sw.LiveDir() + ".recovered-*")
	if len(dirs) != 1 || len(said) != 2 || !strings.Contains(said[1], dirs[0]) {
		t.Fatalf("set aside %v, said %q", dirs, said)
	}
	if b, _ := os.ReadFile(live); string(b) != "saved" {
		t.Fatalf("live = %q", b)
	}
	a.recoverAtStart(false)
	if len(said) != 2 {
		t.Fatalf("reported again: %q", said)
	}

	// A folder left by an older version is reported once too.
	writeTest(t, filepath.Join(a.sw.LiveDir()+".cdswitch-bak", "Cookies"), "old")
	for range 2 {
		if err := a.openSwitcher(); err != nil {
			t.Fatal(err)
		}
	}
	if kept, _ := filepath.Glob(a.sw.LiveDir() + ".old-backup-*"); len(kept) != 1 || len(said) != 3 || !strings.Contains(said[2], kept[0]) {
		t.Fatalf("kept %v, said %q", kept, said)
	}
}
