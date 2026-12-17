package kube

// kube.go holds the record calls (apply, status, get, list), the serving-object apply, and the
// helpers every method shares. The waits are in wait.go, the fetch Job in fetch.go, the install
// in install.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/platform"
)

// ApplyRecord server-side applies the ModelService (spec and metadata only) in the podserve
// namespace, reads it back, and returns the owner reference its children carry
// (controller: true, blockOwnerDeletion: true).
func (c *Client) ApplyRecord(ctx context.Context, ms *v1alpha1.ModelService) (metav1.OwnerReference, error) {
	u, err := toUnstructured(ms)
	if err != nil {
		return metav1.OwnerReference{}, err
	}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind(v1alpha1.Kind)
	if _, err := c.apply(ctx, ModelServices, platform.Namespace, u); err != nil {
		return metav1.OwnerReference{}, err
	}
	got, err := c.modelservices().Get(ctx, u.GetName(), metav1.GetOptions{})
	if err != nil {
		return metav1.OwnerReference{}, err
	}
	yes := true
	return metav1.OwnerReference{
		APIVersion:         v1alpha1.GroupVersion.String(),
		Kind:               v1alpha1.Kind,
		Name:               got.GetName(),
		UID:                got.GetUID(),
		Controller:         &yes,
		BlockOwnerDeletion: &yes,
	}, nil
}

// UpdateStatus writes status through the /status subresource.
func (c *Client) UpdateStatus(ctx context.Context, name string, status v1alpha1.ModelServiceStatus) error {
	u, err := c.modelservices().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	st, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil {
		return err
	}
	u.Object["status"] = st
	_, err = c.modelservices().UpdateStatus(ctx, u, metav1.UpdateOptions{})
	return err
}

// ApplyChildren server-side applies a model's children: the serving objects (Deployment, Service,
// PodMonitoring) and, from v0.2, its gateway objects (InferencePool, the picker's Deployment and
// Service, HealthCheckPolicy, GCPBackendPolicy, HTTPRoute). Any kind ResourceFor knows is accepted.
func (c *Client) ApplyChildren(ctx context.Context, objs ...*unstructured.Unstructured) error {
	for _, u := range objs {
		gvr, ok := ResourceFor(u.GetKind())
		if !ok {
			return fmt.Errorf("kube: podserve does not manage kind %q", u.GetKind())
		}
		if _, err := c.apply(ctx, gvr, platform.Namespace, u); err != nil {
			return err
		}
	}
	return nil
}

// DeleteOwned deletes objs in order, each only when its controlling owner is the ModelService with
// the UID owner (docs/design/operator.md, step 3; P04 D2). objs are references, such as
// render.ModelGatewayRefs: only the kind and the name are read, and the namespace is podserve. For
// each one it reads the object, then compares its controlling owner reference's UID (a read and a
// compare, never a delete precondition, which internal/fakekube ignores), then deletes it with
// background propagation, so a Deployment's pods go with it. An object that isn't there, at the read
// or at the delete, counts as done. So does one with another controlling owner, or with none: it is
// left alone. The first error ends the call, so nothing is deleted before what points at it; it reads
// "deleting <KIND> <NAME>: <the API's error>" and wraps that error. It never waits for an object to
// be gone. A kind ResourceFor doesn't know is the error ApplyChildren gives.
func (c *Client) DeleteOwned(ctx context.Context, owner types.UID, objs ...*unstructured.Unstructured) error {
	for _, u := range objs {
		gvr, ok := ResourceFor(u.GetKind())
		if !ok {
			return fmt.Errorf("kube: podserve does not manage kind %q", u.GetKind())
		}
		got, err := c.Dynamic.Resource(gvr).Namespace(platform.Namespace).Get(ctx, u.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("deleting %s %s: %w", u.GetKind(), u.GetName(), err)
		}
		if ref := metav1.GetControllerOf(got); ref == nil || ref.UID != owner {
			continue
		}
		err = c.Dynamic.Resource(gvr).Namespace(platform.Namespace).Delete(ctx, u.GetName(), deleteBackground())
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("deleting %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return nil
}

// PatchAnnotations sets annotations on the ModelService name with one JSON merge patch on
// metadata.annotations (v0.2, D14): never server-side apply, which would drop an annotation the next
// apply leaves out. Other annotations are kept.
func (c *Client) PatchAnnotations(ctx context.Context, name string, annotations map[string]string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return err
	}
	_, err = c.modelservices().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: platform.FieldManager})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	return err
}

