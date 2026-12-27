package main

// list.go is `podserve list`, and the two single-name commands that only need the record:
// `podserve delete` and `podserve port-forward` (docs/design/cli.md).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// ---- list -----------------------------------------------------------------------------------------

// listRow is one model, or one adapter (v0.6), as `podserve list -o json` reports it. The two
// counts are v0.3's; stage is kept off the document, for the REPLICAS column's rule.
type listRow struct {
	Name          string `json:"name"`
	Source        string `json:"source"`
	Kind          string `json:"kind"`
	Quantization  string `json:"quantization"`
	ToolParser    string `json:"toolCallParser"`
	Revision      string `json:"revision"`
	Base          string `json:"base"`
	GPUType       string `json:"gpuType"`
	GPUCount      int32  `json:"gpuCount"`
	Replicas      int32  `json:"replicas"`
	ReadyReplicas int32  `json:"readyReplicas"`
	Phase         string `json:"phase"`
	Endpoint      string `json:"endpoint"`

	stage v1alpha1.Stage // status.stage
	lora  bool           // an adapter's row
}

func listCmd(d deps) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the deployed models",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			kc, err := clusterClient(d, 0, nil)
			if err != nil {
				return err
			}
			items, err := kc.List(cmd.Context())
			if err != nil {
				return failf(exitUnexpected, "%s", err)
			}
			adapters, err := kc.ListAdapters(cmd.Context())
			if err != nil {
				return failf(exitUnexpected, "%s", err)
			}
			// A base's address is its adapters' too (v0.6): it is what they are reached at.
			endpoints := make(map[string]string, len(items))
			rows := make([]listRow, 0, len(items)+len(adapters))
			for i := range items {
				rows = append(rows, rowOf(&items[i]))
				endpoints[items[i].Name] = items[i].Status.Endpoint
			}
			for i := range adapters {
				rows = append(rows, adapterRowOf(&adapters[i], endpoints))
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
			if output == "json" {
				b, err := json.MarshalIndent(rows, "", "  ")
				if err != nil {
					return failf(exitUnexpected, "%s", err)
				}
				fmt.Fprintln(d.Stdout, string(b))
				return nil
			}
			printListText(d.Stdout, rows)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	return cmd
}

// rowOf reads one record for display. REVISION is the resolved revision's first 12 characters, GPU
// the status profile's count and type, REPLICAS the status's counts (docs/design/cli.md).
func rowOf(ms *v1alpha1.ModelService) listRow {
	row := listRow{
		Name:          ms.Name,
		Source:        ms.Spec.Model.Source,
		Revision:      shortSHA(ms.Status.ResolvedRevision),
		Replicas:      ms.Status.Replicas,
		ReadyReplicas: ms.Status.ReadyReplicas,
		Phase:         string(ms.Status.Phase),
		Endpoint:      ms.Status.Endpoint,
		stage:         ms.Status.Stage,
	}
	if p := ms.Status.Profile; p != nil {
		row.GPUType = p.GPUType
		row.GPUCount = p.GPUCount
		row.Kind = profileKind(p)
		row.Quantization = p.Quantization
		row.ToolParser = p.ToolCallParser
	}
	return row
}

// profileKind is a status profile's kind: text for one without a kind, which v0.4 wrote (v0.5).
func profileKind(p *v1alpha1.ProfileStatus) string {
	if p.Kind == "" {
		return "text"
	}
	return p.Kind
}

// adapterRowOf reads one Adapter for display (v0.6): KIND lora, GPU "on <BASE>", REPLICAS always -,
// and ENDPOINT the base's while the adapter is Ready or Idle.
func adapterRowOf(a *v1alpha1.Adapter, endpoints map[string]string) listRow {
	row := listRow{
		Name:     a.Name,
		Source:   a.Spec.Source,
		Kind:     "lora",
		Base:     a.Spec.Base,
		Revision: shortSHA(a.Status.ResolvedRevision),
		Phase:    string(a.Status.Phase),
		lora:     true,
	}
	if a.Status.Phase == v1alpha1.AdapterReady || a.Status.Phase == v1alpha1.AdapterIdle {
		row.Endpoint = endpoints[a.Spec.Base]
	}
	return row
}

