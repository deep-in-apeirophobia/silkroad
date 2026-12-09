package kube

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Cluster for tests. Tests set HelmReleases,
// Deployments, PodsByService, EventList and Logs directly (under Mu when
// running concurrently) and read Secrets and the recorded calls.
type Fake struct {
	Mu            sync.Mutex
	HelmReleases  map[string]*HelmRelease
	Deployments   map[string]*Deployment
	PodsByService map[string][]Pod // keyed by the selector's "app" or first value
	EventList     []Event
	Logs          map[string]string // pod -> log text
	Secrets       map[string]map[string][]byte
	VolumeClaims  map[string]bool
	Restarts      []string
	LastLogOpts   LogOptions
	// Err, when set, is returned by every call.
	Err error
}

var _ Cluster = (*Fake)(nil)

func NewFake() *Fake {
	return &Fake{
		HelmReleases:  map[string]*HelmRelease{},
		Deployments:   map[string]*Deployment{},
		PodsByService: map[string][]Pod{},
		Logs:          map[string]string{},
		Secrets:       map[string]map[string][]byte{},
		VolumeClaims:  map[string]bool{},
	}
}

func (f *Fake) HelmRelease(ctx context.Context, name string) (*HelmRelease, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	return f.HelmReleases[name], nil
}

func (f *Fake) Deployment(ctx context.Context, name string) (*Deployment, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	return f.Deployments[name], nil
}

// Pods returns the pods stored under the selector's values, in key order
// (tests use a single-label selector such as app=<service>).
func (f *Fake) Pods(ctx context.Context, selector map[string]string) ([]Pod, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	keys := make([]string, 0, len(selector))
	for k := range selector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var vals []string
	for _, k := range keys {
		vals = append(vals, selector[k])
	}
	return append([]Pod(nil), f.PodsByService[strings.Join(vals, ",")]...), nil
}

func (f *Fake) Events(ctx context.Context) ([]Event, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	return append([]Event(nil), f.EventList...), nil
}

func (f *Fake) PodLogs(ctx context.Context, pod string, opts LogOptions) (io.ReadCloser, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	f.LastLogOpts = opts
	l, ok := f.Logs[pod]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(strings.NewReader(l)), nil
}

func (f *Fake) RestartDeployment(ctx context.Context, name string, at time.Time) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.Deployments[name] == nil {
		return ErrNotFound
	}
	f.Restarts = append(f.Restarts, name)
	return nil
}

func (f *Fake) SecretKeys(ctx context.Context, service string) ([]string, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	var keys []string
	for k := range f.Secrets[service] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

func (f *Fake) SetSecretKey(ctx context.Context, service, key string, value []byte) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.Secrets[service] == nil {
		f.Secrets[service] = map[string][]byte{}
	}
	f.Secrets[service][key] = append([]byte(nil), value...)
	return nil
}

func (f *Fake) DeleteSecretKey(ctx context.Context, service, key string) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if _, ok := f.Secrets[service][key]; !ok {
		return ErrNotFound
	}
	delete(f.Secrets[service], key)
	return nil
}

func (f *Fake) DeleteSecret(ctx context.Context, service string) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	delete(f.Secrets, service)
	return nil
}

func (f *Fake) DeleteVolumeClaim(ctx context.Context, service string) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	delete(f.VolumeClaims, service)
	return nil
}

// Secret returns a copy of one secret value; for tests.
func (f *Fake) Secret(service, key string) ([]byte, bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	v, ok := f.Secrets[service][key]
	return append([]byte(nil), v...), ok
}
