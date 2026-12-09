// Package ignoretest checks the ignore list of the services GitRepository
// (../flux.yaml) against the matcher source-controller uses, so a change to
// the list that lets more than services/<name>.yaml into the artifact fails.
package ignoretest

import (
	"os"
	"strings"
	"testing"

	"github.com/fluxcd/pkg/sourceignore"
)

// ignoreList returns spec.ignore of the GitRepository named services.
func ignoreList(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../flux.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		if !strings.Contains(doc, "kind: GitRepository") || !strings.Contains(doc, "\n  name: services\n") {
			continue
		}
		_, rest, ok := strings.Cut(doc, "\n  ignore: |\n")
		if !ok {
			t.Fatal("GitRepository services has no ignore block")
		}
		var lines []string
		for _, l := range strings.Split(rest, "\n") {
			if !strings.HasPrefix(l, "    ") {
				break
			}
			lines = append(lines, strings.TrimPrefix(l, "    "))
		}
		return strings.Join(lines, "\n") + "\n"
	}
	t.Fatal("GitRepository services not found in ../flux.yaml")
	return ""
}

func TestOnlyServiceFilesEnterTheArtifact(t *testing.T) {
	list := ignoreList(t)
	m := sourceignore.NewMatcher(sourceignore.ReadPatterns(strings.NewReader(list), nil))
	// source-controller's archiver asks the matcher about every path on its
	// own and does not skip the contents of an ignored directory
	// (fluxcd/pkg/artifact, archive.go), so a file enters the artifact
	// exactly when the matcher does not ignore that file.
	admitted := func(path string) bool {
		return !m.Match(strings.Split(path, "/"), false)
	}
	for path, want := range map[string]bool{
		"services/a.yaml":                         true,
		"services/thing-2.yaml":                   true,
		"services/nested.yaml/kustomization.yaml": false,
		"services/nested.yaml/Kustomization":      false,
		"services/nested.yaml/a.yaml":             false,
		"services/sub/x.yaml":                     false,
		"services/sub/deep/x.yaml":                false,
		"services/kustomization.yaml":             false,
		"services/Kustomization":                  false,
		"services/kustomization.yml":              false,
		"services/a.yml":                          false,
		"services/a.json":                         false,
		"kustomization.yaml":                      false,
		"a.yaml":                                  false,
		"other/x.yaml":                            false,
		"other/services/a.yaml":                   false,
	} {
		if got := admitted(path); got != want {
			t.Errorf("%s: admitted=%v, want %v", path, got, want)
		}
	}
	// A directory named like a release file is ignored as a directory too.
	if !m.Match([]string{"services", "nested.yaml"}, true) {
		t.Error("directory services/nested.yaml is not ignored")
	}
}
