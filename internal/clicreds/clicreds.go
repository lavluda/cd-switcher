// Package clicreds lets each CD-Switcher account remember its own Claude Code
// (CLI) login. Claude Code keeps its OAuth login in one macOS Keychain item
// (on Linux and Windows, in ~/.claude/.credentials.json) and the matching
// profile under "oauthAccount" in ~/.claude.json. Save copies the
// account's part of both into an item of our own; Restore puts an account's
// copy back, so the CLI follows the account that is switched to.
//
// Only the account keys move. Everything else in the live item (MCP OAuth
// grants, plugin secrets) belongs to this machine and stays put. Writes happen
// under Claude Code's own locks so a token refresh can never interleave, and a
// small journal lets the next launch finish a switch that was cut off.
//
// The live login is not always the active account's: adding an account leaves
// it alone, a switch can fail, and the user can sign in by hand. So its owner
// is recorded, a login is only saved for an account whose copy it matches, and
// the user is asked about any other.
package clicreds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lavluda/cd-switcher/internal/cfgfile"
	"github.com/lavluda/cd-switcher/internal/fslock"
)

const liveService = "Claude Code-credentials"

// accountKeys follow the account; the same set Claude Code's /login clears.
var accountKeys = []string{
	"claudeAiOauth",
	"organizationUuid",
	"trustedDeviceToken",
	"enterpriseGateway",
	"designOauth",
	"trustedDeviceEnrolledAfterRefusalAtMs",
	"cloudSessionsOauth",
}

// cacheKeys in ~/.claude.json describe the signed-in account; Claude Code
// clears the same set on logout and fetches them again.
var cacheKeys = []string{
	"additionalModelOptionsCache",
	"additionalModelOptionsAnsweredAt",
	"additionalModelCostsCache",
	"modelAccessCache",
	"orgModelDefaultCache",
	"cachedArtifactRoster",
	"artifactRosterDenied",
	"lastSeenOrgDefaultUpdatedAt",
	"clientDataCache",
	"clientDataCacheSlots",
	"autoCompactWindowsCache",
	"cachedUsageUtilization",
	"metricsStatusCache",
	"metricsStatusCacheByPrincipal",
	"githubWebConnectionStatusCache",
	"unusedLimitResetStatusCache",
	"startupPrefetchedAt",
	"cachedExtraUsageDisabledReason",
	"penguinModeOrgEnabled",
}

// profileKey carries the account's ~/.claude.json "oauthAccount" inside our
// own stored item, next to its credential keys.
const profileKey = "cdswitcherOauthAccount"

const (
	journalName = "cli-switch.journal"
	// ownerName holds the ID of the account whose login is live. An empty file
	// means that is unknown; a missing one, that an older version ran last.
	ownerName = "cli-owner"
)

// home is swapped in tests.
var home = os.UserHomeDir

func storedService(id string) string { return "CD-Switcher CLI " + id }

// lockWait bounds the wait for Claude Code's locks: Claude Desktop is closed
// meanwhile.
var lockWait = 5 * time.Second

// ErrUnknownOwner means the live login was not saved, as it matches no account.
var ErrUnknownOwner = errors.New("the login in use there is not known to belong to any account here, so it was left as it is. CD-Switcher asks about it the next time you switch accounts")

// Question is whether the live login should be saved for the account ID.
type Question struct {
	ID       string
	Email    string // who is signed in, and for which organization; "" when that cannot be told
	Replaces bool   // the account has a saved login
	OldEmail string // whose that is, "" when that cannot be told
}

// Save copies the live CLI login's account keys, plus its profile, into the
// item of the account it belongs to, which need not be active, the account in
// use now. When the owner is not certain, ask decides whether it is active's;
// without a yes (or an ask) nothing is saved and it is ErrUnknownOwner. A CLI
// that was signed out while its owner was active clears that item, so the
// account later restores as signed out rather than as a stale login.
func Save(stateDir, active string, ids []string, ask func(Question) bool) error {
	return save(stateDir, active, ids, unfinished(stateDir), ask)
}

// unfinished reports whether a Restore was cut off or failed.
func unfinished(stateDir string) bool {
	_, err := os.Stat(filepath.Join(stateDir, journalName))
	return !errors.Is(err, fs.ErrNotExist)
}

