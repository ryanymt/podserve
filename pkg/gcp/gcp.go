package gcp

// The three calls of docs/design/operator.md "Google APIs" (D9, D16), all over net/http: the
// Workload Identity token from the metadata server, Secret Manager's accessSecretVersion, and Cloud
// Logging's entries:list on the autoscaler's visibility log. Errors name the call and the HTTP
// status, and never include the token.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

// tokenMargin is how long before a token's expiry it stops being reused (operator.md).
const tokenMargin = 60 * time.Second

// New is a Client with the default URLs (the constants in types.go) and http.DefaultClient.
func New() *Client {
	return &Client{
		HTTP:             http.DefaultClient,
		MetadataURL:      MetadataURL,
		SecretManagerURL: SecretManagerURL,
		LoggingURL:       LoggingURL,
	}
}

// clock is the client's now: the test's clock when set, else the real one.
func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

type metadataToken struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

// Token returns the metadata server's access token, cached until tokenMargin before its expires_in
// runs out.
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	token, expires := c.token, c.expires
	c.mu.Unlock()
	if token != "" && c.clock().Before(expires.Add(-tokenMargin)) {
		return token, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.MetadataURL, nil)
	if err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token: HTTP %d", resp.StatusCode)
	}
	var got metadataToken
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	if got.AccessToken == "" {
		return "", fmt.Errorf("metadata token: no access_token in the response")
	}

	c.mu.Lock()
	c.token = got.AccessToken
	c.expires = c.clock().Add(time.Duration(got.ExpiresIn) * time.Second)
	c.mu.Unlock()
	return got.AccessToken, nil
}

// AccessSecret reads the latest version of secret (projects/P/secrets/S). A 404 is not found, not
// an error (a secret with no version, T9).
func (c *Client) AccessSecret(ctx context.Context, secret string) (value []byte, found bool, err error) {
	token, err := c.Token(ctx)
	if err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.SecretManagerURL+"/v1/"+secret+"/versions/latest:access", nil)
	if err != nil {
		return nil, false, fmt.Errorf("secret manager: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("secret manager: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("secret manager: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, false, fmt.Errorf("secret manager: %w", err)
	}
	value, err = base64.StdEncoding.DecodeString(body.Payload.Data)
	if err != nil {
		return nil, false, fmt.Errorf("secret manager: %w", err)
	}
	return value, true, nil
}

// entriesListRequest is the body operator.md gives entries:list; pageToken only from the second
// page on.
type entriesListRequest struct {
	ResourceNames []string `json:"resourceNames"`
	Filter        string   `json:"filter"`
	OrderBy       string   `json:"orderBy"`
	PageSize      int      `json:"pageSize"`
	PageToken     string   `json:"pageToken,omitempty"`
}

// errorMsg is a scale-up result's error: its messageId and its parameters, one of them the
// instance group URL whose /zones/<ZONE>/ part is the zone.
type errorMsg struct {
	MessageID  string   `json:"messageId"`
	Parameters []string `json:"parameters"`
}

// logEntry is the parts of a visibility-log entry the cause reads (D16).
type logEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Payload   struct {
		Decision *struct {
			EventID string `json:"eventId"`
			ScaleUp *struct {
				TriggeringPods []struct {
					Name string `json:"name"`
				} `json:"triggeringPods"`
			} `json:"scaleUp"`
		} `json:"decision"`
		ResultInfo *struct {
			Results []struct {
				EventID  string    `json:"eventId"`
				ErrorMsg *errorMsg `json:"errorMsg"`
			} `json:"results"`
		} `json:"resultInfo"`
	} `json:"jsonPayload"`
}

// zoneRe picks the zone out of an instance group URL (…/zones/<ZONE>/instanceGroups/…).
var zoneRe = regexp.MustCompile(`/zones/([^/]+)/`)

// verdict is the pod's latest scale-up result: its entry's timestamp and, when it failed, its error.
type verdict struct {
	at     time.Time
	errMsg *errorMsg
}

