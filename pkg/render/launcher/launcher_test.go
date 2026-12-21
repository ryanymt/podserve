package launcher_test

// P06 T2 (spine): the embedded read-ahead list round-trips, and its argument is stable. Tests run in this
// folder, so they read ahead-dirs.txt and ahead-dirs.b64 by name.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/render/launcher"
)

func TestAheadDirsRoundTrip(t *testing.T) {
	arg := launcher.AheadDirs()
	if arg != launcher.AheadDirs() {
		t.Fatal("AheadDirs differs between two calls")
	}
	raw, err := base64.StdEncoding.DecodeString(arg)
	if err != nil {
		t.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "" || !r.ModTime.IsZero() {
		t.Errorf("gzip header: name %q, time %v; want neither", r.Name, r.ModTime)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("ahead-dirs.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(text, list) {
		t.Errorf("ahead-dirs.b64 unzips to %d bytes that aren't ahead-dirs.txt's %d: regenerate it (gen_ahead_dirs.go)", len(text), len(list))
	}
	dirs := strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
	if len(dirs) < 1000 || len(arg) > 20000 {
		t.Errorf("%d folders, %d bytes of argument: want T1's list (1,928 folders, about 15.6 KB)", len(dirs), len(arg))
	}
	for i, d := range dirs {
		if !strings.HasPrefix(d, "/") || (i > 0 && d <= dirs[i-1]) {
			t.Fatalf("line %d %q: want absolute folders, sorted, no repeats", i+1, d)
		}
	}
	if f := launcher.Files(); f.Source != launcher.Source || f.AheadDirs != arg {
		t.Error("Files doesn't carry Source and AheadDirs")
	}
}

// The argument's bytes are in every read-ahead pod's args, so a change restarts those pods at the upgrade. They
// are ahead-dirs.b64's, kept as a file because Go's gzip writes other bytes in other versions: Go 1.27 differs from
// the Go 1.26 that go.mod, CI and the operator image use (review note 5 at the T2 checkpoint; CI found it after
// P06's close). If a change is meant (a new list), regenerate the file with gen_ahead_dirs.go, update the hash and
// say in the CHANGELOG that those pods restart.
func TestAheadDirsArgumentIsPinned(t *testing.T) {
	const want = "4300132567deddc8d9dbd5d9c5301dd8c6a59481c04960fbdcfdb9f107dcea9a" // Go 1.26's gzip of ahead-dirs.txt
	file, err := os.ReadFile("ahead-dirs.b64")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(file)); got != want {
		t.Errorf("sha256 of ahead-dirs.b64 = %s, want %s: the read-ahead argument changed", got, want)
	}
	if launcher.AheadDirs() != string(file) {
		t.Error("AheadDirs() isn't ahead-dirs.b64 as is")
	}
}
