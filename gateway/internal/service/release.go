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
	ChartRefKind       = "HelmChart"
	ChartRefName       = "agent-service"
	ChartRefNS         = "flux-system"
	InstallerAccount   = "platform.agent-service-installer"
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

// The shape the cluster's admission policy accepts
// (infra/services/admission-policies.yaml): the shared chart by reference,
// the confined installer account, and no adoption of existing objects.
type releaseSpec struct {
	Interval           string        `yaml:"interval"`
	Timeout            string        `yaml:"timeout"`
	ServiceAccountName string        `yaml:"serviceAccountName"`
	ChartRef           chartRef      `yaml:"chartRef"`
	Install            releaseAction `yaml:"install"`
	Upgrade            releaseAction `yaml:"upgrade"`
	Values             Values        `yaml:"values"`
}

type chartRef struct {
	Kind      string `yaml:"kind"`
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace"`
}

type releaseAction struct {
	DisableTakeOwnership bool `yaml:"disableTakeOwnership"`
}

var fixedChartRef = chartRef{Kind: ChartRefKind, Name: ChartRefName, Namespace: ChartRefNS}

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
			Interval:           releaseInterval,
			Timeout:            releaseTimeout,
			ServiceAccountName: InstallerAccount,
			ChartRef:           fixedChartRef,
			Install:            releaseAction{DisableTakeOwnership: true},
			Upgrade:            releaseAction{DisableTakeOwnership: true},
			Values:             Values{Name: name, Spec: spec.Normalize()},
		},
	}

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
	switch {
	case hr.APIVersion != ReleaseAPIVersion, hr.Kind != ReleaseKind,
		hr.Metadata.Name != name, hr.Metadata.Namespace != Namespace,
		hr.Spec.Values.Name != name, hr.Spec.ServiceAccountName != InstallerAccount,
		hr.Spec.ChartRef != fixedChartRef:
		return Spec{}, ErrNotRelease
	}
	return hr.Spec.Values.Spec.Normalize(), nil
}