// ScaleUpCause returns the cause of pod's latest scale-up in project between from and to: the
// latest resultInfo result (by entry timestamp) joined to the pod's decisions by eventId decides —
// with an errorMsg its messageId and zone are the Cause, without one (the scale-up worked), or
// with no result at all, it is Cause{} and no error.
func (c *Client) ScaleUpCause(ctx context.Context, project, pod string, from, to time.Time) (Cause, error) {
	token, err := c.Token(ctx)
	if err != nil {
		return Cause{}, err
	}
	filter := `logName="projects/` + project + `/logs/` + VisibilityLog + `" AND timestamp>="` +
		from.UTC().Format(time.RFC3339) + `" AND timestamp<="` + to.UTC().Format(time.RFC3339) + `"`

	// Cloud Logging pages; the entries of all pages are read before joining (a result may precede
	// its decision in the log, and only the pages together hold the pod's whole window).
	var entries []json.RawMessage
	for page := ""; ; {
		body := entriesListRequest{
			ResourceNames: []string{"projects/" + project},
			Filter:        filter,
			OrderBy:       "timestamp asc",
			PageSize:      1000,
		}
		if page != "" {
			body.PageToken = page
		}
		payload, err := json.Marshal(body)
		if err != nil {
			return Cause{}, fmt.Errorf("cloud logging: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.LoggingURL+"/v2/entries:list",
			bytes.NewReader(payload))
		if err != nil {
			return Cause{}, fmt.Errorf("cloud logging: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return Cause{}, fmt.Errorf("cloud logging: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return Cause{}, fmt.Errorf("cloud logging: HTTP %d", resp.StatusCode)
		}
		var listed struct {
			Entries       []json.RawMessage `json:"entries"`
			NextPageToken string            `json:"nextPageToken"`
		}
		err = json.NewDecoder(resp.Body).Decode(&listed)
		resp.Body.Close()
		if err != nil {
			return Cause{}, fmt.Errorf("cloud logging: %w", err)
		}
		entries = append(entries, listed.Entries...)
		if listed.NextPageToken == "" {
			break
		}
		page = listed.NextPageToken
	}

	// The pod's scale-up decisions give the eventIds of its results.
	events := map[string]bool{}
	for _, raw := range entries {
		var e logEntry
		if json.Unmarshal(raw, &e) != nil || e.Payload.Decision == nil || e.Payload.Decision.ScaleUp == nil {
			continue
		}
		for _, p := range e.Payload.Decision.ScaleUp.TriggeringPods {
			if p.Name == pod && e.Payload.Decision.EventID != "" {
				events[e.Payload.Decision.EventID] = true
			}
		}
	}

	// The latest of those results, by its entry's timestamp, decides; an entry's first matching
	// result is its verdict (a result without an errorMsg is a scale-up that worked).
	var latest verdict
	found := false
	for _, raw := range entries {
		var e logEntry
		if json.Unmarshal(raw, &e) != nil || e.Payload.ResultInfo == nil {
			continue
		}
		for _, r := range e.Payload.ResultInfo.Results {
			if !events[r.EventID] {
				continue
			}
			if !found || e.Timestamp.After(latest.at) {
				latest = verdict{e.Timestamp, r.ErrorMsg}
				found = true
			}
			break
		}
	}
	if !found || latest.errMsg == nil {
		return Cause{}, nil
	}

	kind := CauseOther
	switch latest.errMsg.MessageID {
	case MsgQuotaExceeded:
		kind = CauseQuota
	case MsgOutOfResources:
		kind = CauseOutOfResources
	}
	zone := ""
	for _, p := range latest.errMsg.Parameters {
		if m := zoneRe.FindStringSubmatch(p); m != nil {
			zone = m[1]
			break
		}
	}
	return Cause{Kind: kind, MessageID: latest.errMsg.MessageID, Zone: zone, At: latest.at}, nil
}
