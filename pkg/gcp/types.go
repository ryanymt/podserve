// Package gcp is the operator's Google API calls (docs/design/operator.md "Google APIs", P03 D9):
// the Workload Identity token from the GKE metadata server, Secret Manager's accessSecretVersion,
// and Cloud Logging's entries:list on the cluster autoscaler's visibility log (D16). All over
// net/http, with no client library.
//
// Spine file (P03 T10): types, constants and the contract of each function. T13 implements them in
// gcp.go, against the recorded responses in testdata/gcp/:
//
//	// New is a Client with the default URLs (the constants below) and http.DefaultClient.
//	func New() *Client
//
//	// Token returns the metadata server's access token: GET MetadataURL with header
//	// "Metadata-Flavor: Google". It is cached until 60 s before its expires_in runs out.
//	func (c *Client) Token(ctx context.Context) (string, error)
//
//	// AccessSecret reads the latest version of secret, a resource name projects/P/secrets/S:
//	// GET SecretManagerURL + "/v1/" + secret + "/versions/latest:access", with the bearer token.
//	// It returns the base64-decoded payload.data and found true; a 404 is found false and no error
//	// (a secret with no version, T9); any other non-200 is an error naming the call and the status.
//	func (c *Client) AccessSecret(ctx context.Context, secret string) (value []byte, found bool, err error)
//
//	// ScaleUpCause reads the autoscaler's visibility log in project between from and to (RFC 3339,
//	// UTC) with POST LoggingURL + "/v2/entries:list", the body operator.md gives, following
//	// nextPageToken, and returns the cause for pod: the latest decision.scaleUp entry whose
//	// triggeringPods names pod gives an eventId; the resultInfo.results[] entries with those eventIds
//	// are its results, and the latest of them (by entry timestamp) decides: with an errorMsg, its
//	// messageId and its parameters (the instance group URL, whose /zones/<ZONE>/ part is the zone)
//	// give the Cause, At being that entry's timestamp; without one (the scale-up worked), or with no
//	// result at all, it is Cause{} and no error. Kind is CauseOther for any other messageId.
//	func (c *Client) ScaleUpCause(ctx context.Context, project, pod string, from, to time.Time) (Cause, error)
//
// Errors name the call ("metadata token", "secret manager", "cloud logging") and the HTTP status,
// and never include the token.
package gcp

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// The endpoints (operator.md). Tests point Client's fields at a local server instead.
const (
	MetadataURL      = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	SecretManagerURL = "https://secretmanager.googleapis.com"
	LoggingURL       = "https://logging.googleapis.com"
	// VisibilityLog is the autoscaler's log name within a project, URL-escaped as Logging wants it.
	VisibilityLog = "container.googleapis.com%2Fcluster-autoscaler-visibility"
)

// The autoscaler's messageIds podserve names (D16; recorded in T9).
const (
	MsgQuotaExceeded  = "scale.up.error.quota.exceeded"
	MsgOutOfResources = "scale.up.error.out.of.resources"
)

// CauseKind is what stopped a scale-up, as the autoscaler logged it.
type CauseKind string

const (
	CauseNone           CauseKind = ""
	CauseQuota          CauseKind = "quota"            // scale.up.error.quota.exceeded
	CauseOutOfResources CauseKind = "out-of-resources" // scale.up.error.out.of.resources
	CauseOther          CauseKind = "other"            // another scale.up.error.* messageId
)

// Cause is the autoscaler's verdict on the latest scale-up a pod triggered.
type Cause struct {
	Kind      CauseKind
	MessageID string    // the raw messageId
	Zone      string    // from the instance group URL, "" when there is none
	At        time.Time // the resultInfo entry's timestamp
}

// API is what the reconcile needs from Google (T14 tests use a fake).
type API interface {
	AccessSecret(ctx context.Context, secret string) (value []byte, found bool, err error)
	ScaleUpCause(ctx context.Context, project, pod string, from, to time.Time) (Cause, error)
}

// Client calls the three endpoints over HTTP. Its URL fields default to the constants above.
type Client struct {
	HTTP             *http.Client
	MetadataURL      string
	SecretManagerURL string
	LoggingURL       string

	mu      sync.Mutex
	token   string
	expires time.Time
	now     func() time.Time // nil means time.Now; tests set it
}
