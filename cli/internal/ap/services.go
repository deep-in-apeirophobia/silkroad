package ap

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Exit codes specific to waiting on a deploy. See run.go for the others.
const (
	ExitDeployFailed = 5 // the service reached status failed; fix it and redeploy
	ExitTimeout      = 6 // still not ready when --timeout ran out; not a failure
)

// pollInterval is how often deploy polls the service; tests shorten it.
var pollInterval = 2 * time.Second

// failureLogLines is how many log lines a failed deploy prints.
const failureLogLines = 40

var (
	serviceNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	envKeyRE      = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	volumeRE      = regexp.MustCompile(`^([1-9][0-9]*)(Mi|Gi)$`)
	reservedNames = map[string]bool{"healthz": true, "metrics": true, "postgres": true, "kustomization": true}
)

func checkServiceName(name string) error {
	if !serviceNameRE.MatchString(name) || strings.HasSuffix(name, "-") {
		return usagef("invalid service name %q: use 1-40 characters a-z, 0-9 and -, starting with a letter and ending with a letter or digit", name)
	}
	if reservedNames[name] {
		return usagef("service name %q is reserved; pick another", name)
	}
	return nil
}

func checkKey(key string) error {
	if !envKeyRE.MatchString(key) {
		return usagef("invalid key %q: use A-Z, 0-9 and _, starting with a letter (e.g. STRIPE_KEY)", key)
	}
	return nil
}

