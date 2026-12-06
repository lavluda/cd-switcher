package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/test"

	"github.com/lavluda/cd-switcher/internal/profile"
	"github.com/lavluda/cd-switcher/internal/secret"
)

// texts collects every string drawn under o, descending into widget renderers.
func texts(o fyne.CanvasObject) string {
	var b strings.Builder
	var walk func(fyne.CanvasObject)
	walk = func(o fyne.CanvasObject) {
		switch v := o.(type) {
		case *canvas.Text:
			b.WriteString(v.Text + "\n")
		case *fyne.Container:
			for _, c := range v.Objects {
				walk(c)
			}
		case fyne.Widget:
			for _, c := range test.WidgetRenderer(v).Objects() {
				walk(c)
			}
		}
	}
	walk(o)
	return b.String()
}

func TestHomeActiveCardStates(t *testing.T) {
	test.NewApp()
	c := homePalette()
	work := profile.Profile{ID: "p1", Label: "Work"}
	keychainErr := fmt.Errorf("%w: exit status 51", secret.ErrKeychain)

	cases := []struct {
		name      string
		st        activeState
		want, not []string
	}{
		{"claude missing", activeState{claudeMissing: true}, []string{"Claude Desktop not found", "Retry"}, []string{"Active"}},
		{"adding", activeState{pending: true}, []string{"Adding an account", "Save account", "Cancel"}, []string{"Active"}},
		{"adding side by side", activeState{pending: true, parallel: true}, []string{"Save account"}, []string{"Cancel"}},
		{"no account", activeState{}, []string{"No account"}, []string{"Active", "Limits appear"}},
		{"keychain denied", activeState{active: work, hasActive: true, statsErr: keychainErr}, []string{"Work", "Active", "Claude Safe Storage"}, []string{"Limits appear"}},
		{"other error", activeState{active: work, hasActive: true, statsErr: fmt.Errorf("timeout")}, []string{"Couldn't read limits: timeout"}, nil},
		{"loading", activeState{active: work, hasActive: true}, []string{"Limits appear after the next refresh."}, nil},
	}
	for _, tc := range cases {
		got := texts(a.homeActiveCard(c, tc.st, "", "", 0, 0, time.Time{}, time.Time{}, false, false))
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in:\n%s", tc.name, w, got)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: unexpected %q in:\n%s", tc.name, n, got)
			}
		}
	}
}
