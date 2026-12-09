package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"agent-platform/gateway/internal/kube"
)

var allow = []string{"ghcr.io/owner/"}

func good() Spec {
	return Spec{Image: "ghcr.io/owner/thing:v1", Port: 8080}.Normalize()
}

func TestValidName(t *testing.T) {
	for _, n := range []string{"a", "thing", "my-svc2", "a" + strings.Repeat("b", 39)} {
		if !ValidName(n) {
			t.Errorf("%q rejected", n)
		}
	}
	for _, n := range []string{"", "A", "1abc", "-a", "a-", "a_b", "a.b", "healthz", "metrics", "postgres",
		"a" + strings.Repeat("b", 40), "thing/../x", "thing\n", "ünï"} {
		if ValidName(n) {
			t.Errorf("%q accepted", n)
		}
	}
}

func TestValidateSpec(t *testing.T) {
	if err := good().Validate(allow); err != nil {
		t.Fatal(err)
	}
	full := Spec{
		Image: "ghcr.io/owner/repo-thing:0123456789abcdef0123456789abcdef01234567@sha256:" + strings.Repeat("a", 64),
		Port:  65535, Size: "medium", Env: map[string]string{"A": "multi\nline: value", "B_2": ""},
		Secrets: []string{"STRIPE_KEY", "STRIPE_KEY", "A_KEY"}, Volume: "5Gi", Database: true, Sleep: true,
		Metrics: true, HealthPath: "/healthz?full=1",
	}.Normalize()
	if err := full.Validate(allow); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(full.Secrets, []string{"A_KEY", "STRIPE_KEY"}) {
		t.Fatalf("secrets not normalized: %v", full.Secrets)
	}

	bad := map[string]func(*Spec){
		"no image":            func(s *Spec) { s.Image = "" },
		"uppercase image":     func(s *Spec) { s.Image = "ghcr.io/Owner/thing:v1" },
		"image newline":       func(s *Spec) { s.Image = "ghcr.io/owner/thing:v1\nnamespace: kube-system" },
		"image space":         func(s *Spec) { s.Image = "ghcr.io/owner/thing v1" },
		"image dotdot":        func(s *Spec) { s.Image = "ghcr.io/owner/../x:v1" },
		"image long tag":      func(s *Spec) { s.Image = "ghcr.io/owner/thing:" + strings.Repeat("a", 129) },
		"port low":            func(s *Spec) { s.Port = 80 },
		"port zero":           func(s *Spec) { s.Port = 0 },
		"port high":           func(s *Spec) { s.Port = 65536 },
		"size":                func(s *Spec) { s.Size = "large" },
		"env key lower":       func(s *Spec) { s.Env = map[string]string{"lower": "x"} },
		"env key injection":   func(s *Spec) { s.Env = map[string]string{"A\nnamespace": "x"} },
		"env key long":        func(s *Spec) { s.Env = map[string]string{"A" + strings.Repeat("B", MaxKeyBytes): "x"} },
		"env DATABASE_URL":    func(s *Spec) { s.Env = map[string]string{"DATABASE_URL": "postgres://evil"} },
		"env value NUL":       func(s *Spec) { s.Env = map[string]string{"A": "x\x00y"} },
		"env value invalid":   func(s *Spec) { s.Env = map[string]string{"A": "\xff"} },
		"env value long":      func(s *Spec) { s.Env = map[string]string{"A": strings.Repeat("x", MaxEnvValueBytes+1)} },
		"secret lower":        func(s *Spec) { s.Secrets = []string{"key"} },
		"secret path":         func(s *Spec) { s.Secrets = []string{"../svc-other/KEY"} },
		"secret DATABASE_URL": func(s *Spec) { s.Secrets = []string{"DATABASE_URL"} },
		"secret and env":      func(s *Spec) { s.Env = map[string]string{"K": "v"}; s.Secrets = []string{"K"} },
		"volume over":         func(s *Spec) { s.Volume = "6Gi" },
		"volume over Mi":      func(s *Spec) { s.Volume = "5121Mi" },
		"volume unit":         func(s *Spec) { s.Volume = "1G" },
		"volume zero":         func(s *Spec) { s.Volume = "0Gi" },
		"volume injection":    func(s *Spec) { s.Volume = "1Gi\nstorageClassName: x" },
		"health relative":     func(s *Spec) { s.HealthPath = "healthz" },
		"health space":        func(s *Spec) { s.HealthPath = "/a b" },
		"health newline":      func(s *Spec) { s.HealthPath = "/a\nb" },
	}
	for name, mut := range bad {
		s := good()
		mut(&s)
		s = s.Normalize()
		err := s.Validate(allow)
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Forbidden {
			t.Errorf("%s: got %v, want a 400 validation error", name, err)
		}
	}
	many := good()
	for i := 0; i <= MaxEnv; i++ {
		many.Env[strings.Repeat("A", i+1)] = "x"
	}
	if many.Validate(allow) == nil {
		t.Error("too many env entries accepted")
	}
}

