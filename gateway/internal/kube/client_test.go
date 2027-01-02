package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is a tiny Kubernetes API server: fixed objects for reads and a
// real store for Secrets.
type fakeAPI struct {
	mu       sync.Mutex
	secrets  map[string]map[string]string // name -> key -> base64
	requests []string
	bodies   []string
	auth     []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	f.bodies = append(f.bodies, string(body))
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	const ns = "/namespaces/services/"
	p := r.URL.Path
	notFound := func() {
		w.WriteHeader(404)
		w.Write([]byte(`{"kind":"Status","message":"not found","code":404}`))
	}
	switch {
	case p == "/apis/helm.toolkit.fluxcd.io/v2"+ns+"helmreleases/thing":
		w.Write([]byte(`{"metadata":{"name":"thing","generation":4},"spec":{"values":{"name":"thing","port":8080}},
			"status":{"observedGeneration":4,"conditions":[{"type":"Ready","status":"True","reason":"UpgradeSucceeded","message":"ok"}]}}`))
	case p == "/apis/apps/v1"+ns+"deployments/thing" && r.Method == "GET":
		w.Write([]byte(`{"metadata":{"name":"thing","generation":2},"spec":{"replicas":1,"selector":{"matchLabels":{"app.kubernetes.io/instance":"thing"}}},
			"status":{"observedGeneration":2,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1,
			"conditions":[{"type":"Available","status":"True"}]}}`))
	case p == "/apis/apps/v1"+ns+"deployments/thing" && r.Method == "PATCH":
		w.Write([]byte(`{}`))
	case p == "/api/v1"+ns+"pods" && r.Method == "GET":
		w.Write([]byte(`{"items":[{"metadata":{"name":"thing-abc-1","creationTimestamp":"2026-12-01T00:00:00Z"},
			"spec":{"containers":[{"image":"ghcr.io/o/thing:v1"}]},
			"status":{"phase":"Running","containerStatuses":[{"name":"app","image":"ghcr.io/o/thing:v1","restartCount":3,
			"state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off"}},
			"lastState":{"terminated":{"reason":"Error","exitCode":1}}}]}}]}`))
	case p == "/api/v1"+ns+"events":
		w.Write([]byte(`{"items":[{"type":"Warning","reason":"BackOff","message":"m","count":2,
			"involvedObject":{"kind":"Pod","name":"thing-abc-1"},"lastTimestamp":"2026-12-01T00:01:00Z"},
			{"type":"Normal","reason":"X","involvedObject":{"kind":"Pod","name":"p"},"eventTime":"2026-12-01T00:02:00.000000Z"}]}`))
	case p == "/api/v1"+ns+"pods/thing-abc-1/log":
		w.Write([]byte("line1\nline2\n"))
	case strings.HasPrefix(p, "/api/v1"+ns+"secrets"):
		name := strings.TrimPrefix(strings.TrimPrefix(p, "/api/v1"+ns+"secrets"), "/")
		switch r.Method {
		case "GET":
			d, ok := f.secrets[name]
			if !ok {
				notFound()
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": d})
		case "PATCH":
			d, ok := f.secrets[name]
			if !ok {
				notFound()
				return
			}
			var patch struct {
				Data map[string]*string `json:"data"`
			}
			json.Unmarshal(body, &patch)
			for k, v := range patch.Data {
				if v == nil {
					delete(d, k)
				} else {
					d[k] = *v
				}
			}
			w.Write([]byte(`{}`))
		case "POST":
			var obj struct {
				Metadata struct{ Name, Namespace string }
				Data     map[string]string
			}
			json.Unmarshal(body, &obj)
			if _, ok := f.secrets[obj.Metadata.Name]; ok {
				w.WriteHeader(409)
				w.Write([]byte(`{"message":"already exists"}`))
				return
			}
			f.secrets[obj.Metadata.Name] = obj.Data
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
		case "DELETE":
			if _, ok := f.secrets[name]; !ok {
				notFound()
				return
			}
			delete(f.secrets, name)
			w.Write([]byte(`{}`))
		}
	case p == "/api/v1"+ns+"persistentvolumeclaims/thing-data":
		w.Write([]byte(`{}`))
	default:
		notFound()
	}
}

func newClient(t *testing.T) (*Client, *fakeAPI) {
	api := &fakeAPI{secrets: map[string]map[string]string{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tok, []byte("gateway-token\n"), 0o600)
	return &Client{APIServer: srv.URL, TokenFile: tok, HTTP: srv.Client()}, api
}

func TestClientReads(t *testing.T) {
	c, api := newClient(t)
	ctx := context.Background()
	hr, err := c.HelmRelease(ctx, "thing")
	if err != nil || hr.Generation != 4 || hr.ObservedGeneration != 4 || FindCondition(hr.Conditions, "Ready").Status != "True" ||
		!strings.Contains(string(hr.Values), `"port":8080`) {
		t.Fatalf("%+v %v", hr, err)
	}
	if hr, err := c.HelmRelease(ctx, "absent"); hr != nil || err != nil {
		t.Fatalf("absent release: %v %v", hr, err)
	}
	d, err := c.Deployment(ctx, "thing")
	if err != nil || d.Replicas != 1 || d.AvailableReplicas != 1 || d.Selector["app.kubernetes.io/instance"] != "thing" {
		t.Fatalf("%+v %v", d, err)
	}
	pods, err := c.Pods(ctx, d.Selector)
	if err != nil || len(pods) != 1 || pods[0].Containers[0].Waiting.Reason != "CrashLoopBackOff" ||
		pods[0].Containers[0].LastTerminated.ExitCode != 1 || pods[0].Images[0] != "ghcr.io/o/thing:v1" {
		t.Fatalf("%+v %v", pods, err)
	}
	if !strings.Contains(api.requests[len(api.requests)-1], "labelSelector=app.kubernetes.io%2Finstance%3Dthing") {
		t.Fatal(api.requests)
	}
	if _, err := c.Pods(ctx, nil); err == nil {
		t.Fatal("pods without selector")
	}
	evs, err := c.Events(ctx)
	if err != nil || len(evs) != 2 || evs[0].Last != time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC) || evs[1].Last.IsZero() {
		t.Fatalf("%+v %v", evs, err)
	}
	rc, err := c.PodLogs(ctx, "thing-abc-1", LogOptions{TailLines: 10, SinceSeconds: 60, Previous: true, LimitBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "line1\nline2\n" || !strings.Contains(api.requests[len(api.requests)-1], "previous=true") ||
		!strings.Contains(api.requests[len(api.requests)-1], "tailLines=10") {
		t.Fatal(string(b), api.requests)
	}
	if err := c.RestartDeployment(ctx, "thing", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(api.bodies[len(api.bodies)-1], "kubectl.kubernetes.io/restartedAt") {
		t.Fatal(api.bodies)
	}
	for _, a := range api.auth {
		if a != "Bearer gateway-token" {
			t.Fatalf("auth header %q", a)
		}
	}
	for _, bad := range []string{"../thing", "Thing", "a/b", ""} {
		if _, err := c.HelmRelease(ctx, bad); err == nil {
			t.Errorf("HelmRelease(%q) accepted", bad)
		}
		if _, err := c.SecretKeys(ctx, bad); err == nil {
			t.Errorf("SecretKeys(%q) accepted", bad)
		}
	}
	if _, err := c.PodLogs(ctx, "../../nodes", LogOptions{}); err == nil {
		t.Fatal("bad pod name accepted")
	}
}

func TestClientSecrets(t *testing.T) {
	c, api := newClient(t)
	ctx := context.Background()
	if keys, err := c.SecretKeys(ctx, "thing"); err != nil || len(keys) != 0 {
		t.Fatal(keys, err)
	}
	if err := c.SetSecretKey(ctx, "thing", "B_KEY", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSecretKey(ctx, "thing", "A_KEY", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if got := api.secrets["svc-thing"]["B_KEY"]; got != base64.StdEncoding.EncodeToString([]byte("v1")) {
		t.Fatalf("stored %q", got)
	}
	keys, err := c.SecretKeys(ctx, "thing")
	if err != nil || strings.Join(keys, ",") != "A_KEY,B_KEY" {
		t.Fatal(keys, err)
	}
	if err := c.DeleteSecretKey(ctx, "thing", "B_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSecretKey(ctx, "thing", "B_KEY"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	if err := c.SetSecretKey(ctx, "thing", "lower", []byte("x")); err == nil {
		t.Fatal("bad key accepted")
	}
	if err := c.DeleteSecret(ctx, "thing"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSecret(ctx, "thing"); err != nil {
		t.Fatalf("delete absent: %v", err)
	}
	if err := c.DeleteVolumeClaim(ctx, "thing"); err != nil {
		t.Fatal(err)
	}
	// Every secret request named svc-thing in namespace services only.
	for _, r := range api.requests {
		if strings.Contains(r, "/secrets") && !strings.Contains(r, "/namespaces/services/secrets") {
			t.Fatalf("request outside services: %s", r)
		}
		if strings.Contains(r, "/secrets/") && !strings.Contains(r, "/secrets/svc-thing") {
			t.Fatalf("request for another secret: %s", r)
		}
	}
}

func TestCertificateNames(t *testing.T) {
	const path = "/apis/cert-manager.io/v1/namespaces/agent-platform/certificates/users"
	var patch, contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("path %s", r.URL.Path)
		}
		if r.Method == http.MethodPatch {
			b, _ := io.ReadAll(r.Body)
			patch, contentType = string(b), r.Header.Get("Content-Type")
		}
		io.WriteString(w, `{"metadata":{"resourceVersion":"7"},"spec":{"dnsNames":["a.example"]}}`)
	}))
	defer srv.Close()
	cert := (&Client{APIServer: srv.URL, HTTP: srv.Client()}).Certificate("users")
	names, version, err := cert.Names(t.Context())
	if err != nil || version != "7" || len(names) != 1 || names[0] != "a.example" {
		t.Fatal(names, version, err)
	}
	// Only the names, and only if nobody else changed the object.
	if err := cert.SetNames(t.Context(), []string{"a.example", "b.example"}, version); err != nil ||
		patch != `{"metadata":{"resourceVersion":"7"},"spec":{"dnsNames":["a.example","b.example"]}}` ||
		contentType != "application/merge-patch+json" {
		t.Fatal(patch, contentType, err)
	}
}