// GatewayAddress is the first status address of the Gateway podserve/podserve-gateway, or "" when it
// has none yet, or doesn't exist (v0.2, D11, D12).
func (c *Client) GatewayAddress(ctx context.Context) (string, error) {
	gw, err := c.Dynamic.Resource(Gateways).Namespace(platform.Namespace).Get(ctx, platform.GatewayName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return AddressOf(gw), nil
}

// AddressOf is a Gateway's first status address, or "" when it has none yet. It reads only, so an
// informer's object serves as well as a get's.
func AddressOf(gw *unstructured.Unstructured) string {
	addrs, _, _ := unstructured.NestedSlice(gw.Object, "status", "addresses")
	for _, a := range addrs {
		if m, ok := a.(map[string]any); ok {
			if v := firstString(m, "value"); v != "" {
				return v
			}
		}
	}
	return ""
}

// Get returns one ModelService, or ErrNotFound.
func (c *Client) Get(ctx context.Context, name string) (*v1alpha1.ModelService, error) {
	u, err := c.modelservices().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
		}
		return nil, err
	}
	return AsModelService(u)
}

// List returns every ModelService in the podserve namespace, sorted by name.
func (c *Client) List(ctx context.Context) ([]v1alpha1.ModelService, error) {
	list, err := c.modelservices().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]v1alpha1.ModelService, 0, len(list.Items))
	for i := range list.Items {
		ms, err := AsModelService(&list.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *ms)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Serving reads one model's serving objects — the input to Diagnose: its Deployment (an empty
// Serving and no error when there is none yet), the ReplicaSets whose owner references name it, its
// pods (labelled podserve.dev/model=NAME), and the namespace's events. Events and ReplicaSets are
// filtered here and in Diagnose, not by field selector: the fake ignores it.
func (c *Client) Serving(ctx context.Context, name string) (Serving, error) {
	var s Serving
	dep, err := c.deployments().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return s, nil
		}
		return s, err
	}
	s.Deployment = dep
	rss, err := c.replicaSets().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	for i := range rss.Items {
		for _, ref := range rss.Items[i].GetOwnerReferences() {
			if ref.Kind == "Deployment" && ref.Name == name {
				s.ReplicaSets = append(s.ReplicaSets, rss.Items[i])
				break
			}
		}
	}
	pods, err := c.pods().List(ctx, metav1.ListOptions{LabelSelector: platform.ModelLabel + "=" + name})
	if err != nil {
		return s, err
	}
	for _, p := range pods.Items {
		if p.GetLabels()[platform.ModelLabel] == name {
			s.Pods = append(s.Pods, p)
		}
	}
	events, err := c.events().List(ctx, metav1.ListOptions{})
	if err != nil {
		return s, err
	}
	s.Events = events.Items
	return s, nil
}

// Stop scales a model's Deployment to zero with a JSON merge patch on spec.replicas (D-027), so
// Autopilot releases its GPU node while the ModelService and its Service stay. A merge patch,
// never server-side apply: a partial apply would drop the pod template. A missing Deployment is
// ErrNotFound.
func (c *Client) Stop(ctx context.Context, name string) error {
	patch := []byte(`{"spec":{"replicas":0}}`)
	_, err := c.deployments().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
		}
		return err
	}
	return nil
}

// Scale sets a model's Deployment to n pods through its scale subresource (P05 D15), with a JSON merge
// patch of {"spec":{"replicas":n}}: the same door the HPA uses, so neither it nor the next server-side
// apply, which carries no replicas for such a model, undoes it. A missing Deployment is ErrNotFound, as
// for Stop.
//
// Spine header (P05 T2); T6 implements it.
func (c *Client) Scale(ctx context.Context, name string, n int32) error {
	patch := []byte(fmt.Sprintf(`{"spec":{"replicas":%d}}`, n))
	_, err := c.deployments().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "scale")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%s/%s: %w", platform.Namespace, name, ErrNotFound)
		}
		return err
	}
	return nil
}

