package main

// Parked spine test (P05 T2) for T16: `git mv` it to cmd/podserve/init_version_test.go, unchanged.
// `podserve init` compares the CLI's version with the checkout's release before it builds anything
// (docs/design/cli.md, "Checks the checkout's version first"; P05 AC7).

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestInitChecksTheCheckoutsVersion(t *testing.T) {
	const (
		top  = "# Changelog\n\nAll notable changes.\n\n"
		v030 = top + "## v0.3.0\n\nText.\n\n## v0.2.1\n"
		none = ""
	)
	building := "Building the fetch image with Cloud Build...\n"
	for name, c := range map[string]struct {
		version, changelog string
		code               int
		first              string // stdout's start when init goes on
		stderr             string // when it doesn't
	}{
		"the same release":       {"v0.3.0", v030, 0, building, ""},
		"dev":                    {"dev", v030, 0, building, ""},
		"dev, no changelog":      {"dev", none, 0, building, ""},
		"an older checkout":      {"v0.3.0", top + "## v0.2.1\n", 2, "", "podserve: this CLI is v0.3.0, but this checkout is v0.2.1 (CHANGELOG.md); run init from a checkout of v0.3.0, or pass both --fetch-image and --operator-image\n"},
		"a newer checkout":       {"v0.2.1", v030, 2, "", "podserve: this CLI is v0.2.1, but this checkout is v0.3.0 (CHANGELOG.md); run init from a checkout of v0.2.1, or pass both --fetch-image and --operator-image\n"},
		"a patch apart":          {"v0.3.1", v030, 2, "", "podserve: this CLI is v0.3.1, but this checkout is v0.3.0 (CHANGELOG.md); run init from a checkout of v0.3.1, or pass both --fetch-image and --operator-image\n"},
		"an untagged build":      {"v0.0.0-20261119024823-322d7cb47438", v030, 0, "warning: this CLI is a development build (v0.0.0-20261119024823-322d7cb47438); the images are built from this checkout (v0.3.0)\n" + building, ""},
		"after a tag":            {"v0.3.1-0.20270105101112-322d7cb47438", v030, 0, "warning: this CLI is a development build (v0.3.1-0.20270105101112-322d7cb47438); the images are built from this checkout (v0.3.0)\n" + building, ""},
		"a dirty release":        {"v0.3.0+dirty", v030, 0, "warning: this CLI is a development build (v0.3.0+dirty); the images are built from this checkout (v0.3.0)\n" + building, ""},
		"a pre-release":          {"v0.3.0-rc.1", v030, 0, "warning: this CLI is a development build (v0.3.0-rc.1); the images are built from this checkout (v0.3.0)\n" + building, ""},
		"no changelog":           {"v0.3.0", none, 0, "note: no release in CHANGELOG.md here, so init can't check that this checkout is v0.3.0\n" + building, ""},
		"no changelog, untagged": {"v0.0.0-20261119024823-322d7cb47438", none, 0, "note: no release in CHANGELOG.md here, so init can't check that this checkout is v0.0.0-20261119024823-322d7cb47438\n" + building, ""},
		"no release at the top":  {"v0.3.0", top + "## Unreleased\n\n## v0.2.1\n", 0, "note: no release in CHANGELOG.md here, so init can't check that this checkout is v0.3.0\n" + building, ""},
		"a dated heading":        {"v0.3.0", top + "## v0.3.0 (2027-01-05)\n", 0, building, ""},
	} {
		t.Run(name, func(t *testing.T) {
			initDir(t, true)
			if c.changelog != "" {
				if err := os.WriteFile("CHANGELOG.md", []byte(c.changelog), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e := newEnv(t, true)
			code := runVersion(e, c.version, "init", "--config", "terraform-output.json")
			if code != c.code {
				t.Fatalf("exit %d, want %d\n%s", code, c.code, e.stderr.String())
			}
			if c.code != 0 {
				if e.stderr.String() != c.stderr || e.stdout.String() != "" || len(e.execs) != 0 {
					t.Errorf("stderr\n got: %q\nwant: %q\nstdout %q, execs %v: nothing runs before the check", e.stderr.String(), c.stderr, e.stdout.String(), e.execs)
				}
				return
			}
			if !strings.HasPrefix(e.stdout.String(), c.first) {
				t.Errorf("stdout starts\n got: %q\nwant: %q", e.stdout.String(), c.first)
			}
		})
	}
}

// With both images given, init builds nothing, so any checkout will do, or none.
func TestInitGivenImagesChecksNoVersion(t *testing.T) {
	oldCheckout := func(t *testing.T, operatorDockerfile bool) {
		initDirWith(t, false, operatorDockerfile)
		if err := os.WriteFile("CHANGELOG.md", []byte("## v0.2.1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("both given", func(t *testing.T) {
		oldCheckout(t, false)
		e := newEnv(t, true)
		code := runVersion(e, "v0.3.0", "init", "--config", "terraform-output.json",
			"--fetch-image", "r/fetch@sha256:1", "--operator-image", "r/operator@sha256:2")
		if code != 0 || !strings.HasPrefix(e.stdout.String(), "Fetch image: r/fetch@sha256:1 (given)\n") {
			t.Errorf("exit %d\nstdout %q\nstderr %q", code, e.stdout.String(), e.stderr.String())
		}
	})
	t.Run("one given: the other is built from this checkout", func(t *testing.T) {
		oldCheckout(t, true)
		e := newEnv(t, true)
		if code := runVersion(e, "v0.3.0", "init", "--config", "terraform-output.json", "--fetch-image", "r/fetch@sha256:1"); code != 2 {
			t.Errorf("exit %d, want 2", code)
		}
	})
}

// runVersion is e.run for a CLI of the given version.
func runVersion(e *env, version string, args ...string) int {
	e.stdout.Reset()
	e.stderr.Reset()
	d := e.deps()
	d.Version = version
	return run(context.Background(), args, d)
}