// serviceSpec is the PUT /v1/services/{name} body (docs/deploy-api.md).
type serviceSpec struct {
	Image      string            `json:"image"`
	Port       int               `json:"port"`
	Size       string            `json:"size,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Secrets    []string          `json:"secrets,omitempty"`
	Volume     string            `json:"volume,omitempty"`
	Database   bool              `json:"database"`
	Sleep      bool              `json:"sleep"`
	Metrics    bool              `json:"metrics"`
	HealthPath string            `json:"health_path,omitempty"`
	PublicHost string            `json:"public_host,omitempty"`
}

type service struct {
	Name        string      `json:"name"`
	Owner       string      `json:"owner"`
	Protected   bool        `json:"protected"`
	Public      bool        `json:"public"`
	Spec        serviceSpec `json:"spec"`
	URL         string      `json:"url"`
	PublicURL   string      `json:"public_url,omitempty"`
	InternalURL string      `json:"internal_url"`
	Status      string      `json:"status"`
	Message     string      `json:"message,omitempty"`
	UpdatedAt   string      `json:"updated_at"`
}

func servicePath(name string) string { return "/v1/services/" + url.PathEscape(name) }

// multiFlag collects a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func (c *cmd) deploy(args []string) error {
	var (
		spec              serviceSpec
		envs, secs, drops multiFlag
	)
	fs := c.flags("deploy")
	fs.StringVar(&spec.Image, "image", "", "")
	fs.IntVar(&spec.Port, "port", 0, "")
	fs.StringVar(&spec.Size, "size", "small", "")
	fs.Var(&envs, "env", "")
	fs.Var(&secs, "secret", "")
	fs.StringVar(&spec.Volume, "volume", "", "")
	fs.BoolVar(&spec.Database, "database", false, "")
	fs.BoolVar(&spec.Sleep, "sleep", false, "")
	fs.BoolVar(&spec.Metrics, "metrics", false, "")
	fs.StringVar(&spec.HealthPath, "health-path", "", "")
	fs.StringVar(&spec.PublicHost, "public-host", "", "")
	fs.Var(&drops, "drop", "")
	file := fs.String("file", "", "")
	fs.StringVar(file, "f", "", "")
	timeout := fs.Duration("timeout", 3*time.Minute, "")
	noWait := fs.Bool("no-wait", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	var name string
	if len(pos) == 0 {
		if *file == "" {
			*file = deployFile
		}
		if err := onlyWithFile(fs, *file); err != nil {
			return err
		}
		if name, spec, err = c.loadDeployFile(*file, spec.Image); err != nil {
			return err
		}
	} else {
		if len(pos) != 1 || *file != "" || spec.Image == "" || spec.Port == 0 {
			return usagef("usage: ap deploy [-f ap.yaml], or ap deploy <name> --image <ref> --port <n> [flags] (run 'ap help')")
		}
		name = pos[0]
	}
	if err := checkServiceName(name); err != nil {
		return err
	}
	if err := validateSpec(&spec, envs, secs); err != nil {
		return err
	}
	if *timeout <= 0 {
		return usagef("--timeout must be positive, e.g. 3m")
	}
	dropVolume, dropDatabase, dropSecrets, err := parseDrops(drops, &spec)
	if err != nil {
		return err
	}

	cl, err := c.client()
	if err != nil {
		return err
	}

	// The body is the whole desired state, so compare with what is running
	// and refuse to silently drop state the service depends on.
	var current *service
	var cur service
	if _, err := cl.DoJSON(http.MethodGet, servicePath(name), nil, &cur); err == nil {
		current = &cur
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			return err
		}
	}
	var changes []string
	if current != nil {
		if err := checkDrops(name, *file, args, current.Spec, spec, dropVolume, dropDatabase, dropSecrets); err != nil {
			return err
		}
		changes = specChanges(current.Spec, spec)
		if !c.json {
			if len(changes) == 0 {
				fmt.Fprintf(c.stderr, "%s: spec unchanged; nothing new will roll out. To run a new build, deploy its new image tag.\n", name)
			} else {
				fmt.Fprintf(c.stderr, "%s: changes: %s\n", name, strings.Join(changes, "; "))
			}
		}
	}
	if !c.json && imageTagIsMutable(spec.Image) {
		fmt.Fprintf(c.stderr, "warning: %s has no unique tag; redeploying the same tag does not pull a new build. Tag images with the commit SHA.\n", spec.Image)
	}

	var svc service
	if _, err := cl.DoJSON(http.MethodPut, servicePath(name), spec, &svc); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == "protected" {
			apiErr.Message += " (a protected service only accepts an image tagged with the full 40-character commit SHA " +
				"of a commit on its repository's default branch: get the change merged, wait for CI to push that image, and deploy it)"
		}
		return err
	}
	return c.waitDeploy(cl, name, svc, changes, *timeout, *noWait)
}

func validateSpec(spec *serviceSpec, envs, secs multiFlag) error {
	if spec.Port < 1024 || spec.Port > 65535 {
		return usagef("--port must be between 1024 and 65535, got %d", spec.Port)
	}
	if spec.Size != "small" && spec.Size != "medium" {
		return usagef("--size must be small (64Mi) or medium (256Mi), got %q", spec.Size)
	}
	if strings.ContainsAny(spec.Image, " \t\n") {
		return usagef("invalid --image %q", spec.Image)
	}
	for _, kv := range envs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return usagef("--env takes KEY=VALUE, got %q", kv)
		}
		if err := checkKey(k); err != nil {
			return err
		}
		if spec.Env == nil {
			spec.Env = map[string]string{}
		}
		if _, dup := spec.Env[k]; dup {
			return usagef("--env %s given twice", k)
		}
		spec.Env[k] = v
	}
	for _, s := range secs {
		if strings.Contains(s, "=") {
			return usagef("--secret takes a secret's NAME only; values are set by the owner with 'ap secret set'")
		}
		if err := checkKey(s); err != nil {
			return err
		}
		if slices.Contains(spec.Secrets, s) {
			return usagef("--secret %s given twice", s)
		}
		spec.Secrets = append(spec.Secrets, s)
	}
	if spec.Volume != "" {
		m := volumeRE.FindStringSubmatch(spec.Volume)
		if m == nil {
			return usagef("--volume takes a size such as 512Mi or 1Gi, got %q", spec.Volume)
		}
		n, _ := strconv.Atoi(m[1])
		if (m[2] == "Gi" && n > 5) || (m[2] == "Mi" && n > 5*1024) {
			return usagef("--volume is at most 5Gi, got %s", spec.Volume)
		}
	}
	if spec.HealthPath != "" && !strings.HasPrefix(spec.HealthPath, "/") {
		return usagef("--health-path must start with /, got %q (the path as the service sees it, without /<name>)", spec.HealthPath)
	}
	return nil
}

// parseDrops reads the --drop values: volume, database, secret:KEY.
func parseDrops(drops multiFlag, spec *serviceSpec) (volume, database bool, secrets []string, err error) {
	for _, d := range drops {
		switch {
		case d == "volume":
			if spec.Volume != "" {
				return false, false, nil, usagef("--drop volume contradicts --volume %s", spec.Volume)
			}
			volume = true
		case d == "database":
			if spec.Database {
				return false, false, nil, usagef("--drop database contradicts --database")
			}
			database = true
		case strings.HasPrefix(d, "secret:"):
			k := strings.TrimPrefix(d, "secret:")
			if err := checkKey(k); err != nil {
				return false, false, nil, err
			}
			if slices.Contains(spec.Secrets, k) {
				return false, false, nil, usagef("--drop secret:%s contradicts --secret %s", k, k)
			}
			secrets = append(secrets, k)
		default:
			return false, false, nil, usagef("--drop takes volume, database or secret:KEY, got %q", d)
		}
	}
	return volume, database, secrets, nil
}

// checkDrops refuses a redeploy that would remove the volume, the database
// or a secret reference unless --drop says so. It returns a usage error
// carrying a ready-to-run command that keeps them.
func checkDrops(name, file string, args []string, cur, next serviceSpec, dropVolume, dropDatabase bool, dropSecrets []string) error {
	var lost, keep, drop []string
	var keepYAML []string // the same as keep, as lines of the deploy file
	if cur.Volume != "" && next.Volume == "" && !dropVolume {
		lost = append(lost, fmt.Sprintf("volume %s at /data", cur.Volume))
		keep = append(keep, "--volume", cur.Volume)
		keepYAML = append(keepYAML, "volume: "+cur.Volume)
		drop = append(drop, "--drop volume")
	}
	if cur.Database && !next.Database && !dropDatabase {
		lost = append(lost, "database (DATABASE_URL)")
		keep = append(keep, "--database")
		keepYAML = append(keepYAML, "database: true")
		drop = append(drop, "--drop database")
	}
	for _, s := range cur.Secrets {
		if !slices.Contains(next.Secrets, s) && !slices.Contains(dropSecrets, s) {
			lost = append(lost, "secret "+s)
			keep = append(keep, "--secret", s)
			drop = append(drop, "--drop secret:"+s)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	if file != "" {
		if len(cur.Secrets) > 0 {
			all := slices.Concat(cur.Secrets, next.Secrets)
			sort.Strings(all)
			keepYAML = append(keepYAML, "secrets: ["+strings.Join(slices.Compact(all), ", ")+"]")
		}
		return &usageError{code: "would_drop", msg: fmt.Sprintf(
			"refusing to deploy %s: the running service has %s, and %s leaves them out.\n"+
				"To keep them (the usual case), put in %s:\n\n    %s\n\n"+
				"To remove them on purpose, add: %s",
			name, strings.Join(lost, "; "), file, file, strings.Join(keepYAML, "\n    "), strings.Join(drop, " "))}
	}
	cmdline := append([]string{"ap", "deploy"}, args...)
	cmdline = append(cmdline, keep...)
	return &usageError{code: "would_drop", msg: fmt.Sprintf(
		"refusing to deploy %s: the running service has %s, and this command leaves them out. "+
			"Every deploy sends the whole spec, so leaving a flag out removes it.\n"+
			"To keep them (the usual case), run:\n\n    %s\n\n"+
			"To remove them on purpose, add: %s",
		name, strings.Join(lost, "; "), shellJoin(cmdline), strings.Join(drop, " "))}
}

// specChanges summarises how next differs from cur, without env values.
func specChanges(cur, next serviceSpec) []string {
	var ch []string
	diff := func(field, a, b string) {
		if a != b {
			ch = append(ch, fmt.Sprintf("%s %s -> %s", field, orNone(a), orNone(b)))
		}
	}
	diff("image", cur.Image, next.Image)
	diff("port", strconv.Itoa(cur.Port), strconv.Itoa(next.Port))
	diff("size", orDefault(cur.Size, "small"), orDefault(next.Size, "small"))
	diff("volume", cur.Volume, next.Volume)
	diff("database", strconv.FormatBool(cur.Database), strconv.FormatBool(next.Database))
	diff("sleep", strconv.FormatBool(cur.Sleep), strconv.FormatBool(next.Sleep))
	diff("metrics", strconv.FormatBool(cur.Metrics), strconv.FormatBool(next.Metrics))
	diff("health_path", cur.HealthPath, next.HealthPath)
	diff("public_host", cur.PublicHost, next.PublicHost)
	var added, removed, changed []string
	for k, v := range next.Env {
		if old, ok := cur.Env[k]; !ok {
			added = append(added, k)
		} else if old != v {
			changed = append(changed, k)
		}
	}
	for k := range cur.Env {
		if _, ok := next.Env[k]; !ok {
			removed = append(removed, k)
		}
	}
	listChange := func(what string, keys []string) {
		if len(keys) > 0 {
			sort.Strings(keys)
			ch = append(ch, what+" "+strings.Join(keys, ","))
		}
	}
	listChange("env added", added)
	listChange("env changed", changed)
	listChange("env removed", removed)
	var sAdded, sRemoved []string
	for _, s := range next.Secrets {
		if !slices.Contains(cur.Secrets, s) {
			sAdded = append(sAdded, s)
		}
	}
	for _, s := range cur.Secrets {
		if !slices.Contains(next.Secrets, s) {
			sRemoved = append(sRemoved, s)
		}
	}
	listChange("secrets added", sAdded)
	listChange("secrets removed", sRemoved)
	return ch
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// imageTagIsMutable reports whether ref has no tag or digest, or uses latest.
func imageTagIsMutable(ref string) bool {
	if strings.Contains(ref, "@") {
		return false
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	_, tag, ok := strings.Cut(last, ":")
	return !ok || tag == "latest"
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		if shellSafe.MatchString(a) {
			q[i] = a
		} else {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}

// deployResult is the --json output of deploy and db create.
type deployResult struct {
	Result    string   `json:"result"` // ready | failed | timeout | submitted | unchanged
	Service   service  `json:"service"`
	Changes   []string `json:"changes,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Logs      string   `json:"logs,omitempty"`
	LogSource string   `json:"log_source,omitempty"`
	LogError  string   `json:"log_error,omitempty"`
	Hints     []string `json:"hints,omitempty"`
	Next      []string `json:"next,omitempty"`
	ExitCode  int      `json:"exit_code"`
}

