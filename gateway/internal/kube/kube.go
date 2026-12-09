// Package kube is the gateway's narrow view of the Kubernetes API in the
// services namespace (docs/deploy-api.md, "What the gateway may do in the
// cluster"): read HelmReleases, Deployments, Pods, Pod logs and Events;
// manage the Secrets named svc-<service>; restart a Deployment; delete a
// service's volume claim. It is a small REST client rather than client-go,
// which keeps the binary small and the permissions obvious.
package kube

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound is returned when the object does not exist.
var ErrNotFound = errors.New("not found")

// Cluster is what the gateway needs from Kubernetes. Every method acts in
// namespace services. Methods taking a service name address only that
// service's objects; secret methods address only Secret svc-<service>.
type Cluster interface {
	HelmRelease(ctx context.Context, name string) (*HelmRelease, error) // nil, nil if absent
	Deployment(ctx context.Context, name string) (*Deployment, error)   // nil, nil if absent
	Pods(ctx context.Context, selector map[string]string) ([]Pod, error)
	Events(ctx context.Context) ([]Event, error)
	PodLogs(ctx context.Context, pod string, opts LogOptions) (io.ReadCloser, error)
	// RestartDeployment rolls the Deployment's pods, as `kubectl rollout
	// restart` does. ErrNotFound if there is no such Deployment.
	RestartDeployment(ctx context.Context, name string, at time.Time) error

	// SecretKeys lists the keys of Secret svc-<service>; none if absent.
	SecretKeys(ctx context.Context, service string) ([]string, error)
	// SetSecretKey creates the Secret if needed and sets one key.
	SetSecretKey(ctx context.Context, service, key string, value []byte) error
	// DeleteSecretKey removes one key; ErrNotFound if it is not set.
	DeleteSecretKey(ctx context.Context, service, key string) error
	// DeleteSecret removes Secret svc-<service>; no error if absent.
	DeleteSecret(ctx context.Context, service string) error
	// DeleteVolumeClaim removes the service's PVC; no error if absent.
	DeleteVolumeClaim(ctx context.Context, service string) error
}

// Condition is a status condition of any object.
type Condition struct {
	Type               string
	Status             string // True, False, Unknown
	Reason             string
	Message            string
	LastTransitionTime time.Time
}

// FindCondition returns the condition of type t, or nil.
func FindCondition(cs []Condition, t string) *Condition {
	for i := range cs {
		if cs[i].Type == t {
			return &cs[i]
		}
	}
	return nil
}

// HelmRelease is the part of a Flux HelmRelease the gateway reads.
type HelmRelease struct {
	Generation         int64
	ObservedGeneration int64
	// Values is spec.values as JSON.
	Values     []byte
	Conditions []Condition
}

// Deployment is the part of an apps/v1 Deployment the gateway reads.
type Deployment struct {
	Generation         int64
	ObservedGeneration int64
	Replicas           int32 // spec.replicas (1 if unset)
	Selector           map[string]string
	UpdatedReplicas    int32
	ReadyReplicas      int32
	AvailableReplicas  int32
	Conditions         []Condition
}

// Pod is the part of a Pod the gateway reads.
type Pod struct {
	Name       string
	Created    time.Time
	Deleting   bool
	Phase      string
	Images     []string // spec.containers[].image
	Containers []ContainerStatus
	Conditions []Condition
}

// ContainerStatus is one container's status.
type ContainerStatus struct {
	Name           string
	Image          string
	Ready          bool
	RestartCount   int32
	Waiting        *State // state.waiting
	Terminated     *State // state.terminated
	LastTerminated *State // lastState.terminated
}

// State is a waiting or terminated container state.
type State struct {
	Reason   string
	Message  string
	ExitCode int32
}

// Event is a core/v1 Event.
type Event struct {
	Type    string // Normal, Warning
	Reason  string
	Message string
	Kind    string // involvedObject.kind
	Name    string // involvedObject.name
	Count   int32
	Last    time.Time
}

// LogOptions select a pod's log.
type LogOptions struct {
	Container    string
	TailLines    int
	SinceSeconds int64
	Previous     bool
	LimitBytes   int64
}
