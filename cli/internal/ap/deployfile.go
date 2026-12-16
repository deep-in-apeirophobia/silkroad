package ap

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// deployFile is the deploy file `ap deploy` reads in the current directory
// (docs/deploy-api.md, "The deploy file").
const deployFile = "ap.yaml"

// fileSpec is the deploy file: the service's name and the spec, with the
// spec's field names.
type fileSpec struct {
	Name       string            `yaml:"name"`
	Image      string            `yaml:"image"`
	Port       int               `yaml:"port"`
	Size       string            `yaml:"size"`
	Env        map[string]string `yaml:"env"`
	Secrets    []string          `yaml:"secrets"`
	Volume     string            `yaml:"volume"`
	Database   bool              `yaml:"database"`
	Sleep      bool              `yaml:"sleep"`
	Metrics    bool              `yaml:"metrics"`
	HealthPath string            `yaml:"health_path"`
	PublicHost string            `yaml:"public_host"`
}

// onlyWithFile refuses spec flags next to a deploy file: the file is the
// whole spec, so what runs is what the repository says.
func onlyWithFile(set *flag.FlagSet, file string) error {
	allowed := []string{"f", "file", "image", "drop", "timeout", "no-wait", "json"}
	var err error
	set.Visit(func(f *flag.Flag) {
		if err == nil && !slices.Contains(allowed, f.Name) {
			err = usagef("--%s does not go with a deploy file; set %s in %s", f.Name, strings.ReplaceAll(f.Name, "-", "_"), file)
		}
	})
	return err
}

// loadDeployFile reads the service's name and spec. image, if set, replaces
// the file's; an image without a tag gets the checked-out commit.
func (c *cmd) loadDeployFile(path, image string) (string, serviceSpec, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", serviceSpec{}, usagef("no %s here; write one, or use: ap deploy <name> --image <ref> --port <n> [flags] (run 'ap help')", path)
	}
	if err != nil {
		return "", serviceSpec{}, err
	}
	var f fileSpec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return "", serviceSpec{}, usagef("%s: %v", path, err)
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		return "", serviceSpec{}, usagef("%s must be a single YAML document", path)
	}
	if image != "" {
		f.Image = image
	}
	if f.Name == "" || f.Image == "" || f.Port == 0 {
		return "", serviceSpec{}, usagef("%s must set name, image and port", path)
	}
	last := f.Image[strings.LastIndex(f.Image, "/")+1:]
	if !strings.ContainsAny(last, ":@") {
		sha, err := c.headCommit(filepath.Dir(path))
		if err != nil {
			return "", serviceSpec{}, err
		}
		f.Image += ":" + sha
	}
	spec := serviceSpec{Image: f.Image, Port: f.Port, Size: orDefault(f.Size, "small"), Env: f.Env, Volume: f.Volume,
		Database: f.Database, Sleep: f.Sleep, Metrics: f.Metrics, HealthPath: f.HealthPath, PublicHost: f.PublicHost}
	for k := range f.Env {
		if err := checkKey(k); err != nil {
			return "", serviceSpec{}, err
		}
	}
	// validateSpec adds these to the spec, checked like --secret.
	if err := validateSpec(&spec, nil, f.Secrets); err != nil {
		return "", serviceSpec{}, err
	}
	return f.Name, spec, nil
}

// headCommit is the commit checked out in dir, which CI tags the image with.
func (c *cmd) headCommit(dir string) (string, error) {
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	sha, err := git("rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", usagef("the image has no tag and %s is not in a git checkout with a commit; add a tag or pass --image", dir)
	}
	if dirty, err := git("status", "--porcelain"); err == nil && dirty != "" && !c.json {
		fmt.Fprintf(c.stderr, "warning: uncommitted changes are not in the image; deploying commit %s\n", sha[:12])
	}
	return sha, nil
}

func (c *cmd) expose(args []string) error {
	fs := c.flags("expose")
	host := fs.String("host", "", "")
	repo := fs.String("repo", "", "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *host == "" || *repo == "" {
		return usagef("usage: ap expose <service> --host <host> --repo <owner/name>")
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	if !repoRE.MatchString(*repo) {
		return usagef("repository must be owner/name, got %q", *repo)
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodPut, servicePath(pos[0])+"/public", map[string]string{"host": *host, "repo": *repo})
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s may be public at https://%s/ with images from the default branch of %s; "+
		"a deploy with public_host: %s publishes it\n", pos[0], *host, *repo, *host)
	return nil
}

func (c *cmd) unexpose(args []string) error {
	pos, err := c.parse(c.flags("unexpose"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("unexpose", pos, "service"); err != nil {
		return err
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, servicePath(pos[0])+"/public", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s is no longer public; it stays on the tailnet\n", pos[0])
	return nil
}