// exitStatus ends a command with a code after its output is already printed.
type exitStatus struct{ code int }

func (e *exitStatus) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// waitDeploy polls the service after a PUT until it is ready or failed, or
// the timeout passes, and reports the outcome.
func (c *cmd) waitDeploy(cl *Client, name string, svc service, changes []string, timeout time.Duration, noWait bool) error {
	res := deployResult{Service: svc, Changes: changes}
	if noWait {
		res.Result = "submitted"
		res.Next = []string{"ap status " + name}
		if c.json {
			c.writeJSON(res)
			return nil
		}
		fmt.Fprintf(c.stderr, "%s: submitted (status %s); not waiting. Check with: ap status %s\n", name, svc.Status, name)
		fmt.Fprintln(c.stdout, svc.URL)
		return nil
	}

	deadline := time.Now().Add(timeout)
	last := svc
	lastShown := ""
	var pollErr error
	for {
		if line := last.Status + ": " + last.Message; !c.json && line != lastShown {
			fmt.Fprintf(c.stderr, "%s: %s", name, last.Status)
			if last.Message != "" {
				fmt.Fprintf(c.stderr, " (%s)", last.Message)
			}
			fmt.Fprintln(c.stderr)
			lastShown = line
		}
		switch last.Status {
		case "ready", "sleeping":
			res.Result, res.Service = "ready", last
			if c.json {
				c.writeJSON(res)
				return nil
			}
			fmt.Fprintf(c.stderr, "%s is ready. Tailnet URL (the service sees paths without the /%s prefix); in-cluster: %s\n",
				name, name, last.InternalURL)
			if last.PublicURL != "" {
				fmt.Fprintf(c.stderr, "public: %s\n", last.PublicURL)
			}
			fmt.Fprintln(c.stdout, last.URL)
			return nil
		case "failed":
			return c.reportFailure(cl, name, last, changes)
		}
		if time.Now().After(deadline) {
			return c.reportTimeout(name, last, changes, timeout, pollErr)
		}
		time.Sleep(min(pollInterval, time.Until(deadline)+time.Millisecond))
		var next service
		if _, err := cl.DoJSON(http.MethodGet, servicePath(name), nil, &next); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests {
				return err
			}
			pollErr = err // transient; keep waiting
			continue
		}
		pollErr = nil
		last = next
	}
}

