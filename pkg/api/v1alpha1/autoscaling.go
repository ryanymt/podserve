package v1alpha1

import "time"

// autoscaling.go is how many serving pods a ModelService asks for, read the same way by the renderer,
// the operator and the CLI (docs/design/modelservice.md "Autoscaling"; P05 D4, D15, D16). Every
// function takes a defaulted ModelService, but none panics on one that isn't.

// Bounds and default of spec.autoscaling.idleAfter.
const (
	MinIdleAfter     = 5 * time.Minute
	MaxIdleAfter     = 24 * time.Hour
	DefaultIdleAfter = "15m"
)

// Floor is the fewest pods of the newest template that make the model Ready, outside a sleep: max(1,
// spec.autoscaling.minReplicas), or spec.replicas for a model with a fixed count.
func Floor(ms *ModelService) int32 {
	a := ms.Spec.Autoscaling
	if a == nil {
		if ms.Spec.Replicas == nil {
			return 1
		}
		return *ms.Spec.Replicas
	}
	if a.MinReplicas == nil || *a.MinReplicas < 1 {
		return 1
	}
	return *a.MinReplicas
}

// Ceiling is the most pods the model can have: spec.autoscaling.maxReplicas, never below Floor, or
// spec.replicas for a model with a fixed count. The quota check counts its GPUs.
func Ceiling(ms *ModelService) int32 {
	floor := Floor(ms)
	if a := ms.Spec.Autoscaling; a != nil && a.MaxReplicas > floor {
		return a.MaxReplicas
	}
	return floor
}

// ScalesOut says whether the model needs an HPA: its ceiling is above its floor (D15).
func ScalesOut(ms *ModelService) bool { return ms.Spec.Autoscaling != nil && Ceiling(ms) > Floor(ms) }

// Sleeps says whether the model goes to zero pods when idle: spec.autoscaling.minReplicas is 0.
func Sleeps(ms *ModelService) bool {
	a := ms.Spec.Autoscaling
	return a != nil && a.MinReplicas != nil && *a.MinReplicas == 0
}

// WarmNode says whether a GPU node is kept ready while the model sleeps (docs/design/modelservice.md
// "Autoscaling", the warm node; P06 D6): it Sleeps and spec.autoscaling.warmNode is true. False for a
// fixed model, which has no spec.autoscaling, and for a model that doesn't sleep.
func WarmNode(ms *ModelService) bool {
	return Sleeps(ms) && ms.Spec.Autoscaling.WarmNode
}

// IdleAfter is the idle period of a model that Sleeps: spec.autoscaling.idleAfter, or
// DefaultIdleAfter when it is empty or doesn't parse. 0 for a model that doesn't sleep.
func IdleAfter(ms *ModelService) time.Duration {
	if !Sleeps(ms) {
		return 0
	}
	if d, err := time.ParseDuration(ms.Spec.Autoscaling.IdleAfter); err == nil && d > 0 {
		return d
	}
	d, _ := time.ParseDuration(DefaultIdleAfter)
	return d
}