func TestImageAllowList(t *testing.T) {
	for _, img := range []string{"docker.io/library/nginx:1", "ghcr.io/owner-evil/thing:v1", "ghcr.io/other/thing:v1"} {
		s := good()
		s.Image = img
		var ve *ValidationError
		if err := s.Validate(allow); !errors.As(err, &ve) || !ve.Forbidden {
			t.Errorf("%s: got %v, want forbidden", img, err)
		}
	}
	var ve *ValidationError
	if err := good().Validate(nil); !errors.As(err, &ve) || !ve.Forbidden {
		t.Errorf("empty allow-list: got %v, want forbidden", err)
	}
	got, err := ParseImageAllow(" ghcr.io/owner/ , ghcr.io/team/repo-,")
	if err != nil || !reflect.DeepEqual(got, []string{"ghcr.io/owner/", "ghcr.io/team/repo-"}) {
		t.Fatalf("ParseImageAllow = %v, %v", got, err)
	}
	for _, v := range []string{"ghcr.io", "ghcr.io/", "/owner/", "ghcr.io/a b/"} {
		if _, err := ParseImageAllow(v); err == nil {
			t.Errorf("ParseImageAllow(%q) accepted", v)
		}
	}
}

func TestDecodeSpecStrict(t *testing.T) {
	for _, body := range []string{
		`{"image":"x","port":8080,"namespace":"kube-system"}`,
		`{"image":"x","port":8080,"values":{"serviceAccount":"root"}}`,
		`{"image":"x","port":"8080"}`,
		`{"image":"x","port":8080} {"image":"y"}`,
		`{"image":"x","port":8080,"env":{"A":1}}`,
	} {
		if _, err := DecodeSpec([]byte(body)); err == nil {
			t.Errorf("DecodeSpec(%s) accepted", body)
		}
	}
	s, err := DecodeSpec([]byte(`{"image":"ghcr.io/owner/x:1","port":8080}`))
	if err != nil || s.Image != "ghcr.io/owner/x:1" {
		t.Fatal(s, err)
	}
}

func TestCommitTag(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	cases := map[string]bool{
		"ghcr.io/o/r:" + sha:      true,
		"ghcr.io:5000/o/r:" + sha: true,
		"ghcr.io/o/r:" + sha + "@sha256:" + strings.Repeat("a", 64): false,
		"ghcr.io/o/r:" + strings.ToUpper(sha):                       false,
		"ghcr.io/o/r:" + sha[:39]:                                   false,
		"ghcr.io/o/r:main":                                          false,
		"ghcr.io/o/r":                                               false,
		"ghcr.io:5000/o/r":                                          false,
	}
	for img, want := range cases {
		if _, ok := CommitTag(img); ok != want {
			t.Errorf("CommitTag(%q) = %v", img, ok)
		}
	}
}

// decodeDocs parses every YAML document in data generically.
func decodeDocs(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []map[string]any
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if err == io.EOF {
			return docs
		}
		if err != nil {
			t.Fatalf("decode: %v\n%s", err, data)
		}
		docs = append(docs, m)
	}
}