func (c *cmd) reportTimeout(name string, last service, changes []string, timeout time.Duration, pollErr error) error {
	res := deployResult{Result: "timeout", Service: last, Changes: changes, Reason: last.Message, ExitCode: ExitTimeout,
		Next: []string{"ap status " + name, "ap logs " + name}}
	if pollErr != nil {
		res.Hints = append(res.Hints, "the last status check failed: "+pollErr.Error())
	}
	if last.Status == "pending" {
		res.Hints = append(res.Hints, "pending means Flux has not applied the new spec yet; this is usually a slow sync, not a problem with the service")
	}
	if c.json {
		c.writeJSON(res)
		return &exitStatus{ExitTimeout}
	}
	w := c.stderr
	fmt.Fprintf(w, "ap: timed out after %s waiting for %s to become ready.\n", timeout, name)
	fmt.Fprintf(w, "last status: %s", last.Status)
	if last.Message != "" {
		fmt.Fprintf(w, ": %s", last.Message)
	}
	fmt.Fprintln(w)
	for _, h := range res.Hints {
		fmt.Fprintf(w, "note: %s\n", h)
	}
	fmt.Fprintf(w, "This is not a failure: the deploy was accepted and may still finish. Do not redeploy because of a timeout. Check again with:\n\n"+
		"    ap status %s\n    ap logs %s\n", name, name)
	return &exitStatus{ExitTimeout}
}

