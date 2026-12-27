package main

// init.go is `podserve init --config FILE`: read the Terraform outputs, build the fetch and operator
// images with Cloud Build (unless --fetch-image / --operator-image), and install the platform, the
// operator and the gateway on the cluster (docs/design/cli.md).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/config/crd"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// initOutputs are the Terraform outputs `podserve init --config` needs, in docs/design/platform.md's
// order: the first missing one names itself in the error. The last eight are v0.4's (P06 D11, K35),
// each a string, so a v0.3 platform takes v0.4's `terraform apply` first.
var initOutputs = []string{
	"project_id", "region", "model_bucket", "dockerhub_mirror",
	"images_repo", "hf_token_secret", "build_service_account", "cluster_name",
	"cache_bucket", "compile_cache", "streamer_concurrency", "cuda_graph_sizes", "read_ahead", "operator_zone",
	"snapshot_bucket", "pod_snapshots",
}

func initCmd(d deps) *cobra.Command {
	var (
		config        string
		fetchImage    string
		operatorImage string
	)
	cmd := &cobra.Command{
		Use:   "init --config FILE",
		Short: "Install the podserve platform on the cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInit(cmd.Context(), d, config, fetchImage, operatorImage)
		},
	}
	cmd.Flags().StringVar(&config, "config", "", "path of the `FILE` that terraform output -json wrote")
	_ = cmd.MarkFlagRequired("config")
	cmd.Flags().StringVar(&fetchImage, "fetch-image", "", "use this fetch image instead of building one")
	cmd.Flags().StringVar(&operatorImage, "operator-image", "", "use this operator image instead of building one")
	return cmd
}

// runInit installs the platform, the operator and the gateway (docs/design/cli.md, init).
func runInit(ctx context.Context, d deps, configFile, fetchImageFlag, operatorImageFlag string) error {
	b, err := os.ReadFile(configFile)
	if err != nil {
		return failf(exitUsage, "%s", err)
	}
	out, err := readTerraformOutputs(configFile, b)
	if err != nil {
		return err
	}
	get := func(name string) string { return out[name].Value }

	// The ConfigMap's data, each value as the ConfigMap reads it: the platform's keys from the outputs
	// and v0.4's levers as Terraform wrote them (P06 D11). FromData's rules are the ConfigMap's, so a
	// lever that doesn't parse is refused here, naming the ConfigMap key, before anything is built or
	// applied (docs/design/cli.md, init). The two images aren't built yet, so their keys hold the
	// given image or a stand-in; only the levers' rules — and the other outputs' — can fail on this.
	// Terraform validates the same rules, so only an edited outputs file gets this far.
	data := map[string]string{
		platform.KeyProject:             get("project_id"),
		platform.KeyRegion:              get("region"),
		platform.KeyBucket:              get("model_bucket"),
		platform.KeyVLLMImage:           platform.VLLMImageRef(get("dockerhub_mirror")),
		platform.KeyFetchImage:          pendingImage(fetchImageFlag),
		platform.KeyHFSecret:            get("hf_token_secret"),
		platform.KeyOperatorImage:       pendingImage(operatorImageFlag),
		platform.KeyCacheBucket:         get("cache_bucket"),
		platform.KeyCompileCache:        get("compile_cache"),
		platform.KeyStreamerConcurrency: get("streamer_concurrency"),
		platform.KeyCUDAGraphSizes:      get("cuda_graph_sizes"),
		platform.KeyReadAhead:           get("read_ahead"),
		platform.KeyOperatorZone:        get("operator_zone"),
		platform.KeySnapshotBucket:      get("snapshot_bucket"),
		platform.KeyPodSnapshots:        get("pod_snapshots"),
	}
	plat, err := platform.FromData(data)
	if err != nil {
		var bad *platform.DataError
		if !errors.As(err, &bad) {
			return failf(exitUnexpected, "%s", err)
		}
		return failf(exitUsage, "%s: %s is %q, want %s", configFile, bad.Key, bad.Value, bad.Want)
	}

	// Both image directories are checked before either build runs, the fetch image's first
	// (docs/design/cli.md).
	if fetchImageFlag == "" {
		if _, err := os.Stat(filepath.Join("images", "fetch", "Dockerfile")); err != nil {
			return failf(exitUsage, "images/fetch not found; run init from the podserve repository root or pass --fetch-image")
		}
	}
	if operatorImageFlag == "" {
		if _, err := os.Stat(filepath.Join("images", "operator", "Dockerfile")); err != nil {
			return failf(exitUsage, "images/operator not found; run init from the podserve repository root or pass --operator-image")
		}
	}

	// The CLI's version is checked against the checkout's release before either build (docs/design/
	// cli.md, "Checks the checkout's version first"). With both images given nothing is built, so
	// any checkout will do.
	if fetchImageFlag == "" || operatorImageFlag == "" {
		if err := checkVersion(d); err != nil {
			return err
		}
	}

	fetchImage := fetchImageFlag
	if fetchImage != "" {
		fmt.Fprintf(d.Stdout, "Fetch image: %s (given)\n", fetchImage)
	} else {
		ref, err := buildFetchImage(ctx, d, get, d.Version)
		if err != nil {
			return err
		}
		fetchImage = ref
		fmt.Fprintf(d.Stdout, "Fetch image: %s\n", fetchImage)
	}

	operatorImage := operatorImageFlag
	if operatorImage != "" {
		fmt.Fprintf(d.Stdout, "Operator image: %s (given)\n", operatorImage)
	} else {
		ref, err := buildOperatorImage(ctx, d, get, d.Version)
		if err != nil {
			return err
		}
		operatorImage = ref
		fmt.Fprintf(d.Stdout, "Operator image: %s\n", operatorImage)
	}

	kc, err := clusterClient(d, 0, nil)
	if err != nil {
		return err
	}
	// Both images are known now: into the Platform the parse gave back, so the ConfigMap is written
	// from the real references and the two stand-ins never leave init.
	plat.FetchImage = fetchImage
	plat.OperatorImage = operatorImage
	objs, err := render.Install(operatorImage, operator.Rules, plat.OperatorZone)
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	// The snapshot bucket's storage config, cluster-scoped (docs/design/platform.md, "init and the
	// snapshot bucket"; P06 K35): GKE saves every model's Pod snapshots through it.
	if plat.SnapshotBucket != "" {
		objs = append(objs, render.SnapshotStorageConfig(plat.SnapshotBucket))
	}
	if err := kc.Install(ctx, crd.All(), plat.Data(), objs...); err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(d.Stdout, "Installed CRD modelservices.podserve.dev")
	fmt.Fprintln(d.Stdout, "Installed CRD modelcaches.podserve.dev")
	fmt.Fprintln(d.Stdout, "Installed CRD adapters.podserve.dev")
	fmt.Fprintf(d.Stdout, "Created namespace %s and service accounts %s, %s\n",
		platform.Namespace, platform.FetchSA, platform.ModelSA)
	fmt.Fprintf(d.Stdout, "Saved platform settings to %s/%s\n", platform.Namespace, platform.ConfigMapName)
	fmt.Fprintf(d.Stdout, "Installed the operator (%s/%s)\n", platform.Namespace, platform.OperatorName)
	fmt.Fprintf(d.Stdout, "Installed the gateway (%s/%s); GKE gives it an address in about 10 minutes\n",
		platform.Namespace, platform.GatewayName)

	// Wait for the operator's Deployment to run a Ready pod (docs/design/cli.md, "Waits for the
	// operator"): on a new Autopilot cluster the pod waits about 90 s for the cluster's first node,
	// and deploy, run right after init, gives up after its 60 s. The first read is at once, then
	// one every 5 s, for at most 10 minutes.
	start := d.Now()
	ready, err := kc.OperatorReady(ctx)
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	if !ready {
		fmt.Fprintln(d.Stdout, "Waiting for the operator to start (on a new cluster, Autopilot adds a node first: about 2 minutes)...")
	}
	for !ready {
		if d.Now().Sub(start) >= 10*time.Minute {
			return failf(exitNoOperator,
				"the operator isn't running after 10m0s; check it with: kubectl -n podserve get deploy podserve-operator")
		}
		d.Sleep(5 * time.Second)
		if ready, err = kc.OperatorReady(ctx); err != nil {
			return failf(exitUnexpected, "%s", err)
		}
	}
	fmt.Fprintln(d.Stdout, "podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B")
	return nil
}