func keys(m any) []string {
	mm, _ := m.(map[string]any)
	var out []string
	for k := range mm {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dig(m any, path ...string) any {
	for _, p := range path {
		mm, _ := m.(map[string]any)
		m = mm[p]
	}
	return m
}

// The release file must have the fixed shape whatever the spec holds.
func checkReleaseShape(t *testing.T, name string, data []byte, spec Spec) {
	t.Helper()
	docs := decodeDocs(t, data)
	if len(docs) != 1 {
		t.Fatalf("%d documents:\n%s", len(docs), data)
	}
	d := docs[0]
	want := map[string][]string{
		"":              {"apiVersion", "kind", "metadata", "spec"},
		"metadata":      {"labels", "name", "namespace"},
		"spec":          {"chartRef", "install", "interval", "serviceAccountName", "timeout", "upgrade", "values"},
		"spec/chartRef": {"kind", "name", "namespace"},
		"spec/install":  {"disableTakeOwnership"},
		"spec/upgrade":  {"disableTakeOwnership"},
	}
	for path, ks := range want {
		var node any = d
		if path != "" {
			node = dig(d, strings.Split(path, "/")...)
		}
		if got := keys(node); !reflect.DeepEqual(got, ks) {
			t.Fatalf("keys of %q = %v, want %v\n%s", path, got, ks, data)
		}
	}
	fixed := map[string]any{
		"apiVersion":                        ReleaseAPIVersion,
		"kind":                              ReleaseKind,
		"metadata/name":                     name,
		"metadata/namespace":                Namespace,
		"spec/serviceAccountName":           InstallerAccount,
		"spec/chartRef/kind":                ChartRefKind,
		"spec/chartRef/name":                ChartRefName,
		"spec/chartRef/namespace":           ChartRefNS,
		"spec/install/disableTakeOwnership": true,
		"spec/upgrade/disableTakeOwnership": true,
		"spec/values/name":                  name,
	}
	for path, v := range fixed {
		if got := dig(d, strings.Split(path, "/")...); got != v {
			t.Fatalf("%s = %#v, want %#v\n%s", path, got, v, data)
		}
	}
	vals := keys(dig(d, "spec", "values"))
	allowed := map[string]bool{"name": true, "image": true, "port": true, "size": true, "env": true, "secrets": true,
		"volume": true, "database": true, "sleep": true, "metrics": true, "health_path": true}
	for _, k := range vals {
		if !allowed[k] {
			t.Fatalf("unexpected values key %q\n%s", k, data)
		}
	}
	// Values round-trip exactly, so nothing was reinterpreted.
	if env := dig(d, "spec", "values", "env"); len(spec.Env) > 0 {
		got := map[string]string{}
		for k, v := range env.(map[string]any) {
			got[k], _ = v.(string)
		}
		if !reflect.DeepEqual(got, spec.Env) {
			t.Fatalf("env changed: %#v vs %#v\n%s", got, spec.Env, data)
		}
	}
	back, err := ParseRelease(name, data)
	if err != nil || !reflect.DeepEqual(back, spec.Normalize()) {
		t.Fatalf("round trip: %v\n%#v\n%#v", err, back, spec.Normalize())
	}
}

func TestRenderReleaseShape(t *testing.T) {
	s := good()
	data, err := RenderRelease("thing", s)
	if err != nil {
		t.Fatal(err)
	}
	checkReleaseShape(t, "thing", data, s)
	if _, err := RenderRelease("bad/../name", s); err == nil {
		t.Fatal("invalid name rendered")
	}
}

// Env values are the one free-text field. Whatever they hold, they stay
// string data inside values.env.
func TestRenderReleaseHostileValues(t *testing.T) {
	hostile := []string{
		"x\nnamespace: kube-system",
		"x\n  serviceAccountName: cluster-admin",
		"\n---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: svc-other\n",
		"---",
		"...",
		"} ]: {",
		"&anchor value",
		"*anchor",
		"<<: *anchor",
		"!!python/object:os.system",
		"!<tag:yaml.org,2002:str> x",
		"{{ .Values.name }}",
		"${HOME} $(id) `id`",
		"# comment",
		"key: value",
		"- list item",
		"| block",
		"> folded",
		"'single' \"double\" \\back",
		"\t\ttabs\r\nCRLF",
		"yes", "no", "on", "off", "null", "~", "0x1F", "1e3", ".inf", "-",
		"  \u0085",
		"\x1b[31mred",
		strings.Repeat("y", MaxEnvValueBytes),
	}
	s := good()
	for i, v := range hostile {
		s.Env[string(rune('A'+i%26))+strings.Repeat("_", i/26)+"X"] = v
	}
	s.Secrets = []string{"SVC_OTHER", "NAMESPACE"}
	s.HealthPath = "/x?a=b&c=d#frag'\"$"
	if err := s.Normalize().Validate(allow); err != nil {
		// HealthPath with '#' and '"' is refused by validation; render the
		// rest anyway to prove the encoder alone keeps the shape.
		s.HealthPath = "/x?a=b&c=d"
	}
	s = s.Normalize()
	if err := s.Validate(allow); err != nil {
		t.Fatal(err)
	}
	data, err := RenderRelease("thing", s)
	if err != nil {
		t.Fatal(err)
	}
	checkReleaseShape(t, "thing", data, s)

	// Even without validation, the encoder alone keeps the shape: hostile
	// strings in every string field stay values.
	for _, v := range hostile {
		raw := Spec{Image: v, Port: 1, Size: v, Env: map[string]string{v: v}, Secrets: []string{v}, Volume: v, HealthPath: v}
		data, err := RenderRelease("thing", raw)
		if err != nil {
			t.Fatal(err)
		}
		docs := decodeDocs(t, data)
		if len(docs) != 1 || dig(docs[0], "metadata", "namespace") != Namespace ||
			dig(docs[0], "spec", "serviceAccountName") != InstallerAccount ||
			dig(docs[0], "spec", "values", "image") != v || dig(docs[0], "spec", "values", "volume") != v {
			t.Fatalf("value %q escaped:\n%s", v, data)
		}
	}
}

func TestParseReleaseRefusesOtherFiles(t *testing.T) {
	data, _ := RenderRelease("thing", good())
	if _, err := ParseRelease("other", data); !errors.Is(err, ErrNotRelease) {
		t.Fatalf("other name: %v", err)
	}
	for _, mut := range []func(string) string{
		func(s string) string { return strings.Replace(s, "namespace: services", "namespace: kube-system", 1) },
		func(s string) string {
			return strings.Replace(s, "serviceAccountName: "+InstallerAccount, "serviceAccountName: admin", 1)
		},
		func(s string) string { return strings.Replace(s, "name: "+ChartRefName, "name: evil", 1) },
		func(s string) string { return strings.Replace(s, "kind: "+ChartRefKind, "kind: GitRepository", 1) },
		func(s string) string { return s + "---\napiVersion: v1\nkind: Secret\n" },
		func(s string) string { return strings.Replace(s, "values:", "postRenderers: []\n  values:", 1) },
	} {
		if _, err := ParseRelease("thing", []byte(mut(string(data)))); !errors.Is(err, ErrNotRelease) {
			t.Errorf("mutated file accepted: %v", err)
		}
	}
}

// ---- status ----

func valuesJSON(name string, s Spec) []byte {
	b, _ := json.Marshal(Values{Name: name, Spec: s.Normalize()})
	return b
}

func readyRelease(name string, s Spec) *kube.HelmRelease {
	return &kube.HelmRelease{Generation: 2, ObservedGeneration: 2, Values: valuesJSON(name, s),
		Conditions: []kube.Condition{{Type: "Ready", Status: "True", Reason: "UpgradeSucceeded"}}}
}

func readyDeployment() *kube.Deployment {
	return &kube.Deployment{Generation: 3, ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1,
		ReadyReplicas: 1, AvailableReplicas: 1, Selector: map[string]string{"app": "thing"}}
}

func TestDerive(t *testing.T) {
	s := good()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	old := good()
	old.Image = "ghcr.io/owner/thing:v0"

	type tc struct {
		name    string
		obs     func() Observed
		status  string
		message []string
	}
	cases := []tc{
		{"no release", func() Observed { return Observed{} }, StatusPending, []string{"waiting for Flux"}},
		{"old values", func() Observed {
			return Observed{Release: readyRelease("thing", old), Deployment: readyDeployment()}
		}, StatusPending, []string{"latest change"}},
		{"ready", func() Observed {
			return Observed{Release: readyRelease("thing", s), Deployment: readyDeployment()}
		}, StatusReady, nil},
		{"generation not observed", func() Observed {
			hr := readyRelease("thing", s)
			hr.Generation = 3
			return Observed{Release: hr}
		}, StatusProgressing, []string{"applying"}},
		{"release progressing", func() Observed {
			hr := readyRelease("thing", s)
			hr.Conditions = []kube.Condition{{Type: "Ready", Status: "Unknown", Reason: "Progressing", Message: "Running 'upgrade'"}}
			return Observed{Release: hr}
		}, StatusProgressing, []string{"Running 'upgrade'"}},
		{"release failed", func() Observed {
			hr := readyRelease("thing", s)
			hr.Conditions = []kube.Condition{{Type: "Ready", Status: "False", Reason: "InstallFailed", Message: "context deadline exceeded"}}
			return Observed{Release: hr, Events: []kube.Event{
				{Type: "Warning", Reason: "InstallFailed", Message: "helm install failed", Kind: "HelmRelease", Name: "thing", Last: now},
				{Type: "Warning", Reason: "Other", Message: "about thing-two", Kind: "HelmRelease", Name: "thing-two", Last: now.Add(time.Hour)},
			}}
		}, StatusFailed, []string{"release failed (InstallFailed): context deadline exceeded", "last event: InstallFailed: helm install failed"}},
		{"image pull", func() Observed {
			return Observed{Release: readyRelease("thing", s), Pods: []kube.Pod{{
				Name: "thing-abc-1", Images: []string{s.Image},
				Containers: []kube.ContainerStatus{{Name: "app", Waiting: &kube.State{Reason: "ImagePullBackOff",
					Message: `Back-off pulling image "ghcr.io/owner/thing:v1"`}}},
			}}, Events: []kube.Event{{Type: "Warning", Reason: "Failed", Message: "manifest unknown", Kind: "Pod", Name: "thing-abc-1", Last: now}}}
		}, StatusFailed, []string{"image cannot be pulled (ImagePullBackOff)", "manifest unknown"}},
		{"crash loop", func() Observed {
			return Observed{Release: readyRelease("thing", s), Deployment: readyDeployment(), Pods: []kube.Pod{{
				Name: "thing-abc-1", Images: []string{s.Image},
				Containers: []kube.ContainerStatus{{Name: "app", RestartCount: 5,
					Waiting:        &kube.State{Reason: "CrashLoopBackOff"},
					LastTerminated: &kube.State{Reason: "Error", ExitCode: 2, Message: "panic: no config\n"}}},
			}}, Events: []kube.Event{
				{Type: "Normal", Reason: "Pulled", Kind: "Pod", Name: "thing-abc-1", Last: now.Add(2 * time.Minute)},
				{Type: "Warning", Reason: "BackOff", Message: "Back-off restarting failed container", Kind: "Pod", Name: "thing-abc-1", Last: now.Add(time.Minute)},
			}}
		}, StatusFailed, []string{"crash loop: container app restarted 5 times", "last exit: Error, code 2: panic: no config",
			"last event: BackOff: Back-off restarting failed container"}},
		{"old pod crashing is ignored", func() Observed {
			return Observed{Release: readyRelease("thing", s), Deployment: readyDeployment(), Pods: []kube.Pod{{
				Name: "thing-old-1", Images: []string{old.Image},
				Containers: []kube.ContainerStatus{{Name: "app", Waiting: &kube.State{Reason: "CrashLoopBackOff"}}},
			}}}
		}, StatusReady, nil},
		{"config error", func() Observed {
			return Observed{Release: readyRelease("thing", s), Pods: []kube.Pod{{
				Name: "thing-abc-1", Images: []string{s.Image},
				Containers: []kube.ContainerStatus{{Name: "app", Waiting: &kube.State{Reason: "CreateContainerConfigError",
					Message: `couldn't find key STRIPE_KEY in Secret services/svc-thing`}}},
			}}}
		}, StatusFailed, []string{"CreateContainerConfigError", "STRIPE_KEY"}},
		{"quota condition", func() Observed {
			d := readyDeployment()
			d.AvailableReplicas, d.UpdatedReplicas = 0, 0
			d.Conditions = []kube.Condition{{Type: "ReplicaFailure", Status: "True", Reason: "FailedCreate",
				Message: `pods "thing-abc-1" is forbidden: exceeded quota: services, requested: limits.memory=256Mi`}}
			return Observed{Release: readyRelease("thing", s), Deployment: d}
		}, StatusFailed, []string{"quota exceeded: ", "limits.memory=256Mi"}},
		{"quota event", func() Observed {
			hr := readyRelease("thing", s)
			hr.Conditions = []kube.Condition{{Type: "Ready", Status: "Unknown", Reason: "Progressing"}}
			return Observed{Release: hr, Events: []kube.Event{{Type: "Warning", Reason: "FailedCreate",
				Message: "Error creating: pods is forbidden: exceeded quota: services", Kind: "ReplicaSet", Name: "thing-5d4f8", Last: now}}}
		}, StatusFailed, []string{"quota exceeded: Error creating"}},
		{"other service's replicaset", func() Observed {
			return Observed{Release: readyRelease("thing", s), Deployment: readyDeployment(), Events: []kube.Event{{Type: "Warning",
				Reason: "FailedCreate", Message: "exceeded quota", Kind: "ReplicaSet", Name: "thing-two-5d4f8", Last: now}}}
		}, StatusReady, nil},
		{"rollout", func() Observed {
			d := readyDeployment()
			d.UpdatedReplicas, d.AvailableReplicas = 1, 0
			return Observed{Release: readyRelease("thing", s), Deployment: d, Pods: []kube.Pod{{Name: "thing-abc-1",
				Conditions: []kube.Condition{{Type: "PodScheduled", Status: "False", Message: "0/1 nodes are available: Insufficient memory."}}}}}
		}, StatusProgressing, []string{"rollout in progress", "Insufficient memory"}},
		{"no deployment yet", func() Observed { return Observed{Release: readyRelease("thing", s)} }, StatusProgressing, []string{"Deployment"}},
		{"sleeping", func() Observed {
			d := readyDeployment()
			d.Replicas, d.UpdatedReplicas, d.AvailableReplicas = 0, 0, 0
			return Observed{Release: readyRelease("thing", s), Deployment: d}
		}, StatusSleeping, nil},
	}
	for _, c := range cases {
		st, msg := Derive("thing", s, c.obs())
		if st != c.status {
			t.Errorf("%s: status %s (%s), want %s", c.name, st, msg, c.status)
			continue
		}
		for _, m := range c.message {
			if !strings.Contains(msg, m) {
				t.Errorf("%s: message %q lacks %q", c.name, msg, m)
			}
		}
	}
	// Messages are bounded.
	hr := readyRelease("thing", s)
	hr.Conditions = []kube.Condition{{Type: "Ready", Status: "False", Reason: "InstallFailed", Message: strings.Repeat("é", 5000)}}
	if _, msg := Derive("thing", s, Observed{Release: hr}); len(msg) > maxMessage+3 {
		t.Errorf("message length %d", len(msg))
	}
}
