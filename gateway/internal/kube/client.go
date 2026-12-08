package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Namespace the client works in.
const Namespace = "services"

const (
	inClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// Names are checked again here, so a bug elsewhere cannot make the client
// address another object.
var (
	serviceNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	podNameRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	secretKeyRE   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
)

// Client implements Cluster against the Kubernetes REST API.
type Client struct {
	// APIServer is the base URL, e.g. https://10.43.0.1:443.
	APIServer string
	// TokenFile holds the gateway's bearer token; re-read on every call
	// because projected tokens rotate. Empty sends no token (tests).
	TokenFile string
	HTTP      *http.Client
}

var _ Cluster = (*Client)(nil)

// InCluster builds a client from the pod environment.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST/PORT not set; not running in a cluster")
	}
	caPEM, err := os.ReadFile(inClusterCAFile)
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("cluster CA file holds no certificates")
	}
	return &Client{
		APIServer: "https://" + net.JoinHostPort(host, port),
		TokenFile: inClusterTokenFile,
		HTTP: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

// APIError is a non-2xx answer from the API server. Its text holds the
// status and the API server's message, never a request body.
type APIError struct {
	Code    int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("kubernetes API: HTTP %d: %s", e.Code, e.Message)
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, contentType string, body []byte) (*http.Response, error) {
	u := strings.TrimRight(c.APIServer, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if c.TokenFile != "" {
		tok, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("read own token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// url.Error repeats the URL, which holds only names; fine to log.
		return nil, fmt.Errorf("kubernetes API: %w", err)
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var st struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &st) == nil && st.Message != "" {
			msg = st.Message
		}
		if len(msg) > 300 {
			msg = msg[:300] + "..."
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, msg)
		}
		return nil, &APIError{Code: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, contentType string, body []byte, out any) error {
	resp, err := c.request(ctx, method, path, query, contentType, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("kubernetes API: decode %s: %w", path, err)
	}
	return nil
}

func nsPath(group, version, resource, name string) string {
	p := "/api/" + version
	if group != "" {
		p = "/apis/" + group + "/" + version
	}
	p += "/namespaces/" + Namespace + "/" + resource
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

func checkService(name string) error {
	if !serviceNameRE.MatchString(name) {
		return fmt.Errorf("kube: invalid service name %q", name)
	}
	return nil
}

// ---- JSON shapes ----

type objectMeta struct {
	Name              string    `json:"name"`
	Generation        int64     `json:"generation"`
	CreationTimestamp time.Time `json:"creationTimestamp"`
	DeletionTimestamp *string   `json:"deletionTimestamp"`
}

type condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason"`
	Message            string    `json:"message"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
}

func conds(in []condition) []Condition {
	out := make([]Condition, 0, len(in))
	for _, c := range in {
		out = append(out, Condition(c))
	}
	return out
}

func (c *Client) HelmRelease(ctx context.Context, name string) (*HelmRelease, error) {
	if err := checkService(name); err != nil {
		return nil, err
	}
	var obj struct {
		Metadata objectMeta `json:"metadata"`
		Spec     struct {
			Values json.RawMessage `json:"values"`
		} `json:"spec"`
		Status struct {
			ObservedGeneration int64       `json:"observedGeneration"`
			Conditions         []condition `json:"conditions"`
		} `json:"status"`
	}
	err := c.do(ctx, "GET", nsPath("helm.toolkit.fluxcd.io", "v2", "helmreleases", name), nil, "", nil, &obj)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &HelmRelease{
		Generation:         obj.Metadata.Generation,
		ObservedGeneration: obj.Status.ObservedGeneration,
		Values:             obj.Spec.Values,
		Conditions:         conds(obj.Status.Conditions),
	}, nil
}

func (c *Client) Deployment(ctx context.Context, name string) (*Deployment, error) {
	if err := checkService(name); err != nil {
		return nil, err
	}
	var obj struct {
		Metadata objectMeta `json:"metadata"`
		Spec     struct {
			Replicas *int32 `json:"replicas"`
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
		} `json:"spec"`
		Status struct {
			ObservedGeneration int64       `json:"observedGeneration"`
			UpdatedReplicas    int32       `json:"updatedReplicas"`
			ReadyReplicas      int32       `json:"readyReplicas"`
			AvailableReplicas  int32       `json:"availableReplicas"`
			Conditions         []condition `json:"conditions"`
		} `json:"status"`
	}
	err := c.do(ctx, "GET", nsPath("apps", "v1", "deployments", name), nil, "", nil, &obj)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &Deployment{
		Generation:         obj.Metadata.Generation,
		ObservedGeneration: obj.Status.ObservedGeneration,
		Replicas:           1,
		Selector:           obj.Spec.Selector.MatchLabels,
		UpdatedReplicas:    obj.Status.UpdatedReplicas,
		ReadyReplicas:      obj.Status.ReadyReplicas,
		AvailableReplicas:  obj.Status.AvailableReplicas,
		Conditions:         conds(obj.Status.Conditions),
	}
	if obj.Spec.Replicas != nil {
		d.Replicas = *obj.Spec.Replicas
	}
	return d, nil
}

type containerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Terminated *struct {
		Reason   string `json:"reason"`
		Message  string `json:"message"`
		ExitCode int32  `json:"exitCode"`
	} `json:"terminated"`
}

func (s containerState) waiting() *State {
	if s.Waiting == nil {
		return nil
	}
	return &State{Reason: s.Waiting.Reason, Message: s.Waiting.Message}
}

func (s containerState) terminated() *State {
	if s.Terminated == nil {
		return nil
	}
	return &State{Reason: s.Terminated.Reason, Message: s.Terminated.Message, ExitCode: s.Terminated.ExitCode}
}

func (c *Client) Pods(ctx context.Context, selector map[string]string) ([]Pod, error) {
	if len(selector) == 0 {
		return nil, errors.New("kube: refusing to list pods without a selector")
	}
	keys := make([]string, 0, len(selector))
	for k := range selector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, k+"="+selector[k])
	}
	var list struct {
		Items []struct {
			Metadata objectMeta `json:"metadata"`
			Spec     struct {
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				Phase             string      `json:"phase"`
				Conditions        []condition `json:"conditions"`
				ContainerStatuses []struct {
					Name         string         `json:"name"`
					Image        string         `json:"image"`
					Ready        bool           `json:"ready"`
					RestartCount int32          `json:"restartCount"`
					State        containerState `json:"state"`
					LastState    containerState `json:"lastState"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	q := url.Values{"labelSelector": {strings.Join(parts, ",")}}
	if err := c.do(ctx, "GET", nsPath("", "v1", "pods", ""), q, "", nil, &list); err != nil {
		return nil, err
	}
	out := make([]Pod, 0, len(list.Items))
	for _, it := range list.Items {
		p := Pod{
			Name:       it.Metadata.Name,
			Created:    it.Metadata.CreationTimestamp,
			Deleting:   it.Metadata.DeletionTimestamp != nil,
			Phase:      it.Status.Phase,
			Conditions: conds(it.Status.Conditions),
		}
		for _, ct := range it.Spec.Containers {
			p.Images = append(p.Images, ct.Image)
		}
		for _, cs := range it.Status.ContainerStatuses {
			p.Containers = append(p.Containers, ContainerStatus{
				Name: cs.Name, Image: cs.Image, Ready: cs.Ready, RestartCount: cs.RestartCount,
				Waiting: cs.State.waiting(), Terminated: cs.State.terminated(), LastTerminated: cs.LastState.terminated(),
			})
		}
		out = append(out, p)
	}
	return out, nil
}

func (c *Client) Events(ctx context.Context) ([]Event, error) {
	var list struct {
		Items []struct {
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			Count          int32  `json:"count"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
			LastTimestamp  *time.Time `json:"lastTimestamp"`
			EventTime      *time.Time `json:"eventTime"`
			FirstTimestamp *time.Time `json:"firstTimestamp"`
			Metadata       objectMeta `json:"metadata"`
		} `json:"items"`
	}
	if err := c.do(ctx, "GET", nsPath("", "v1", "events", ""), nil, "", nil, &list); err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(list.Items))
	for _, it := range list.Items {
		e := Event{Type: it.Type, Reason: it.Reason, Message: it.Message, Kind: it.InvolvedObject.Kind,
			Name: it.InvolvedObject.Name, Count: it.Count, Last: it.Metadata.CreationTimestamp}
		for _, t := range []*time.Time{it.LastTimestamp, it.EventTime, it.FirstTimestamp} {
			if t != nil && !t.IsZero() {
				e.Last = *t
				break
			}
		}
		out = append(out, e)
	}
	return out, nil
}

func (c *Client) PodLogs(ctx context.Context, pod string, opts LogOptions) (io.ReadCloser, error) {
	if !podNameRE.MatchString(pod) {
		return nil, fmt.Errorf("kube: invalid pod name %q", pod)
	}
	q := url.Values{}
	if opts.Container != "" {
		q.Set("container", opts.Container)
	}
	if opts.TailLines > 0 {
		q.Set("tailLines", strconv.Itoa(opts.TailLines))
	}
	if opts.SinceSeconds > 0 {
		q.Set("sinceSeconds", strconv.FormatInt(opts.SinceSeconds, 10))
	}
	if opts.Previous {
		q.Set("previous", "true")
	}
	if opts.LimitBytes > 0 {
		q.Set("limitBytes", strconv.FormatInt(opts.LimitBytes, 10))
	}
	resp, err := c.request(ctx, "GET", nsPath("", "v1", "pods", pod)+"/log", q, "", nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *Client) RestartDeployment(ctx context.Context, name string, at time.Time) error {
	if err := checkService(name); err != nil {
		return err
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{"kubectl.kubernetes.io/restartedAt": at.UTC().Format(time.RFC3339)},
	}}}})
	return c.do(ctx, "PATCH", nsPath("apps", "v1", "deployments", name), nil, "application/strategic-merge-patch+json", patch, nil)
}

// ---- secrets ----

func secretPath(service string) (string, error) {
	if err := checkService(service); err != nil {
		return "", err
	}
	return nsPath("", "v1", "secrets", "svc-"+service), nil
}

func (c *Client) SecretKeys(ctx context.Context, service string) ([]string, error) {
	p, err := secretPath(service)
	if err != nil {
		return nil, err
	}
	var obj struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	err = c.do(ctx, "GET", p, nil, "", nil, &obj)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(obj.Data))
	for k := range obj.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

func (c *Client) SetSecretKey(ctx context.Context, service, key string, value []byte) error {
	p, err := secretPath(service)
	if err != nil {
		return err
	}
	if !secretKeyRE.MatchString(key) {
		return fmt.Errorf("kube: invalid secret key %q", key)
	}
	enc := base64.StdEncoding.EncodeToString(value)
	patch, _ := json.Marshal(map[string]any{"data": map[string]string{key: enc}})
	for attempt := 0; attempt < 3; attempt++ {
		err = c.do(ctx, "PATCH", p, nil, "application/merge-patch+json", patch, nil)
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		obj, _ := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"type":       "Opaque",
			"metadata": map[string]any{
				"name":      "svc-" + service,
				"namespace": Namespace,
				"labels": map[string]string{
					"app.kubernetes.io/managed-by": "agent-platform-gateway",
					"agent-platform/service":       service,
				},
			},
			"data": map[string]string{key: enc},
		})
		err = c.do(ctx, "POST", nsPath("", "v1", "secrets", ""), nil, "application/json", obj, nil)
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == http.StatusConflict {
			continue // created meanwhile; patch it
		}
		return err
	}
	return err
}

func (c *Client) DeleteSecretKey(ctx context.Context, service, key string) error {
	keys, err := c.SecretKeys(ctx, service)
	if err != nil {
		return err
	}
	if !contains(keys, key) {
		return ErrNotFound
	}
	p, _ := secretPath(service)
	patch, _ := json.Marshal(map[string]any{"data": map[string]any{key: nil}})
	return c.do(ctx, "PATCH", p, nil, "application/merge-patch+json", patch, nil)
}

func (c *Client) DeleteSecret(ctx context.Context, service string) error {
	p, err := secretPath(service)
	if err != nil {
		return err
	}
	err = c.do(ctx, "DELETE", p, nil, "", nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (c *Client) DeleteVolumeClaim(ctx context.Context, service string) error {
	if err := checkService(service); err != nil {
		return err
	}
	err := c.do(ctx, "DELETE", nsPath("", "v1", "persistentvolumeclaims", service+"-data"), nil, "", nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
