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
//	// nextPageToken, and returns the cause of the scale-up failure ev is about (V5, P05). Every
//	// decision.scaleUp entry whose triggeringPods names ev.Pod gives an eventId; the
//	// resultInfo.results[] entries with those eventIds and an errorMsg are the pod's failures, each
//	// with its messageId, the zone in its parameters (the instance group URL's /zones/<ZONE>/ part)
//	// and its entry's timestamp. A result without an errorMsg (a scale-up that worked) is no failure
//	// and clears nothing. Of those failures:
//	//   - with ev.Zones, only the ones in one of those zones count, and the one nearest in time to ev.At
//	//     wins;
//	//   - without any (a NotTriggerScaleUp event names no zone), the latest one at or before ev.At
//	//     plus EventSlack wins: the failure the autoscaler is backing off from;
//	//   - a failure more than EventSlack after ev.At never counts, nor, with zones, one more than
//	//     EventSlack before it.
//	// With none left it is Cause{} and no error. Kind is CauseOther for a messageId podserve doesn't
//	// name.
//	func (c *Client) ScaleUpCause(ctx context.Context, project string, ev ScaleUpEvent, from, to time.Time) (Cause, error)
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

// ScaleUpEvent is the Kubernetes event a cause is asked for: kube.Diagnosis' Pod, Zones and EventAt.
type ScaleUpEvent struct {
	Pod   string
	Zones []string  // the zones a FailedScaleUp names, nil for a NotTriggerScaleUp
	At    time.Time // the event's lastTimestamp
}

// EventSlack is how far an event's time and its log entry's may differ.
const EventSlack = 2 * time.Minute

// Cause is why the scale-up an event is about failed, from the autoscaler's log.
type Cause struct {
	Kind      CauseKind
	MessageID string    // the raw messageId
	Zone      string    // from the instance group URL, "" when there is none
	At        time.Time // the resultInfo entry's timestamp
}

// API is what the reconcile needs from Google (T14 tests use a fake).
type API interface {
	AccessSecret(ctx context.Context, secret string) (value []byte, found bool, err error)
	ScaleUpCause(ctx context.Context, project string, ev ScaleUpEvent, from, to time.Time) (Cause, error)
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
