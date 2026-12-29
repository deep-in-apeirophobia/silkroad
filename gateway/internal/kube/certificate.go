package kube

import (
	"context"
	"encoding/json"
	"net/http"
)

// CertificateNames is one cert-manager Certificate whose DNS names the
// gateway keeps: the hosts of users' shares. It is the only object the
// gateway may write outside namespace services.
type CertificateNames interface {
	// Names returns the DNS names and the version to pass to SetNames.
	Names(ctx context.Context) (names []string, version string, err error)
	// SetNames replaces the names; it fails if the object changed since.
	SetNames(ctx context.Context, names []string, version string) error
}

type certificate struct {
	c    *Client
	path string
}

// Certificate addresses the Certificate name in the gateway's own namespace.
func (c *Client) Certificate(name string) CertificateNames {
	return certificate{c, "/apis/cert-manager.io/v1/namespaces/agent-platform/certificates/" + name}
}

func (t certificate) Names(ctx context.Context) ([]string, string, error) {
	var obj struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Spec struct {
			DNSNames []string `json:"dnsNames"`
		} `json:"spec"`
	}
	err := t.c.do(ctx, http.MethodGet, t.path, nil, "", nil, &obj)
	return obj.Spec.DNSNames, obj.Metadata.ResourceVersion, err
}

func (t certificate) SetNames(ctx context.Context, names []string, version string) error {
	body, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": version},
		"spec":     map[string]any{"dnsNames": names},
	})
	return t.c.do(ctx, http.MethodPatch, t.path, nil, "application/merge-patch+json", body, nil)
}
