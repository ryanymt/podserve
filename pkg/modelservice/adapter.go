package modelservice

// adapter.go is the adapter check as the CLI and the operator run it (v0.6, P08 D-117, D-118; docs/design/cli.md,
// "An adapter"). Spine file (P08 T2): the types and the contract; T6 adds the function, in
// modelservice.go, pinned by testdata/spine/modelservice/adapter_test.go:
//
//	func CheckAdapter(ctx context.Context, hub Hub, c AdapterCheck) (a profile.Adapter, res profile.AdapterResult, ref *Refusal, err error)
//
//  1. hub must be an AdapterHub too, or err says it isn't (a bug, never an answer of the Hub's).
//  2. It reads the adapter. A *profile.Refusal the reader returns is ref; any other error is a *RepoError with the
//     adapter's repo and revision.
//  3. An adapter without a Config is refused at once: profile.CheckAdapter with an empty base, which its first two
//     checks never read. Otherwise the base is c.Base at c.BaseRevision, or with "" the repo the adapter names, at
//     "main"; with neither, err is ErrNoBase.
//  4. It reads the base with hub.Model. An error is a *RepoError with the base's repo and revision.
//  5. It returns profile.CheckAdapter's answer against the embedded catalogue: ref for its *profile.Refusal, err for
//     anything else.
//
// a is what was read, with Repo always set: the caller prints it beside a refusal too.

import (
	"context"
	"errors"

	"github.com/ryanymt/podserve/pkg/profile"
)

// AdapterHub reads a repo as an adapter; it is hf.AdapterReader. *hf.Client satisfies it from T4, and callers reach it by
// a type assertion on their Hub.
type AdapterHub interface {
	Adapter(ctx context.Context, repo, revision string) (profile.Adapter, error)
}

// AdapterCheck is what CheckAdapter checks. A revision of "" is "main".
type AdapterCheck struct {
	Repo, Revision     string
	Base, BaseRevision string // the base model's repo; "" for the one the adapter names
	Request            profile.AdapterRequest
}

// ErrNoBase: no base was asked for, and the adapter names none.
var ErrNoBase = errors.New("the adapter doesn't say which model it was made on")

// RepoError is an error of the Hub with the repo it was about, since a check reads two.
type RepoError struct {
	Repo, Revision string
	Err            error
}

func (e *RepoError) Error() string { return e.Repo + "@" + e.Revision + ": " + e.Err.Error() }
func (e *RepoError) Unwrap() error { return e.Err }