// failureKind classifies a failed status message for hints.
func failureKind(msg string) string {
	m := strings.ToLower(msg)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(m, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("pull", "errimage", "manifest unknown", "image not found", "invalidimagename"):
		return "image"
	case has("oomkilled", "out of memory", "oom"):
		return "oom"
	case has("quota"):
		return "quota"
	case has("crash", "back-off restarting", "exit code", "exited"):
		return "crash"
	case has("readiness", "liveness", "probe", "unhealthy"):
		return "probe"
	case has("helm", "install", "upgrade", "values", "schema", "release"):
		return "release"
	}
	return "other"
}

func failureHints(kind, name string, spec serviceSpec) []string {
	switch kind {
	case "image":
		return []string{
			"The cluster could not pull " + spec.Image + ". Images are built by GitHub Actions, never on the cluster: check the workflow run for that commit finished and pushed exactly this tag (gh run list; gh run view <id>), and that the tag is spelled right.",
			"Then deploy again with the same flags.",
		}
	case "oom":
		return []string{
			fmt.Sprintf("The container was killed for exceeding its memory limit (size %s: small is 64Mi, medium 256Mi). Reduce memory use, or redeploy with --size medium.", orDefault(spec.Size, "small")),
		}
	case "quota":
		return []string{
			"The services namespace's 1Gi memory quota is full. Use --size small if you asked for medium, or ask the owner to remove a service they no longer need (ap status lists them). Do not remove other agents' services.",
		}
	case "crash":
		return []string{
			"The container exits after starting; the log lines above say why. Common causes: a required env var or secret not passed (--env, --secret), a failing DATABASE_URL connection, writing outside /data and /tmp (the root filesystem is read-only), or listening on a port other than --port.",
			"Reproduce locally with the same env, fix it, push, wait for CI to build the new tag, and redeploy with that tag.",
		}
	case "probe":
		return []string{
			fmt.Sprintf("The health check fails. The process must listen on 0.0.0.0:%d (not 127.0.0.1), and --health-path (%s) must return 2xx quickly without auth. Paths are as the service sees them: without the /%s prefix.", spec.Port, orNone(spec.HealthPath), name),
		}
	case "release":
		return []string{
			"The release itself failed (chart or Flux), before or while starting the pod. If the message points at a flag you passed, fix it and redeploy; otherwise it is a platform problem: report the message to the owner with ap notify and stop.",
		}
	}
	return []string{
		"Read the reason and the log lines above. ap logs " + name + " --previous shows the previous container after a crash.",
		"Fix the cause, push a new image tag, and redeploy.",
	}
}

