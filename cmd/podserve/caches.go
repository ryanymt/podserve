package main

// caches.go is `podserve caches [-o text|json]` (v0.4, P06 AC7, D7): every ModelCache — what is
// cached for each model revision, including revisions no model uses any more — with the models that
// use each one (docs/design/cli.md, "podserve caches").

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// cacheRow is one ModelCache as `podserve caches` reports it. Weights and entries are as stored:
// weights null when absent, entries null when there are none. Models is an array, never null.
type cacheRow struct {
	Name     string                  `json:"name"`
	Repo     string                  `json:"repo"`
	Revision string                  `json:"revision"`
	Weights  *v1alpha1.CachedWeights `json:"weights"`
	Entries  []v1alpha1.CacheEntry   `json:"entries"`
	Models   []string                `json:"models"`
}

func cachesCmd(d deps) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "caches",
		Short: "List the model revisions cached on the cluster, and the models that use them",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			ctx := cmd.Context()
			kc, err := clusterClient(d, 0, nil)
			if err != nil {
				return err
			}
			items, err := kc.ListModelCaches(ctx)
			if err != nil {
				// A cluster whose init predates v0.4 doesn't serve the resource; that is not a
				// bug (docs/design/cli.md, caches' error table).
				if apierrors.IsNotFound(err) {
					return failf(exitNotFound, "this cluster has no ModelCache resource; run `podserve init` from v0.4 to install it")
				}
				return failf(exitUnexpected, "%s", err)
			}
			models, err := kc.List(ctx)
			if err != nil {
				return failf(exitUnexpected, "%s", err)
			}
			rows := cacheRows(items, models)
			if output == "json" {
				b, err := json.MarshalIndent(rows, "", "  ")
				if err != nil {
					return failf(exitUnexpected, "%s", err)
				}
				fmt.Fprintln(d.Stdout, string(b))
				return nil
			}
			printCachesText(d.Stdout, rows)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	return cmd
}

// cacheRows reads the ModelCaches for display: the models using each revision alongside, rows
// sorted by MODEL (spec.repo), then by the full revision (docs/design/cli.md, caches "Layout").
func cacheRows(items []v1alpha1.ModelCache, models []v1alpha1.ModelService) []cacheRow {
	rows := make([]cacheRow, 0, len(items))
	for i := range items {
		mc := &items[i]
		rows = append(rows, cacheRow{
			Name:     mc.Name,
			Repo:     mc.Spec.Repo,
			Revision: mc.Spec.Revision,
			Weights:  mc.Status.Weights,
			Entries:  mc.Status.Entries,
			Models:   modelsOfRevision(models, mc.Spec.Repo, mc.Spec.Revision),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Repo != rows[j].Repo {
			return rows[i].Repo < rows[j].Repo // MODEL is "hf://" + spec.repo, so repo sorts it
		}
		return rows[i].Revision < rows[j].Revision
	})
	return rows
}

// modelsOfRevision names the ModelServices whose source's repo is repo and whose
// status.resolvedRevision is sha, sorted; empty, never nil, so the JSON holds [] (docs/design/cli.md,
// caches "MODELS", "JSON").
func modelsOfRevision(models []v1alpha1.ModelService, repo, sha string) []string {
	out := []string{}
	for i := range models {
		ms := &models[i]
		if ms.Status.ResolvedRevision != sha {
			continue
		}
		if r, err := platform.RepoFromSource(ms.Spec.Model.Source); err != nil || r != repo {
			continue
		}
		out = append(out, ms.Name)
	}
	sort.Strings(out)
	return out
}

// printCachesText writes the table (as list's) or "No caches." when there is nothing to show.
// WEIGHTS leaves out the failure's code, unlike status (docs/design/cli.md, caches "WEIGHTS").
func printCachesText(out io.Writer, rows []cacheRow) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "No caches.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer tw.Flush()
	fmt.Fprintln(tw, "NAME\tMODEL\tREVISION\tWEIGHTS\tKEYS\tCOMPILED\tSNAPSHOTS\tMODELS")
	for _, r := range rows {
		weights := "-"
		if r.Weights != nil {
			weights = cacheStateValue(string(r.Weights.State), r.Weights.Bytes, "")
		}
		var compiled, snapshots int
		for _, e := range r.Entries {
			if e.CompileCache != nil && e.CompileCache.State == v1alpha1.CachePresent {
				compiled++
			}
			if e.Snapshot != nil && e.Snapshot.State == v1alpha1.CachePresent {
				snapshots++
			}
		}
		models := "-"
		if len(r.Models) > 0 {
			models = strings.Join(r.Models, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\n",
			orDash(r.Name), "hf://"+r.Repo, orDash(shortSHA(r.Revision)), weights,
			len(r.Entries), compiled, snapshots, models)
	}
}
