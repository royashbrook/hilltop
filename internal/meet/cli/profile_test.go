package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A build with its own ProfileName never opens the usual folder, and what was
// chosen there, such as a server, doesn't reach it.
func TestProfileNameKeepsBuildsApart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HILLTOP_HOME", "")
	none := &args{flags: map[string]string{}}
	if got, want := profileDir(none), filepath.Join(home, ".local", "share", "hilltop"); got != want {
		t.Fatalf("usual profile is %q, want %q", got, want)
	}
	bare := func(argv ...string) (int, string) {
		var out, errOut bytes.Buffer
		return Run(context.Background(), "hilltop", argv, strings.NewReader(""), &out, &errOut), out.String()
	}
	if code, out := bare("server", "use", "https://usual.example", "--json"); code != 0 {
		t.Fatalf("server use: %d %q", code, out)
	}
	if code, out := bare("name", "--json"); code != 0 || !strings.Contains(out, `"server":"https://usual.example"`) {
		t.Fatalf("the usual profile lost its server: %d %q", code, out)
	}

	old := ProfileName
	ProfileName = "hilltop-apart"
	t.Cleanup(func() { ProfileName = old })
	if got, want := profileDir(none), filepath.Join(home, ".local", "share", "hilltop-apart"); got != want {
		t.Fatalf("named profile is %q, want %q", got, want)
	}
	if code, out := bare("name", "--json"); code != 0 || strings.Contains(out, "usual.example") {
		t.Fatalf("the named build saw the usual profile's server: %d %q", code, out)
	}
	// With no home at all, each still has a folder of its own.
	t.Setenv("HOME", "")
	if got := profileDir(none); got != ".hilltop-apart" {
		t.Fatalf("named profile without a home is %q", got)
	}
	ProfileName = "hilltop"
	if got := profileDir(none); got != ".hilltop" {
		t.Fatalf("usual profile without a home is %q", got)
	}
	ProfileName = "hilltop-apart"
	t.Setenv("HOME", home)
	// --profile and HILLTOP_HOME still win.
	if got := profileDir(&args{flags: map[string]string{"profile": "/elsewhere"}}); got != "/elsewhere" {
		t.Fatalf("--profile gave %q", got)
	}
	t.Setenv("HILLTOP_HOME", "/home-var")
	if got := profileDir(none); got != "/home-var" {
		t.Fatalf("HILLTOP_HOME gave %q", got)
	}
}