func (c *cmd) reportFailure(cl *Client, name string, last service, changes []string) error {
	kind := failureKind(last.Message)
	res := deployResult{Result: "failed", Service: last, Changes: changes, Reason: last.Message, ExitCode: ExitDeployFailed,
		Hints: failureHints(kind, name, last.Spec)}

	if kind != "image" {
		// After a crash the useful output is in the previous container.
		tries := []bool{false}
		if kind == "crash" || kind == "oom" {
			tries = []bool{true, false}
		}
		for _, previous := range tries {
			q := url.Values{"tail": {strconv.Itoa(failureLogLines)}}
			src := "ap logs " + name + " --tail " + strconv.Itoa(failureLogLines)
			if previous {
				q.Set("previous", "true")
				src += " --previous"
			}
			data, err := cl.Do(http.MethodGet, servicePath(name)+"/logs?"+q.Encode(), nil)
			if err != nil {
				res.LogError = err.Error()
				continue
			}
			if strings.TrimSpace(string(data)) == "" {
				continue
			}
			res.Logs, res.LogSource, res.LogError = string(data), src, ""
			break
		}
		res.Next = append(res.Next, "ap logs "+name+" --tail 500", "ap logs "+name+" --previous")
	}
	res.Next = append(res.Next, "ap status "+name)

	if c.json {
		c.writeJSON(res)
		return &exitStatus{ExitDeployFailed}
	}
	w := c.stderr
	fmt.Fprintf(w, "ap: deploy of %s failed (status: failed)\n", name)
	fmt.Fprintf(w, "reason: %s\n", orDefault(last.Message, "(the gateway gave no reason)"))
	fmt.Fprintf(w, "image:  %s\n", last.Spec.Image)
	switch {
	case res.Logs != "":
		fmt.Fprintf(w, "\n--- last log lines (%s) ---\n%s", res.LogSource, res.Logs)
		if !strings.HasSuffix(res.Logs, "\n") {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, "---")
	case kind == "image":
		fmt.Fprintln(w, "\nno logs: the container never started.")
	case res.LogError != "":
		fmt.Fprintf(w, "\nno logs: %s\n", res.LogError)
	default:
		fmt.Fprintln(w, "\nno logs: the container wrote nothing.")
	}
	fmt.Fprintln(w, "\nwhat to try:")
	for _, h := range res.Hints {
		fmt.Fprintf(w, "  - %s\n", h)
	}
	fmt.Fprintf(w, "more: %s\n", strings.Join(res.Next, " ; "))
	return &exitStatus{ExitDeployFailed}
}

func (c *cmd) status(args []string) error {
	pos, err := c.parse(c.flags("status"), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("usage: ap status [<name>]")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		data, err := cl.Do(http.MethodGet, "/v1/services", nil)
		if err != nil {
			return err
		}
		if c.json {
			c.writeRaw(data)
			return nil
		}
		var ss []service
		if err := decodeList(data, "services", &ss); err != nil {
			return err
		}
		if len(ss) == 0 {
			fmt.Fprintln(c.stdout, "no services")
			return nil
		}
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tSTATUS\tOWNER\tIMAGE\tURL\tMESSAGE")
		for _, s := range ss {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.Status, s.Owner, s.Spec.Image, s.URL, s.Message)
		}
		return tw.Flush()
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	var s service
	data, err := cl.DoJSON(http.MethodGet, servicePath(pos[0]), nil, &s)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	c.printService(s)
	return nil
}