// plainRelease is a version that is only vX.Y.Z: a pseudo-version, a pre-release or one with
// "+dirty" is a development build (docs/design/cli.md, "Checks the checkout's version first").
var plainRelease = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// checkVersion compares the CLI's version with the release at the top of this checkout's
// CHANGELOG.md: init builds both images from the current directory and tags them with the CLI's
// version, so a v0.2.1 checkout under a v0.3.0 CLI would install v0.2.1's operator under a v0.3.0
// tag. `dev` says nothing. A development build warns when the checkout has a release, and a plain
// release refuses another one; with no release at the top of CHANGELOG.md (or no CHANGELOG.md at
// all), either says it can't check.
func checkVersion(d deps) error {
	if d.Version == "dev" {
		return nil
	}
	release, ok := checkoutRelease()
	if !ok {
		fmt.Fprintf(d.Stdout, "note: no release in CHANGELOG.md here, so init can't check that this checkout is %s\n", d.Version)
		return nil
	}
	if !plainRelease.MatchString(d.Version) {
		fmt.Fprintf(d.Stdout, "warning: this CLI is a development build (%s); the images are built from this checkout (%s)\n", d.Version, release)
		return nil
	}
	if release != d.Version {
		return failf(exitUsage, "this CLI is %s, but this checkout is %s (CHANGELOG.md); run init from a checkout of %s, or pass both --fetch-image and --operator-image", d.Version, release, d.Version)
	}
	return nil
}

