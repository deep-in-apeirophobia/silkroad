// Package service holds the service model of docs/deploy-api.md: the
// spec an agent sends, its validation, the HelmRelease the gateway commits
// to the services repository, and the status derived from the cluster.
//
// Every field of a spec comes from an agent that may have read hostile
// content. The spec is validated field by field, and the release file is
// built from typed values with a YAML encoder, so no field can add keys,
// leave the values block, or change the namespace, chart, ServiceAccount or
// Secret the release uses.
package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Namespace is where every service runs.
const Namespace = "services"

// DatabaseURLKey is the variable (and Secret key) the gateway manages for a
// service with database: true. Agents cannot set it through env or
// secrets, and the owner cannot overwrite or delete it as a secret.
const DatabaseURLKey = "DATABASE_URL"

// Sizes.
const (
	SizeSmall  = "small"
	SizeMedium = "medium"
)

// Limits beyond the contract's field rules. They keep a release file small
// and bounded; see docs/deploy-api.md.
const (
	MaxEnv            = 64
	MaxSecrets        = 32
	MaxKeyBytes       = 128
	MaxEnvValueBytes  = 4096
	MaxImageBytes     = 512
	MaxHealthPathByte = 256
	maxVolumeMiB      = 5 * 1024
)

var (
	nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	keyRE  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// An OCI image reference: registry host[:port], lowercase path
	// components, an optional tag and an optional sha256 digest.
	imageRE = regexp.MustCompile(`^[a-z0-9]+(?:[.-][a-z0-9]+)*(?::[0-9]{1,5})?` +
		`(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)+` +
		`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
		`(?:@sha256:[a-f0-9]{64})?$`)
	volumeRE     = regexp.MustCompile(`^([1-9][0-9]{0,4})(Mi|Gi)$`)
	healthPathRE = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()*+,;=:@%/?-]*$`)
	commitRE     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

var reservedNames = []string{"healthz", "metrics", "postgres", "kustomization"}

// ValidName reports whether name is a valid, unreserved service name.
func ValidName(name string) bool {
	return nameRE.MatchString(name) && !strings.HasSuffix(name, "-") && !slices.Contains(reservedNames, name)
}

// NameRule explains ValidName.
const NameRule = "service name must match ^[a-z][a-z0-9-]{0,39}$, end with a letter or digit, " +
	"and not be healthz, metrics, postgres or kustomization"

// ValidKey reports whether k is a valid env or secret name.
func ValidKey(k string) bool { return len(k) <= MaxKeyBytes && keyRE.MatchString(k) }

// Spec is the desired state of one service, as sent to
// PUT /v1/services/{name}. JSON field names are the contract's, and the
// same names are the chart's values.
type Spec struct {
	Image      string            `json:"image" yaml:"image"`
	Port       int               `json:"port" yaml:"port"`
	Size       string            `json:"size" yaml:"size"`
	Env        map[string]string `json:"env" yaml:"env"`
	Secrets    []string          `json:"secrets" yaml:"secrets"`
	Volume     string            `json:"volume,omitempty" yaml:"volume,omitempty"`
	Database   bool              `json:"database" yaml:"database"`
	Sleep      bool              `json:"sleep" yaml:"sleep"`
	Metrics    bool              `json:"metrics" yaml:"metrics"`
	HealthPath string            `json:"health_path,omitempty" yaml:"health_path,omitempty"`
	// PublicHost serves the service at https://<host>/ on the internet. The
	// owner approves the host first (`ap expose`).
	PublicHost string `json:"public_host,omitempty" yaml:"public_host,omitempty"`
}

// ValidationError is a spec the gateway refuses. Forbidden marks a refusal
// by policy (the image allow-list), answered 403 rather than 400.
type ValidationError struct {
	Msg       string
	Forbidden bool
}

func (e *ValidationError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// DecodeSpec parses a request body strictly: unknown fields, trailing data
// and wrong types are errors.
func DecodeSpec(body []byte) (Spec, error) {
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Spec{}, invalid("invalid spec: %v", err)
	}
	if dec.More() {
		return Spec{}, invalid("invalid spec: trailing data after the JSON object")
	}
	return s, nil
}

// Normalize fills defaults and puts lists and maps in canonical form, so
// that equal specs render to equal files and compare equal.
func (s Spec) Normalize() Spec {
	if s.Size == "" {
		s.Size = SizeSmall
	}
	env := make(map[string]string, len(s.Env))
	for k, v := range s.Env {
		env[k] = v
	}
	s.Env = env
	sec := append([]string{}, s.Secrets...)
	sort.Strings(sec)
	s.Secrets = slices.Compact(sec)
	return s
}

// Validate checks every field of a normalized spec. allow is the image
// prefix allow-list (AP_IMAGE_ALLOW).
func (s Spec) Validate(allow []string) error {
	switch {
	case s.Image == "":
		return invalid("image is required")
	case len(s.Image) > MaxImageBytes || !imageRE.MatchString(s.Image):
		return invalid("image %q is not a valid image reference (registry/path[:tag][@sha256:digest], lowercase path)", trunc(s.Image))
	}
	if !ImageAllowed(s.Image, allow) {
		if len(allow) == 0 {
			return &ValidationError{Forbidden: true, Msg: "no image is allowed: AP_IMAGE_ALLOW is not set on the gateway"}
		}
		return &ValidationError{Forbidden: true, Msg: fmt.Sprintf("image %q is not allowed; it must start with one of: %s",
			s.Image, strings.Join(allow, ", "))}
	}
	if s.Port < 1024 || s.Port > 65535 {
		return invalid("port must be from 1024 to 65535")
	}
	if s.Size != SizeSmall && s.Size != SizeMedium {
		return invalid("size must be small or medium")
	}
	if len(s.Env) > MaxEnv {
		return invalid("at most %d env entries", MaxEnv)
	}
	for k, v := range s.Env {
		if !ValidKey(k) {
			return invalid("env name %q must match ^[A-Z][A-Z0-9_]*$ and be at most %d bytes", trunc(k), MaxKeyBytes)
		}
		if k == DatabaseURLKey {
			return invalid("env may not set %s; use database: true", DatabaseURLKey)
		}
		if len(v) > MaxEnvValueBytes || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return invalid("env %s: values are UTF-8 without NUL, at most %d bytes", k, MaxEnvValueBytes)
		}
	}
	if len(s.Secrets) > MaxSecrets {
		return invalid("at most %d secrets", MaxSecrets)
	}
	for _, k := range s.Secrets {
		if !ValidKey(k) {
			return invalid("secret name %q must match ^[A-Z][A-Z0-9_]*$ and be at most %d bytes", trunc(k), MaxKeyBytes)
		}
		if k == DatabaseURLKey {
			return invalid("%s is managed by the gateway; use database: true", DatabaseURLKey)
		}
		if _, ok := s.Env[k]; ok {
			return invalid("%s is both in env and in secrets", k)
		}
	}
	if s.Volume != "" {
		m := volumeRE.FindStringSubmatch(s.Volume)
		if m == nil {
			return invalid("volume must be a size such as 512Mi or 1Gi, at most 5Gi")
		}
		n, _ := strconv.Atoi(m[1])
		if m[2] == "Gi" {
			n *= 1024
		}
		if n > maxVolumeMiB {
			return invalid("volume may be at most 5Gi")
		}
	}
	if s.HealthPath != "" && (len(s.HealthPath) > MaxHealthPathByte || !healthPathRE.MatchString(s.HealthPath)) {
		return invalid("health_path must be an absolute URL path of at most %d bytes", MaxHealthPathByte)
	}
	if s.PublicHost != "" && !domainRE.MatchString(s.PublicHost) {
		return invalid("public_host must be a lowercase hostname such as app.example.com")
	}
	return nil
}

