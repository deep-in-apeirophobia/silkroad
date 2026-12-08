package service

import (
	"bytes"
	"fmt"
	"io"

	"go.yaml.in/yaml/v3"
)

// The fixed parts of every release file (docs/deploy-api.md, "The release
// file"). None of them is derived from the request.
const (
	ReleaseAPIVersion  = "helm.toolkit.fluxcd.io/v2"
	ReleaseKind        = "HelmRelease"
	ChartPath          = "./infra/charts/agent-service"
	ChartSourceKind    = "GitRepository"
	ChartSourceName    = "flux-system"
	ChartSourceNS      = "flux-system"
	InstallerAccount   = "services-installer"
	releaseInterval    = "10m"
	releaseTimeout     = "5m"
	managedByLabel     = "app.kubernetes.io/managed-by"
	managedByValue     = "agent-platform-gateway"
	serviceLabel       = "agent-platform/service"
	releaseFileComment = "Written by the agent-platform gateway (PUT /v1/services). Do not edit by hand.\n"
)

// Values are the chart values: the normalized spec plus name. The field
// names are the contract's; infra/charts/agent-service/values.schema.json
// must accept exactly these.
type Values struct {
	Name string `json:"name" yaml:"name"`
	Spec `yaml:",inline"`
}

// The HelmRelease, as typed structs. Only Values carries request data.
type helmRelease struct {
	APIVersion string          `yaml:"apiVersion"`
	Kind       string          `yaml:"kind"`
	Metadata   releaseMetadata `yaml:"metadata"`
	Spec       releaseSpec     `yaml:"spec"`
}

type releaseMetadata struct {
	Name      string            `yaml:"name"`
	Namespace string            `yaml:"namespace"`
	Labels    map[string]string `yaml:"labels"`
}

type releaseSpec struct {
	ReleaseName        string       `yaml:"releaseName"`
	Interval           string       `yaml:"interval"`
	Timeout            string       `yaml:"timeout"`
	ServiceAccountName string       `yaml:"serviceAccountName"`
	Chart              releaseChart `yaml:"chart"`
	Values             Values       `yaml:"values"`
}

type releaseChart struct {
	Spec struct {
		Chart             string    `yaml:"chart"`
		ReconcileStrategy string    `yaml:"reconcileStrategy"`
		SourceRef         sourceRef `yaml:"sourceRef"`
	} `yaml:"spec"`
}

type sourceRef struct {
	Kind      string `yaml:"kind"`
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

// RenderRelease returns services/<name>.yaml for a validated, normalized
// spec. name must satisfy ValidName.
func RenderRelease(name string, spec Spec) ([]byte, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("render release: invalid name %q", name)
	}
	hr := helmRelease{
		APIVersion: ReleaseAPIVersion,
		Kind:       ReleaseKind,
		Metadata: releaseMetadata{
			Name:      name,
			Namespace: Namespace,
			Labels:    map[string]string{managedByLabel: managedByValue, serviceLabel: name},
		},
		Spec: releaseSpec{
			ReleaseName:        name,
			Interval:           releaseInterval,
			Timeout:            releaseTimeout,
			ServiceAccountName: InstallerAccount,
			Values:             Values{Name: name, Spec: spec.Normalize()},
		},
	}
	hr.Spec.Chart.Spec.Chart = ChartPath
	hr.Spec.Chart.Spec.ReconcileStrategy = "Revision"
	hr.Spec.Chart.Spec.SourceRef = sourceRef{Kind: ChartSourceKind, Name: ChartSourceName, Namespace: ChartSourceNS}

	var buf bytes.Buffer
	buf.WriteString("# " + releaseFileComment)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(hr); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ParseRelease reads a release file back into the service's spec. It
// refuses anything that is not a single release for name in the services
// namespace with the fixed chart, so a hand-edited or hostile file is not
// reported as a service.
func ParseRelease(name string, data []byte) (Spec, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var hr helmRelease
	if err := dec.Decode(&hr); err != nil {
		return Spec{}, fmt.Errorf("%w: %v", ErrNotRelease, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return Spec{}, fmt.Errorf("%w: more than one document", ErrNotRelease)
	}
	c := hr.Spec.Chart.Spec
	switch {
	case hr.APIVersion != ReleaseAPIVersion, hr.Kind != ReleaseKind,
		hr.Metadata.Name != name, hr.Metadata.Namespace != Namespace,
		hr.Spec.Values.Name != name, hr.Spec.ServiceAccountName != InstallerAccount,
		c.Chart != ChartPath, c.SourceRef != (sourceRef{Kind: ChartSourceKind, Name: ChartSourceName, Namespace: ChartSourceNS}):
		return Spec{}, ErrNotRelease
	}
	return hr.Spec.Values.Spec.Normalize(), nil
}
