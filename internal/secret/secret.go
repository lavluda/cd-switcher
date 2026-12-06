// Package secret decrypts Claude Desktop's locally cached OAuth token from a
// profile snapshot's config.json, using the OS's "safe storage" key. Unlike
// the rest of CD-Switcher (which only ever copies encrypted files around),
// this package decrypts credentials transiently, in memory, so usage stats
// can be fetched for display. Nothing decrypted is ever written to disk or
// logged.
package secret

import (
	"errors"
	"runtime"
	"time"
)

// ErrUnsupported is returned on platforms where reading the session
// credential is not yet implemented.
var ErrUnsupported = errors.New("secret: reading credentials is not supported on this platform")

// ErrNoCredential is returned when a profile snapshot has no usable token.
var ErrNoCredential = errors.New("secret: no usable session credential found")

// ErrKeychain means the OS refused or failed to give out Claude's storage key
// (on macOS, the "Claude Safe Storage" Keychain item was denied or missing).
var ErrKeychain = errors.New("secret: cannot read Claude's storage key")

// TokenEntry is one entry of Claude Desktop's decrypted oauth:tokenCacheV2
// map, keyed by "<account>:<org>:<api-base>:<scopes>".
type TokenEntry struct {
	Token            string `json:"token"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresAt        int64  `json:"expiresAt"` // ms since epoch
	SubscriptionType string `json:"subscriptionType"`
	RateLimitTier    string `json:"rateLimitTier"`
}

// Credential is the bearer token needed to call Claude's usage API, plus the
// refresh token and plan metadata stored next to it. CacheKey identifies the
// oauth:tokenCacheV2 entry so a refresh can be written back to that entry.
type Credential struct {
	CacheKey         string
	Token            string
	RefreshToken     string
	ExpiresAt        time.Time
	SubscriptionType string
	RateLimitTier    string
}

// UpdateStoredToken re-encrypts cred back into the profile snapshot's
// config.json. Call it after a refresh-token grant so a rotated refresh token
// replaces the one on disk. The access token is still only used in memory for
// the usage request; this write keeps the stored grant valid.
func UpdateStoredToken(snapshotDir string, cred Credential) error {
	return updateStoredToken(snapshotDir, cred)
}

// CanStoreRefreshed reports whether UpdateStoredToken works on this platform.
// Where it does not, callers must not refresh at all: the server may rotate
// the refresh token, and the one left in the snapshot would then be dead.
func CanStoreRefreshed() bool { return runtime.GOOS != "windows" }

// SessionCredential decrypts and returns the OAuth bearer token stored in the
// profile snapshot at snapshotDir (a profile.Store.ProfileDir(id) result).
// This is best-effort: only the active profile's token is guaranteed fresh,
// inactive profiles may already be expired. Callers must treat any error as
// "stats unavailable", not a hard failure.
func SessionCredential(snapshotDir string) (Credential, error) {
	return sessionCredential(snapshotDir)
}
