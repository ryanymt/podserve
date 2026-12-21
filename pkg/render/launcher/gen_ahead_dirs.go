//go:build ignore

// gen_ahead_dirs writes ahead-dirs.b64 from ahead-dirs.txt: the list gzipped at gzip.BestCompression with
// an empty header (no name, no time), in base64 (standard, padded), with no newline. compress/flate writes
// other bytes in other Go versions (Go 1.27 differs from Go 1.26), so run it with Go 1.26, the version that
// go.mod, CI and the operator image build with, and only when ahead-dirs.txt changes:
//
//	cd pkg/render/launcher && GOTOOLCHAIN=go1.26.12 go run gen_ahead_dirs.go
//
// GOTOOLCHAIN downloads that Go once from the Go proxy. Then update the sha256 that launcher_test.go pins,
// and say in the CHANGELOG that every read-ahead pod restarts at the upgrade. When go.mod moves to a newer
// Go, keeping these bytes or taking the new ones is a decision: change goVersion below only with it.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"runtime"
	"strings"
)

// goVersion is the Go whose gzip bytes ahead-dirs.b64 holds.
const goVersion = "go1.26."

func main() {
	if !strings.HasPrefix(runtime.Version(), goVersion) {
		fail(fmt.Errorf("this is %s; run it with GOTOOLCHAIN=go1.26.12 (its gzip bytes are the ones shipped)", runtime.Version()))
	}
	text, err := os.ReadFile("ahead-dirs.txt")
	if err != nil {
		fail(err)
	}
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		fail(err)
	}
	if _, err := w.Write(text); err != nil {
		fail(err)
	}
	if err := w.Close(); err != nil {
		fail(err)
	}
	arg := base64.StdEncoding.EncodeToString(b.Bytes())
	if err := os.WriteFile("ahead-dirs.b64", []byte(arg), 0o644); err != nil {
		fail(err)
	}
	fmt.Printf("ahead-dirs.b64: %d bytes, sha256 %x (%s)\n", len(arg), sha256.Sum256([]byte(arg)), runtime.Version())
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "gen_ahead_dirs:", err)
	os.Exit(1)
}