// readLive returns the live login's account keys and its profile.
func readLive() (acct map[string]json.RawMessage, prof json.RawMessage, err error) {
	h, err := home()
	if err != nil {
		return nil, nil, err
	}
	blob, found, err := read(liveService, keychainAccount())
	if err != nil {
		return nil, nil, err
	}
	if found {
		live, err := parseObject(blob)
		if err != nil {
			return nil, nil, fmt.Errorf("live Claude Code login: %w", err)
		}
		acct = pick(live, accountKeys)
	}
	doc, err := readJSONFile(globalConfig(h))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("%s: %w", globalConfig(h), err)
	}
	return acct, doc["oauthAccount"], nil
}

func save(stateDir, active string, ids []string, unfinished bool, ask func(Question) bool) error {
	acct, prof, err := readLive()
	if err != nil {
		return err
	}
	owner, recorded, err := readOwner(stateDir)
	if err != nil {
		return err
	}
	if len(acct) == 0 {
		if prof == nil && !unfinished && owner != "" && owner == active {
			return remove(storedService(owner), "")
		}
		return nil
	}
	record := func(id string) error { return setOwner(stateDir, id) }
	if unfinished && !recorded {
		// Older versions could stop with one account's login beside another's
		// profile. Stays so until a Restore finishes.
		prof = nil
		record = func(string) error { return nil }
	}

	copies := map[string]map[string]json.RawMessage{}
	var sameLogin, samePerson []string
	for _, id := range ids {
		blob, found, err := read(storedService(id), "")
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		copies[id], _ = parseObject(blob) // a damaged copy matches nothing
		if sameToken(copies[id], acct) {
			sameLogin = append(sameLogin, id)
		}
		if sameAccount(prof, copies[id][profileKey]) {
			samePerson = append(samePerson, id)
		}
	}
	// Accounts can hold the same login; only the record tells them apart.
	only := func(matches []string) string {
		if slices.Contains(matches, owner) {
			return owner
		}
		if len(matches) == 1 {
			return matches[0]
		}
		return ""
	}
	put := func(id string) error {
		if prof != nil {
			acct[profileKey] = prof
		}
		out, err := json.Marshal(acct)
		if err != nil {
			return err
		}
		if err := write(storedService(id), keychainAccount(), string(out)); err != nil {
			return err
		}
		return record(id)
	}

	if len(sameLogin) > 0 {
		id := only(sameLogin)
		switch {
		case id == "":
			return nil // saved already
		case prof != nil && (copies[id][profileKey] == nil || slices.Contains(samePerson, id)):
			return put(id)
		}
		return record(id)
	}
	if id := only(samePerson); id != "" {
		return put(id)
	}
	_, replaces := copies[active]
	if ask == nil || !slices.Contains(ids, active) ||
		!ask(Question{active, email(prof), replaces, email(copies[active][profileKey])}) {
		return errors.Join(ErrUnknownOwner, record(""))
	}
	// The login may have been renewed, replaced or signed out meanwhile.
	asked, askedProf := acct, prof
	if acct, prof, err = readLive(); err != nil {
		return err
	}
	if askedProf == nil {
		prof = nil
	}
	if len(acct) == 0 || !sameToken(asked, acct) && !sameAccount(askedProf, prof) {
		return ErrUnknownOwner
	}
	return put(active)
}

func sameToken(a, b map[string]json.RawMessage) bool {
	t := a["claudeAiOauth"]
	return t != nil && bytes.Equal(t, b["claudeAiOauth"])
}

func email(prof json.RawMessage) string {
	var who struct {
		Email string `json:"emailAddress"`
		Org   string `json:"organizationName"`
	}
	_ = json.Unmarshal(prof, &who)
	if who.Email != "" && who.Org != "" {
		return who.Email + " (" + who.Org + ")"
	}
	return who.Email
}

// sameAccount compares two "oauthAccount" profiles. One person can be signed
// in to several organizations, each with a login of its own.
func sameAccount(a, b json.RawMessage) bool {
	type ident struct {
		Account string `json:"accountUuid"`
		Org     string `json:"organizationUuid"`
		Email   string `json:"emailAddress"`
	}
	var x, y ident
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	if x.Org != "" && y.Org != "" && x.Org != y.Org {
		return false
	}
	if x.Account != "" && y.Account != "" {
		return x.Account == y.Account
	}
	return x.Email != "" && strings.EqualFold(x.Email, y.Email)
}

