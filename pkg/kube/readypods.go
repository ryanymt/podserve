package kube

// readypods.go is what the operator's sleep and wake read besides Serving (P05 D5, D6): the pods that are
// answering requests, and a model's Deployment alone.

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ReadyPods are s's pods with a Ready condition that aren't being deleted, in s's order, whatever their pod
// template: the ones the gateway may be sending requests to.
func ReadyPods(s Serving) []unstructured.Unstructured {
	var out []unstructured.Unstructured
	for _, p := range s.Pods {
		if p.GetDeletionTimestamp() == nil && conditionStatus(p.Object, "Ready") == "True" {
			out = append(out, p)
		}
	}
	return out
}

// Deployment reads a model's Deployment and nothing else; nil and no error when there is none.
func (c *Client) Deployment(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	dep, err := c.deployments().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return dep, err
}
