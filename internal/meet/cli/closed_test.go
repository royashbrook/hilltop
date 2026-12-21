package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// The signup address is only for a closed server, and only on this machine.
func TestSignupsNeedsClosedAndLoopback(t *testing.T) {
	profile := t.TempDir()
	for _, extra := range [][]string{
		{"--signups", "127.0.0.1:0"},
		{"--closed", "--signups", "0.0.0.0:0"},
		{"--closed", "--signups", "192.0.2.1:7461"},
		{"--closed", "--signups", "localhost:7461"},
		{"--closed", "--signups", "7461"},
	} {
		argv := append([]string{"server", "run", "--data", filepath.Join(t.TempDir(), "srv"), "--listen", "127.0.0.1:0", "--json"}, extra...)
		if code, out, errOut := runCLI(t, profile, "", argv...); code == 0 || !strings.Contains(out+errOut, "--signups") {
			t.Fatalf("%v: got %d %q %q, want a refusal naming --signups", extra, code, out, errOut)
		}
	}
}