// domainRE: lowercase DNS labels, at least two. CheckPublicHost adds which domain.
var domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidDomain reports whether v is a lowercase hostname of at least two labels.
func ValidDomain(v string) bool { return len(v) <= 253 && domainRE.MatchString(v) }

// reservedHosts are first labels the platform keeps for itself. The admission
// policy in infra/services/admission-policies.yaml refuses the same ones.
var reservedHosts = []string{"api", "share", "tinyapps", "www"}

// CheckPublicHost reports why host may not be a service's public host, or
// nil: exactly one unreserved label under one of the domains
// (AP_PUBLIC_DOMAINS).
func CheckPublicHost(host string, domains []string) error {
	label, domain, _ := strings.Cut(host, ".")
	switch {
	case len(domains) == 0:
		return invalid("public hosts are not configured on this gateway (AP_PUBLIC_DOMAINS)")
	case !domainRE.MatchString(host) || !slices.Contains(domains, domain):
		return invalid("host %q must be one name under %s", trunc(host), strings.Join(domains, " or "))
	case slices.Contains(reservedHosts, label):
		return invalid("host %q is reserved for the platform", host)
	}
	return nil
}

// ParsePublicDomains parses AP_PUBLIC_DOMAINS, comma-separated.
func ParsePublicDomains(v string) ([]string, error) {
	var out []string
	for d := range strings.SplitSeq(v, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if !domainRE.MatchString(d) {
			return nil, fmt.Errorf("AP_PUBLIC_DOMAINS entry %q must be a lowercase domain such as example.com", d)
		}
		out = append(out, d)
	}
	return out, nil
}

