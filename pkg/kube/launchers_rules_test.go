package kube_test

// Rules kube.HTTPLaunchers already followed that no test pinned (P06 K32; the T10–T15 review's minor 4, in P06's
// checkpoint note t10-t15.md): a report of at most 1 MiB, and no redirect followed. Each
// case names the mutant it was run against and failed there. It uses podServers and servingPods of
// podmetrics_test.go, and reportPage and launcherReport of launchers_test.go.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ryanymt/podserve/pkg/kube"
)

// K2 (launchers.go, readReport: the size check removed): a report of 1 MiB is read; one byte more is the pod's
// error.
func TestALaunchersReportIsAtMost1MiB(t *testing.T) {
	padded := func(size int) string { // the report's JSON still, padded with spaces
		return launcherReport + strings.Repeat(" ", size-len(launcherReport))
	}
	port := podServers(t, reportPage(padded(1<<20)), reportPage(padded(1<<20+1)))
	got := (&kube.HTTPLaunchers{Port: port}).Reports(context.Background(), servingPods("127.0.0.1", "127.0.0.2"))
	if got[0].Err != nil || got[0].Report.CacheKey != "c-8b-l4-1" {
		t.Errorf("a report of 1 MiB: %+v", got[0])
	}
	if got[1].Err == nil {
		t.Error("a report of 1 MiB and a byte was taken")
	}
}

// K3 (launchers.go, launcherCall: CheckRedirect removed): a launcher that answers with a redirect is that pod's
// error, for the report and for the drain, and the client never goes where it points.
func TestALauncherIsNeverFollowedOnARedirect(t *testing.T) {
	var followed atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(launcherReport))
	}))
	defer elsewhere.Close()
	port := podServers(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	})
	l := &kube.HTTPLaunchers{Port: port}
	if got := l.Reports(context.Background(), servingPods("127.0.0.1")); got[0].Err == nil {
		t.Errorf("a report behind a redirect: %+v, want the pod's error", got[0].Report)
	}
	_ = l.Drain(context.Background(), servingPods("127.0.0.1"), true)
	_ = l.Drain(context.Background(), servingPods("127.0.0.1"), false)
	if n := followed.Load(); n != 0 {
		t.Errorf("the redirect was followed %d times", n)
	}
}