// checkoutRelease is the release at the top of the checkout's CHANGELOG.md, read from the current
// directory like images/fetch/Dockerfile: the second word of the first line that starts with "## ",
// when that word is a plain release. The first heading decides: if it says anything else
// ("## Unreleased"), the checkout has no release, and nothing further down is looked at. A
// CHANGELOG.md that can't be read means no release either.
func checkoutRelease() (string, bool) {
	b, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		words := strings.Fields(line)
		if len(words) > 1 && plainRelease.MatchString(words[1]) {
			return words[1], true
		}
		return "", false
	}
	return "", false
}

// pendingImage is an image reference before its build has run: the value of --fetch-image or
// --operator-image when it was given, and a stand-in otherwise. platform.FromData requires every
// key, images included, and the levers are checked before the builds (docs/design/cli.md, init), so
// the not-yet-built ones hold this until the real references replace them.
func pendingImage(flag string) string {
	if flag != "" {
		return flag
	}
	return "pending"
}

// terraformOutput is one entry of `terraform output -json`.
type terraformOutput struct {
	Value string `json:"value"`
}

// readTerraformOutputs parses the file and checks every required output, in order (docs/design/cli.md).
func readTerraformOutputs(configFile string, b []byte) (map[string]terraformOutput, error) {
	var out map[string]terraformOutput
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, failf(exitUsage, "%s: %s", configFile, err)
	}
	for _, name := range initOutputs {
		if _, ok := out[name]; !ok {
			return nil, failf(exitUsage, "%s has no output %q", configFile, name)
		}
	}
	return out, nil
}

// buildFetchImage runs the two gcloud commands of docs/design/cli.md, returning
// <IMAGES_REPO>/fetch@<DIGEST>. The repository root is checked in runInit, before either build.
func buildFetchImage(ctx context.Context, d deps, get func(string) string, version string) (string, error) {
	fmt.Fprintln(d.Stdout, "Building the fetch image with Cloud Build...")
	tag := fmt.Sprintf("%s/fetch:%s", get("images_repo"), imageTag(version))
	if err := d.Exec(ctx, d.Stderr, d.Stderr, "gcloud", "builds", "submit", "images/fetch",
		"--project", get("project_id"),
		"--region", get("region"),
		"--tag", tag,
		"--service-account", "projects/"+get("project_id")+"/serviceAccounts/"+get("build_service_account"),
		"--gcs-source-staging-dir", "gs://"+get("model_bucket")+"/_build/source",
		"--gcs-log-dir", "gs://"+get("model_bucket")+"/_build/logs",
	); err != nil {
		return "", failf(exitUnexpected, "%s", err)
	}
	var digest strings.Builder
	if err := d.Exec(ctx, &digest, d.Stderr, "gcloud", "artifacts", "docker", "images", "describe", tag,
		"--project", get("project_id"),
		"--format", "value(image_summary.digest)",
	); err != nil {
		return "", failf(exitUnexpected, "%s", err)
	}
	ref := strings.TrimSpace(digest.String())
	if ref == "" {
		return "", failf(exitUnexpected, "gcloud reported no digest for %s", tag)
	}
	return fmt.Sprintf("%s/fetch@%s", get("images_repo"), ref), nil
}

// buildOperatorImage runs the two gcloud commands of docs/design/cli.md, returning
// <IMAGES_REPO>/operator@<DIGEST>, the image saved as the platform ConfigMap's operatorImage.
// The repository root is checked in runInit, before either build.
func buildOperatorImage(ctx context.Context, d deps, get func(string) string, version string) (string, error) {
	fmt.Fprintln(d.Stdout, "Building the operator image with Cloud Build...")
	tag := fmt.Sprintf("%s/operator:%s", get("images_repo"), imageTag(version))
	if err := d.Exec(ctx, d.Stderr, d.Stderr, "gcloud", "builds", "submit", ".",
		"--project", get("project_id"),
		"--region", get("region"),
		"--config", "images/operator/cloudbuild.yaml",
		"--substitutions", "_IMAGE="+tag+",_VERSION="+version,
		"--service-account", "projects/"+get("project_id")+"/serviceAccounts/"+get("build_service_account"),
		"--gcs-source-staging-dir", "gs://"+get("model_bucket")+"/_build/source",
		"--gcs-log-dir", "gs://"+get("model_bucket")+"/_build/logs",
	); err != nil {
		return "", failf(exitUnexpected, "%s", err)
	}
	var digest strings.Builder
	if err := d.Exec(ctx, &digest, d.Stderr, "gcloud", "artifacts", "docker", "images", "describe", tag,
		"--project", get("project_id"),
		"--format", "value(image_summary.digest)",
	); err != nil {
		return "", failf(exitUnexpected, "%s", err)
	}
	ref := strings.TrimSpace(digest.String())
	if ref == "" {
		return "", failf(exitUnexpected, "gcloud reported no digest for %s", tag)
	}
	return fmt.Sprintf("%s/operator@%s", get("images_repo"), ref), nil
}

// imageTag turns a version into a Docker tag (D-030). Tags allow only [A-Za-z0-9_.-], and Go adds
// "+dirty" to the version of a build from a modified tree.
func imageTag(version string) string {
	return strings.ReplaceAll(version, "+", "-")
}
