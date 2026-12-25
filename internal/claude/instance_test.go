package claude

import (
	"path/filepath"
	"testing"
)

func TestDataDirFromArgs(t *testing.T) {
	dir, ok := DataDirFromArgs([]string{"Claude", "--user-data-dir=/tmp/acct"})
	if !ok || dir != filepath.FromSlash("/tmp/acct") {
		t.Fatalf("got %q %v", dir, ok)
	}
	dir, ok = DataDirFromArgs([]string{"Claude", "--user-data-dir", "/tmp/other"})
	if !ok || dir != filepath.FromSlash("/tmp/other") {
		t.Fatalf("got %q %v", dir, ok)
	}
	if _, ok := DataDirFromArgs([]string{"Claude"}); ok {
		t.Fatal("expected no data dir")
	}
}