func (c *cmd) printService(s service) {
	w := tabwriter.NewWriter(c.stdout, 0, 4, 1, ' ', 0)
	row := func(k, v string) {
		if v != "" {
			fmt.Fprintf(w, "%s:\t%s\n", k, v)
		}
	}
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return ""
	}
	row("name", s.Name)
	row("status", s.Status)
	row("message", s.Message)
	row("url", s.URL)
	row("public", s.PublicURL)
	row("internal", s.InternalURL)
	row("image", s.Spec.Image)
	row("port", strconv.Itoa(s.Spec.Port))
	row("size", orDefault(s.Spec.Size, "small"))
	row("volume", s.Spec.Volume)
	row("database", yes(s.Spec.Database))
	row("secrets", strings.Join(s.Spec.Secrets, ", "))
	keys := make([]string, 0, len(s.Spec.Env))
	for k := range s.Spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	row("env", strings.Join(keys, ", "))
	row("health_path", s.Spec.HealthPath)
	row("sleep", yes(s.Spec.Sleep))
	row("metrics", yes(s.Spec.Metrics))
	row("protected", yes(s.Protected))
	row("owner", s.Owner)
	row("updated", s.UpdatedAt)
	w.Flush()
}

func (c *cmd) logs(args []string) error {
	fs := c.flags("logs")
	tail := fs.Int("tail", 200, "")
	since := fs.String("since", "", "")
	previous := fs.Bool("previous", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs("logs", pos, "name"); err != nil {
		return err
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	if *tail < 1 || *tail > 5000 {
		return usagef("--tail must be between 1 and 5000, got %d", *tail)
	}
	q := url.Values{"tail": {strconv.Itoa(*tail)}}
	if *since != "" {
		if d, err := time.ParseDuration(*since); err != nil || d <= 0 {
			return usagef("--since takes a duration such as 10m or 2h, got %q", *since)
		}
		q.Set("since", *since)
	}
	if *previous {
		q.Set("previous", "true")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, servicePath(pos[0])+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeJSON(map[string]any{"name": pos[0], "previous": *previous, "logs": string(data)})
		return nil
	}
	_, err = c.stdout.Write(data)
	return err
}

func (c *cmd) serviceRm(args []string) error {
	fs := c.flags("service rm")
	purge := fs.Bool("purge", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs("service rm", pos, "name"); err != nil {
		return err
	}
	name := pos[0]
	if err := checkServiceName(name); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	path := servicePath(name)
	if *purge {
		path += "?purge=true"
	}
	data, err := cl.Do(http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	if *purge {
		fmt.Fprintf(c.stdout, "removed service %s and purged its volume, database and secrets\n", name)
	} else {
		fmt.Fprintf(c.stdout, "removed service %s; its volume, database and secrets are kept "+
			"(deploying %s again reattaches them; only the owner can delete them: ap service rm %s --purge)\n", name, name, name)
	}
	return nil
}

// dbCreate sets database: true on an existing service and redeploys it,
// keeping every other field of the current spec, including ones this CLI
// does not know about.
func (c *cmd) dbCreate(args []string) error {
	fs := c.flags("db create")
	timeout := fs.Duration("timeout", 3*time.Minute, "")
	noWait := fs.Bool("no-wait", false, "")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs("db create", pos, "name"); err != nil {
		return err
	}
	name := pos[0]
	if err := checkServiceName(name); err != nil {
		return err
	}
	if *timeout <= 0 {
		return usagef("--timeout must be positive, e.g. 3m")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, servicePath(name), nil)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			apiErr.Message = fmt.Sprintf("service %s does not exist; deploy it first, or deploy it with --database", name)
		}
		return err
	}
	var raw struct {
		Spec map[string]json.RawMessage `json:"spec"`
	}
	var cur service
	if err := json.Unmarshal(data, &raw); err != nil || raw.Spec == nil {
		return fmt.Errorf("unexpected gateway response: no spec for %s", name)
	}
	if err := json.Unmarshal(data, &cur); err != nil {
		return fmt.Errorf("unexpected gateway response: %w", err)
	}
	if cur.Spec.Database {
		if c.json {
			c.writeJSON(deployResult{Result: "unchanged", Service: cur})
			return nil
		}
		fmt.Fprintf(c.stdout, "%s already has a database; DATABASE_URL is set in its environment\n", name)
		return nil
	}
	raw.Spec["database"] = json.RawMessage("true")
	var svc service
	if _, err := cl.DoJSON(http.MethodPut, servicePath(name), raw.Spec, &svc); err != nil {
		return err
	}
	return c.waitDeploy(cl, name, svc, []string{"database false -> true"}, *timeout, *noWait)
}