// Typed views of the podserve namespace's resources.
func (c *Client) modelservices() dynamic.ResourceInterface {
	return c.Dynamic.Resource(ModelServices).Namespace(platform.Namespace)
}

func (c *Client) deployments() dynamic.ResourceInterface {
	return c.Dynamic.Resource(Deployments).Namespace(platform.Namespace)
}

func (c *Client) replicaSets() dynamic.ResourceInterface {
	return c.Dynamic.Resource(ReplicaSets).Namespace(platform.Namespace)
}

func (c *Client) pods() dynamic.ResourceInterface {
	return c.Dynamic.Resource(Pods).Namespace(platform.Namespace)
}

func (c *Client) events() dynamic.ResourceInterface {
	return c.Dynamic.Resource(Events).Namespace(platform.Namespace)
}

func (c *Client) jobs() dynamic.ResourceInterface {
	return c.Dynamic.Resource(Jobs).Namespace(platform.Namespace)
}

func (c *Client) configMaps() dynamic.ResourceInterface {
	return c.Dynamic.Resource(ConfigMaps).Namespace(platform.Namespace)
}

// apply server-side applies u with podserve's field manager, forcing the take-over of fields
// another manager may hold.
func (c *Client) apply(ctx context.Context, gvr schema.GroupVersionResource, ns string,
	u *unstructured.Unstructured,
) (*unstructured.Unstructured, error) {
	return c.Dynamic.Resource(gvr).Namespace(ns).Apply(ctx, u.GetName(), u,
		metav1.ApplyOptions{FieldManager: platform.FieldManager, Force: true})
}

// toUnstructured converts a typed object for applying. The caller sets apiVersion and kind, and
// status is dropped: a write to the main resource cannot set it.
func toUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: m}
	delete(u.Object, "status")
	return u, nil
}

// AsModelService converts an object of the kind ModelService, such as an informer's.
func AsModelService(u *unstructured.Unstructured) (*v1alpha1.ModelService, error) {
	ms := &v1alpha1.ModelService{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, ms); err != nil {
		return nil, err
	}
	return ms, nil
}

// conditionStatus returns the status ("True"/"False") of the condition of that type in an object's
// status.conditions, or "" when there is none.
func conditionStatus(obj map[string]any, kind string) string {
	conditions, found, _ := unstructured.NestedSlice(obj, "status", "conditions")
	if !found {
		return ""
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := cond["type"].(string); t == kind {
			return firstString(cond, "status")
		}
	}
	return ""
}

// firstString reads obj[field] as a string, "" when it isn't one.
func firstString(obj map[string]any, field string) string {
	s, _ := obj[field].(string)
	return s
}

// realClock is the default Options.Clock.
type realClock struct{}

func (realClock) Now() time.Time        { return time.Now() }
func (realClock) Sleep(d time.Duration) { time.Sleep(d) }

// waitParams resolves Options' zero values: the clock to wait on, the poll interval and the
// timeout.
func (c *Client) waitParams() (clk Clock, poll, timeout time.Duration) {
	clk = c.Options.Clock
	if clk == nil {
		clk = realClock{}
	}
	poll = c.Options.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	timeout = c.Options.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return clk, poll, timeout
}

// progressReporter is Options.Progress made nil-safe and reported on change: a stage is reported
// each time it differs from the last one reported, so pods that fall back to an earlier stage (a
// pod replaced after its spot node was reclaimed) report it again. The zero value never reports.
type progressReporter struct {
	progress func(Stage)
	last     Stage
}

func newProgress(c *Client) *progressReporter {
	if c.Options.Progress == nil {
		return nil
	}
	return &progressReporter{progress: c.Options.Progress}
}

func (p *progressReporter) reach(stage Stage) {
	if p == nil || p.last == stage {
		return
	}
	p.last = stage
	p.progress(stage)
}