// printListText writes the table (tabwriter, columns as wide as their longest cell plus two spaces)
// or "No models deployed." when there is nothing to show. A missing value prints -.
func printListText(out io.Writer, rows []listRow) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "No models deployed.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer tw.Flush()
	fmt.Fprintln(tw, "NAME\tMODEL\tKIND\tREVISION\tGPU\tREPLICAS\tPHASE\tENDPOINT")
	for _, r := range rows {
		gpu := "-"
		switch {
		case r.lora:
			gpu = "on " + r.Base
		case r.GPUType != "":
			gpu = fmt.Sprintf("%dx %s", r.GPUCount, r.GPUType)
		}
		replicas := "-"
		if countsShown(r.stage) {
			replicas = fmt.Sprintf("%d/%d", r.ReadyReplicas, r.Replicas)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			orDash(r.Name), orDash(r.Source), orDash(r.Kind), orDash(r.Revision), gpu, replicas, orDash(r.Phase), orDash(r.Endpoint))
	}
}

// countsShown says whether a model's replica counts print, in `list`'s REPLICAS column and
// `status`'s Replicas line alike: they are "-" while the status has no stage, or while it is fetch
// — there is no Deployment yet (v0.3; docs/design/cli.md, list "REPLICAS").
func countsShown(stage v1alpha1.Stage) bool {
	return stage != "" && stage != v1alpha1.StageFetch
}

// orDash is s, or "-" when s is empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ---- delete ---------------------------------------------------------------------------------------

func deleteCmd(d deps) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a model and wait until its pods are gone",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			kc, err := clusterClient(d, timeout, nil)
			if err != nil {
				return err
			}
			// NAME is looked up as a ModelService first, then as an Adapter (v0.6): an adapter is
			// deleted at once, and the operator takes it off the base's pods.
			if _, err := kc.Get(cmd.Context(), name); err != nil {
				if !errors.Is(err, kube.ErrNotFound) {
					return failf(exitUnexpected, "%s", err)
				}
				return deleteAdapter(cmd.Context(), kc, d, name)
			}
			// A model's adapters are left behind (v0.6): name the ones waiting for it, after the
			// delete's own line.
			waiting, err := adaptersWaitingFor(cmd.Context(), kc, name)
			if err != nil {
				return failf(exitUnexpected, "%s", err)
			}
			start := d.Now()
			if err := kc.Delete(cmd.Context(), name); err != nil {
				if errors.Is(err, kube.ErrNotFound) {
					return failf(exitNotFound, "no model named %s", name)
				}
				var te *kube.TimeoutError
				if errors.As(err, &te) {
					return failf(exitTimeout, "%s's pods still running after %s", name, te.After)
				}
				return failf(exitUnexpected, "%s", err)
			}
			el := d.Now().Sub(start)
			fmt.Fprintf(d.Stdout, "Deleted %s (pods gone after %d:%02d)\n", name, int(el.Minutes()), int(el.Seconds())%60)
			if len(waiting) > 0 {
				fmt.Fprintf(d.Stdout, "note: %d adapter(s) wait for a model named %s: %s; remove them with podserve delete\n",
					len(waiting), name, strings.Join(waiting, ", "))
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long to wait for the pods to be gone")
	return cmd
}

// deleteAdapter deletes one Adapter (v0.6), which waits for nothing: the operator unloads it from
// its base's pods once the open answers end. When the base is already gone (v0.6.1), it prints
// `Deleted <NAME>` alone; on any other error reading the base it keeps the longer line. Its files
// stay in the bucket.
func deleteAdapter(ctx context.Context, kc *kube.Client, d deps, name string) error {
	a, err := kc.GetAdapter(ctx, name)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return failf(exitNotFound, "no model named %s", name)
		}
		return failf(exitUnexpected, "%s", err)
	}
	if err := kc.DeleteAdapter(ctx, name); err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	if _, err := kc.Get(ctx, a.Spec.Base); errors.Is(err, kube.ErrNotFound) {
		fmt.Fprintf(d.Stdout, "Deleted %s\n", name)
		return nil
	}
	fmt.Fprintf(d.Stdout, "Deleted %s; %s unloads it once its open answers end, within about 5 minutes\n", name, a.Spec.Base)
	return nil
}

// adaptersWaitingFor are the names of the Adapters whose spec.base is name, sorted (v0.6). A
// cluster whose init predates v0.6 has none, and ListAdapters is quiet about it.
func adaptersWaitingFor(ctx context.Context, kc *kube.Client, name string) ([]string, error) {
	items, err := kc.ListAdapters(ctx)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for i := range items {
		if items[i].Spec.Base == name {
			names = append(names, items[i].Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// notFoundOrFail maps a lookup miss to `no model named <NAME>`, exit 4 (docs/design/cli.md).
func notFoundOrFail(name string, err error) error {
	if errors.Is(err, kube.ErrNotFound) {
		return failf(exitNotFound, "no model named %s", name)
	}
	return failf(exitUnexpected, "%s", err)
}