func readOwner(stateDir string) (id string, recorded bool, err error) {
	b, err := os.ReadFile(filepath.Join(stateDir, ownerName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return strings.TrimSpace(string(b)), err == nil, err
}

func setOwner(stateDir, id string) error {
	return cfgfile.WriteFile(filepath.Join(stateDir, ownerName), []byte(id), true)
}

// Restore saves the live CLI login as Save does, then makes id's saved login
// the live one and reports whether it had one. An account with none leaves the
// CLI signed out, so it never inherits the previous account's login. from is
// the account that was active until now. stateDir holds the journal.
func Restore(stateDir, from, id string, ids []string) (bool, error) {
	h, err := home()
	if err != nil {
		return false, err
	}
	cutOff := unfinished(stateDir)
	// Until this is removed, Recover tries again on the next launch.
	journal := filepath.Join(stateDir, journalName)
	if err := cfgfile.WriteFile(journal, []byte(id), true); err != nil {
		return false, err
	}
	// Claude Code's refresh locks keep it from rotating the token between the
	// save and the swap. Both are held until the profile is written too.
	deadline := time.Now().Add(lockWait)
	dir := filepath.Join(h, ".claude")
	refreshA, err := fslock.Acquire(filepath.Join(dir, ".oauth_refresh.lock"), 60*time.Second, time.Until(deadline))
	if err != nil {
		return false, err
	}
	defer refreshA.Release()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		real = dir
	}
	refreshB, err := fslock.Acquire(real+".lock", 60*time.Second, time.Until(deadline))
	if err != nil {
		return false, err
	}
	defer refreshB.Release()

	if err := save(stateDir, from, ids, cutOff, nil); err != nil {
		return false, err
	}
	found, err := commit(h, id, deadline)
	if err != nil {
		return false, err
	}
	if err := setOwner(stateDir, id); err != nil {
		return false, err
	}
	return found, os.Remove(journal)
}

// Recover finishes a Restore that was interrupted, for instance by a crash
// between the Keychain write and the ~/.claude.json write. One for an account
// that is no longer active is left alone.
func Recover(stateDir, active string, ids []string) error {
	b, err := os.ReadFile(filepath.Join(stateDir, journalName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// An empty journal was cut off while being written. That is only done once
	// Claude Desktop has switched, so it was for the active account.
	id := strings.TrimSpace(string(b))
	if active == "" || id != "" && id != active {
		return nil
	}
	_, err = Restore(stateDir, active, active, ids)
	return err
}

// Forget deletes the account's saved CLI login, and what is recorded about it:
// a later account can get the same ID.
func Forget(stateDir, id string) error {
	owner, _, err := readOwner(stateDir)
	if err != nil {
		return err
	}
	if owner == id {
		if err := setOwner(stateDir, ""); err != nil {
			return err
		}
	}
	journal := filepath.Join(stateDir, journalName)
	if b, _ := os.ReadFile(journal); strings.TrimSpace(string(b)) == id {
		// Kept, for no account: the live login may still be half switched.
		if err := cfgfile.WriteFile(journal, []byte("-"), true); err != nil {
			return err
		}
	}
	return remove(storedService(id), "")
}

// commit swaps the live login for id's saved one. The profile is taken out
// first and put in last, so that one found beside a login is always its own.
func commit(h, id string, deadline time.Time) (bool, error) {
	blob, found, err := read(storedService(id), "")
	if err != nil {
		return false, err
	}
	stored := map[string]json.RawMessage{}
	if found {
		if stored, err = parseObject(blob); err != nil {
			return false, fmt.Errorf("saved CLI login: %w", err)
		}
	}
	before, _, err := read(liveService, keychainAccount())
	if err != nil {
		return false, err
	}
	path := globalConfig(h)
	doc, _ := readJSONFile(path)
	if err := writeProfile(path, nil, deadline); err != nil {
		return false, err
	}
	if err := writeLive(filepath.Join(h, ".claude"), stored, deadline); err != nil {
		if now, _, rerr := read(liveService, keychainAccount()); rerr == nil && now == before {
			err = errors.Join(err, writeProfile(path, doc["oauthAccount"], deadline))
		}
		return false, err
	}
	return found, writeProfile(path, stored[profileKey], deadline)
}

// writeLive replaces the live item's account keys with the stored ones and
// keeps every other key, under Claude Code's storage lock.
func writeLive(dir string, stored map[string]json.RawMessage, deadline time.Time) error {
	lock, err := fslock.Acquire(filepath.Join(dir, ".storage-write.lock"), 15*time.Second, time.Until(deadline))
	if err != nil {
		return err
	}
	defer lock.Release()

	acct := keychainAccount()
	blob, found, err := read(liveService, acct)
	if err != nil {
		return err
	}
	live := map[string]json.RawMessage{}
	if found {
		if live, err = parseObject(blob); err != nil {
			return fmt.Errorf("live Claude Code login: %w", err)
		}
	}
	merged := merge(live, stored)
	if len(merged) == 0 {
		return remove(liveService, acct)
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	return write(liveService, acct, string(out))
}

// merge is live without its account keys, plus stored's account keys.
func merge(live, stored map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range live {
		out[k] = v
	}
	for _, k := range accountKeys {
		delete(out, k)
		if v, ok := stored[k]; ok {
			out[k] = v
		}
	}
	return out
}

func pick(m map[string]json.RawMessage, keys []string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// writeProfile sets (or, for nil, removes) "oauthAccount" in ~/.claude.json
// and drops the account caches, under Claude Code's config lock. Every other
// key is kept. A file that is not a JSON object is left alone.
func writeProfile(path string, account json.RawMessage, deadline time.Time) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // keep a dotfiles symlink pointing at the real file
	}
	lock, err := fslock.Acquire(path+".lock", 10*time.Second, time.Until(deadline))
	if err != nil {
		return err
	}
	defer lock.Release()

	doc, err := readJSONFile(path)
	mode := fs.FileMode(0o600)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		doc = map[string]json.RawMessage{}
	case err != nil:
		return fmt.Errorf("%s: %w; left unchanged", path, err)
	default:
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	if account != nil {
		doc["oauthAccount"] = account
	} else {
		delete(doc, "oauthAccount")
	}
	for _, k := range cacheKeys {
		delete(doc, k)
	}
	if _, ok := doc["hasCompletedOnboarding"]; !ok {
		doc["hasCompletedOnboarding"] = json.RawMessage("true")
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".cdswitcher-tmp"
	if err := os.WriteFile(tmp, out, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// globalConfig is Claude Code's ~/.claude.json, or the legacy
// ~/.claude/.config.json when that one exists and is not empty.
func globalConfig(h string) string {
	legacy := filepath.Join(h, ".claude", ".config.json")
	if fi, err := os.Stat(legacy); err == nil && fi.Size() > 0 {
		return legacy
	}
	return filepath.Join(h, ".claude.json")
}

func readJSONFile(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseObject(string(b))
}

func parseObject(s string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, errors.New("not a JSON object")
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// keychainAccount is the account Claude Code files its item under: $USER, or
// claude-code-user when that is empty or has characters it rejects.
func keychainAccount() string {
	u := os.Getenv("USER")
	if u == "" {
		if h, err := home(); err == nil {
			u = filepath.Base(h)
		}
	}
	for _, r := range u {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return "claude-code-user"
		}
	}
	if u == "" {
		return "claude-code-user"
	}
	return u
}

// StoreDir holds each account's saved CLI login where Claude Code keeps its
// login in a file rather than the macOS Keychain. Set once at startup.
var StoreDir string

// The file store stands in for the Keychain on Linux and Windows: the live
// "item" is Claude Code's credentials file, an account's is a file of ours.
func fileFor(service string) (string, error) {
	if service == liveService {
		h, err := home()
		if err != nil {
			return "", err
		}
		return filepath.Join(h, ".claude", ".credentials.json"), nil
	}
	if StoreDir == "" {
		return "", errors.New("clicreds: StoreDir not set")
	}
	return filepath.Join(StoreDir, "cli-logins", strings.TrimPrefix(service, storedService(""))+".json"), nil
}

func fileRead(service, _ string) (string, bool, error) {
	p, err := fileFor(service)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return string(b), err == nil, err
}

// fileWrite replaces the file atomically, owner-only, through any symlink.
func fileWrite(service, _, data string) error {
	p, err := fileFor(service)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".cdswitcher-tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func fileRemove(service, _ string) error {
	p, err := fileFor(service)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
