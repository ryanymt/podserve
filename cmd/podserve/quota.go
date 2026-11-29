package main

// quota.go runs the gcloud commands of the GPU quota check (docs/design/cli.md, plan "Quota",
// deploy "Quota preflight") through deps.Output, which closes stdin and kills each run after
// quota.Timeout (D3), so it can't prompt or hang, and whose output never reaches the terminal.
// What the answers mean — and every line they print — is pkg/quota's.

import (
	"context"

	"github.com/ryanymt/podserve/pkg/quota"
)

// resolveQuotaPlace reads the project and region a quota check counts against: a non-empty flag
// wins, otherwise gcloud's config answers, each with its own run, the project first, and when the
// project has no answer the region isn't read (docs/design/cli.md, plan "Quota"). The reason is ""
// when both are known, otherwise quota.GcloudWhy for a run that failed and quota.NoProject or
// quota.NoRegion for an empty answer; project and region hold whatever was found so far.
func resolveQuotaPlace(ctx context.Context, d deps, project, region string) (string, string, string) {
	if project == "" {
		stdout, stderr, err := d.Output(ctx, quota.Timeout, "gcloud", "config", "get-value", "project", "--quiet")
		if err != nil {
			return project, region, quota.GcloudWhy(stderr, err)
		}
		if project = quota.ConfigValue(stdout); project == "" {
			return project, region, quota.NoProject
		}
	}
	if region == "" {
		stdout, stderr, err := d.Output(ctx, quota.Timeout, "gcloud", "config", "get-value", "compute/region", "--quiet")
		if err != nil {
			return project, region, quota.GcloudWhy(stderr, err)
		}
		if region = quota.ConfigValue(stdout); region == "" {
			return project, region, quota.NoRegion
		}
	}
	return project, region, ""
}

// quotaCheck runs the check's one `gcloud compute regions describe` and hands the answer to
// pkg/quota (docs/design/cli.md, plan "Quota").
func quotaCheck(ctx context.Context, d deps, req quota.Request) quota.Check {
	stdout, stderr, err := d.Output(ctx, quota.Timeout, "gcloud", "compute", "regions",
		"describe", req.Region, "--project", req.Project, "--format=json", "--quiet")
	return req.FromGcloud(stdout, stderr, err)
}
