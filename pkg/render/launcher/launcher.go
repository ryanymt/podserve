// Package launcher holds the script that wraps vLLM in every model pod (v0.4, P06 D10, D15, D16), and
// the read-ahead's folder list, embedded so that the operator and the CLI's --dry-run render the same
// pod. docs/design/platform.md "The launcher" is its contract. Spine file (P06 T2): T7 writes
// launcher.py; ahead-dirs.txt is regenerated only with the pinned vLLM image (platform.md "Data files"),
// and ahead-dirs.b64 from it with gen_ahead_dirs.go.
package launcher

import (
	_ "embed"

	"github.com/ryanymt/podserve/pkg/render"
)

// Source is launcher.py, which render passes inline (`python3 -c SOURCE`).
//
//go:embed launcher.py
var Source string

// aheadDirs is ahead-dirs.b64: ahead-dirs.txt (the folders a vLLM v0.32.0 start opens, one a line,
// sorted: P06 T1's trace of the pinned image) gzipped at gzip.BestCompression with an empty header (no
// name, no time), in base64 (standard, padded), with no newline. It is kept as a file, not gzipped here,
// because compress/flate writes other bytes in other Go versions and the argument is in every read-ahead
// pod's args: these are Go 1.26's bytes, the ones every operator image so far has rendered. The command
// that regenerates it is in gen_ahead_dirs.go.
//
//go:embed ahead-dirs.b64
var aheadDirs string

// AheadDirs is the folder list as the launcher's --read-ahead takes it: ahead-dirs.b64, as is, so the
// argument is the same whichever Go builds the binary.
func AheadDirs() string {
	return aheadDirs
}

// Files is the launcher as render.Input takes it.
func Files() render.Launcher {
	return render.Launcher{Source: Source, AheadDirs: AheadDirs()}
}
