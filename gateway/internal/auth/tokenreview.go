package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	inClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// KubeTokenReviewer calls the Kubernetes TokenReview API. The gateway's own
// ServiceAccount needs permission to create tokenreviews (for example the
// built-in ClusterRole system:auth-delegator).
type KubeTokenReviewer struct {
	// APIServer is the API server base URL, e.g. https://10.43.0.1:443.
	APIServer string
	// TokenFile holds the gateway's own bearer token. It is re-read on every
	// call because projected tokens rotate.
	TokenFile string
	Client    *http.Client
}

// InClusterAvailable reports whether the process runs in a pod with a
// mounted ServiceAccount token.
func InClusterAvailable() bool {
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return false
	}
	_, err := os.Stat(inClusterTokenFile)
	return err == nil
}

// NewInClusterTokenReviewer builds a reviewer from the pod environment.
func NewInClusterTokenReviewer() (*KubeTokenReviewer, error) {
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
	return &KubeTokenReviewer{
		APIServer: "https://" + net.JoinHostPort(host, port),
		TokenFile: inClusterTokenFile,
		Client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

type tokenReview struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Spec       tokenReviewSpec   `json:"spec"`
	Status     tokenReviewStatus `json:"status,omitempty"`
}

type tokenReviewSpec struct {
	Token     string   `json:"token"`
	Audiences []string `json:"audiences,omitempty"`
}

type tokenReviewStatus struct {
	Authenticated bool     `json:"authenticated"`
	Audiences     []string `json:"audiences,omitempty"`
	Error         string   `json:"error,omitempty"`
	User          struct {
		Username string `json:"username"`
	} `json:"user"`
}

func (k *KubeTokenReviewer) Review(ctx context.Context, token string) (ServiceAccount, error) {
	own, err := os.ReadFile(k.TokenFile)
	if err != nil {
		return ServiceAccount{}, fmt.Errorf("read own token: %w", err)
	}
	reqBody, _ := json.Marshal(tokenReview{
		APIVersion: "authentication.k8s.io/v1",
		Kind:       "TokenReview",
		Spec:       tokenReviewSpec{Token: token, Audiences: []string{Audience}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(k.APIServer, "/")+"/apis/authentication.k8s.io/v1/tokenreviews", bytes.NewReader(reqBody))
	if err != nil {
		return ServiceAccount{}, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(own)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := k.Client.Do(req)
	if err != nil {
		return ServiceAccount{}, fmt.Errorf("tokenreview: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return ServiceAccount{}, fmt.Errorf("tokenreview: HTTP %d: %s", resp.StatusCode, truncate(string(data), 200))
	}
	var tr tokenReview
	if err := json.Unmarshal(data, &tr); err != nil {
		return ServiceAccount{}, fmt.Errorf("tokenreview: decode: %w", err)
	}
	st := tr.Status
	if !st.Authenticated {
		return ServiceAccount{}, ErrUnauthenticated
	}
	// The API server echoes the audiences the token is valid for; insist ours
	// is among them rather than trusting the request alone.
	if !slices.Contains(st.Audiences, Audience) {
		return ServiceAccount{}, ErrUnauthenticated
	}
	sa, ok := ParseServiceAccountUsername(st.User.Username)
	if !ok {
		return ServiceAccount{}, ErrUnauthenticated
	}
	return sa, nil
}

// ParseServiceAccountUsername parses "system:serviceaccount:<ns>:<name>".
func ParseServiceAccountUsername(u string) (ServiceAccount, bool) {
	rest, ok := strings.CutPrefix(u, "system:serviceaccount:")
	if !ok {
		return ServiceAccount{}, false
	}
	ns, name, ok := strings.Cut(rest, ":")
	if !ok || ns == "" || name == "" || strings.Contains(name, ":") {
		return ServiceAccount{}, false
	}
	return ServiceAccount{Namespace: ns, Name: name}, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