// ExposeCommand is the owner_command for a host that is not approved. The
// repository is a guess from the image, left as a placeholder when the image
// path does not name one.
func ExposeCommand(service, host, image string) string {
	repo := "<owner/name>"
	if parts := strings.SplitN(image, "/", 4); len(parts) >= 3 {
		name, _, _ := strings.Cut(parts[2], "@")
		name, _, _ = strings.Cut(name, ":")
		if r := parts[1] + "/" + name; ValidRepo(r) {
			repo = r
		}
	}
	return "ap expose " + service + " --host " + host + " --repo " + repo
}

// ImageAllowed reports whether image starts with one of the prefixes.
func ImageAllowed(image string, allow []string) bool {
	for _, p := range allow {
		if p != "" && strings.HasPrefix(image, p) {
			return true
		}
	}
	return false
}

// ParseImageAllow parses AP_IMAGE_ALLOW. Each prefix must name a registry
// and a path ("ghcr.io/owner/"): a bare host such as "ghcr.io" would also
// allow "ghcr.io.attacker.example/...".
func ParseImageAllow(v string) ([]string, error) {
	var out []string
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		host, rest, ok := strings.Cut(p, "/")
		if !ok || host == "" || rest == "" || strings.ContainsAny(p, " \t@") {
			return nil, fmt.Errorf("AP_IMAGE_ALLOW entry %q must be a registry and path prefix such as ghcr.io/<owner>/", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// CommitTag returns the image's tag when it is a full 40-character commit
// SHA, which protected services require. An image with a digest is refused:
// the runtime pulls the digest, not the tag, so the tag would prove nothing.
func CommitTag(image string) (string, bool) {
	ref, _, pinned := strings.Cut(image, "@")
	if pinned {
		return "", false
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon <= slash {
		return "", false
	}
	tag := ref[colon+1:]
	return tag, commitRE.MatchString(tag)
}

// ValidRepo reports whether r looks like a GitHub owner/name.
func ValidRepo(r string) bool {
	owner, name, ok := strings.Cut(r, "/")
	return ok && repoOwnerRE.MatchString(owner) && repoNameRE.MatchString(name) && name != "." && name != ".."
}

var (
	repoOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	repoNameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// DatabaseName is the Postgres role and database of a service.
func DatabaseName(service string) string {
	return "svc_" + strings.ReplaceAll(service, "-", "_")
}

// SecretName is the Kubernetes Secret holding a service's secrets.
func SecretName(service string) string { return "svc-" + service }

// VolumeClaimName is the PVC the chart creates for volume.
func VolumeClaimName(service string) string { return service + "-data" }

// SecretCommand is the owner_command for a missing secret. Service names
// and keys are restricted to shell-safe characters.
func SecretCommand(service, key string) string {
	return "ap secret set " + service + " " + key
}

func trunc(s string) string {
	if len(s) > 80 {
		s = s[:80] + "..."
	}
	return strings.ToValidUTF8(s, "?")
}

// ErrNotRelease is returned by ParseRelease for a file that is not a
// release the gateway would write.
var ErrNotRelease = errors.New("not an agent-service HelmRelease")
