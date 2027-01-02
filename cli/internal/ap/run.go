// Package ap implements the ap command-line tool.
package ap

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Exit codes. Agents branch on these, so they are part of the CLI's contract
// and documented in skill/ap/SKILL.md.
const (
	ExitOK        = 0
	ExitError     = 1 // network, server or unexpected errors; may be retried
	ExitUsage     = 2 // bad command line; fix the invocation
	ExitAuth      = 3 // no credentials, or the gateway rejected them (401)
	ExitForbidden = 4 // 403 or owner action required; do not retry
	// ExitDeployFailed (5) and ExitTimeout (6) are in services.go.
)

const usageText = `ap: agent-platform CLI

Agent commands:
  ap notify [flags] [body...]      send a message (to the owner by default);
                                   body from args, or stdin if none
      --channel telegram|email     default: the owner's default channel
      --to RECIPIENT               owner (default), telegram:<chat_id>, email:<addr>
      --subject TEXT               email subject
      --thread-url URL             deep link to your T3 thread
      --idempotency-key KEY        retries with the same key send once
  ap whoami                        show your identity and grants
  ap message status <id>           show a sent message's delivery status

  ap publish <dir|file> [flags]    publish a static site to the tailnet; prints its URL
      --name NAME                  page name; pass one (defaults to the dir or file
                                   name, but generic ones like dist are refused)
      --ttl-days N                 expire after N days, 1-30 (default 30)
  ap page list                     list your pages
  ap page show <name>              show one page
  ap page rm <name>                delete a page

  ap share <page> --conversation <id> [--ttl-days N | --app NAME [--replace]]
                                   public link, 1-7 days, for the person of a Telegram
                                   inbox conversation; the page name must start with
                                   <id>-; --app: their own NAME.<user id>.<shares
                                   domain> instead, which stays; --replace: also when
                                   another of their pages is there

  ap artifact put <file|-> [<key>] store a file (stdin with -; key defaults to the file name)
  ap artifact get <key> [-o PATH]  fetch a file (default ./<base name>; -o DIR writes
                                   into DIR; -o - for stdout)
  ap artifact ls [<prefix>]        list your artifacts
  ap artifact rm <key>             delete an artifact

  ap deploy [-f FILE] [--image REF]
                                   deploy what ap.yaml (or FILE) describes: name,
                                   image, port and the flags below with _ for -.
                                   An image without a tag gets the checked-out commit
  ap deploy <name> --image REF --port N [flags]
                                   create or update a service and wait until it is
                                   ready or failed. The flags are the whole spec: one
                                   left out is reset (volume, database and secrets
                                   are refused unless --drop names them)
      --size small|medium          memory limit 64Mi (default) or 256Mi
      --env KEY=VALUE              plain env var; repeatable
      --secret KEY                 owner-set secret to inject as env; repeatable
      --volume SIZE                persistent volume at /data, up to 5Gi
      --database                   own Postgres database, as DATABASE_URL
      --sleep                      may sleep when idle (takes effect later)
      --metrics                    scrape /metrics on --port
      --public-host HOST           also serve https://HOST/ on the internet, once the
                                   owner approves it (ap expose)
      --health-path PATH           HTTP readiness/liveness path (default: TCP check)
      --drop volume|database|secret:KEY
                                   remove one of those on purpose; repeatable
      --timeout DURATION           how long to wait (default 3m)
      --no-wait                    submit and return
  ap status [<name>]               list your services, or show one
  ap logs <name> [--tail N] [--since 10m] [--previous]
                                   the service's log (--previous: the crashed container)
  ap service rm <name>             remove a service (volume, database, secrets kept)
  ap db create <name> [--timeout D] [--no-wait]
                                   give an existing service a database and redeploy it
  ap secret list <service>         names of the secrets set for a service

  ap github token <owner/repo>     print a GitHub token for one repository (contents
                                   and pull requests, 1 hour); do not save it
  ap github token --owner <owner>  the same for every repository of an owner the
                                   gateway covers with owner/* (what T3 Code uses)
  ap github credential <operation> git credential helper for https://github.com
                                   (needs credential.useHttpPath; see docs/github-app.md)

  ap inbox run [--t3 PATH] [--claude PATH]
                                   move Telegram inbox messages into T3 threads
                                   (cluster-untrusted only; see docs/inbox.md)

Owner commands (admin key required):
  ap share <page> [--ttl-days N] [--slug NAME [--permanent [--subdomain]]] [--user USER | --download]
                                   public link for this generation, 1-30 days (default 7);
                                   --slug: share.<domain>/NAME/ instead of a signed token,
                                   indexable and listed in the share host's sitemap;
                                   --permanent: never expires, outlives the page's TTL;
                                   a republish gives it 7 days on the old version;
                                   --subdomain: NAME.<shares domain> as its own origin,
                                   for installable and offline apps (service workers);
                                   --download: adding ?__zip_download to the link downloads
                                   the whole page as a zip, unlinked files included
                                   --user: for a person the owner added, either an app at
                                   NAME.<user id>.<shares domain> (with the three flags
                                   above) or a link for at most 7 days. Agents of a shared
                                   environment may run it: the user is asked in Telegram
  ap user add <user> [--telegram ID] [--name NAME]
                                   let telegram:<id> or bluesky:did:plc:<id> write to
                                   agents through the Telegram bot and have apps;
                                   --telegram: a Bluesky user's own Telegram account
  ap user list
  ap user rm <user>                stop both, and take their apps and links down
  ap share list [<page>]           list active links and IDs
  ap share revoke <share-id>       disable a public link
  ap inbox users                   list people, requests, and queued and running work
  ap inbox pause | resume          stop or restart handing out messages
  ap identity create <name> [--kind agent|admin|ci]
  ap identity list
  ap identity revoke <name>
  ap grant add <identity> --channel CHANNEL --to RECIPIENT
  ap grant list [--identity NAME]
  ap grant remove <identity> --channel CHANNEL --to RECIPIENT
  ap page pin <name>               keep a page past its expiry
  ap page unpin <name>             let a pinned page expire again
  ap secret set <service> <KEY>    set a secret; the value is read from stdin or a
                                   hidden prompt, never from an argument
  ap secret rm <service> <KEY>     delete a secret
  ap protect <service>             accept only default-branch images
  ap unprotect <service>
  ap service repo <service> <owner/name>
                                   record the GitHub repo a protected service builds from
  ap expose <service> --host HOST --repo <owner/name>
                                   let a service be public at HOST, with images built
                                   from that repo's default branch
  ap unexpose <service>            take a service off the internet
  ap service rm <name> --purge     remove a service and delete its volume, database
                                   and secrets
  ap pds user create <name> --email ADDR --telegram-id N [--timeout D]
                                   make a PDS account that signs in with codes from the
                                   Telegram bot: prints a link for that Telegram user,
                                   waits until they open it, then creates the account.
                                   Run it again to continue one that stopped
  ap pds user link <handle> --telegram-id N [--timeout D]
                                   the same for an account that exists
  ap pds user unlink <handle|DID>  stop codes for an account (lost or stolen Telegram)
  ap pds user list

Every command accepts --json for machine-readable output.

Environment:
  AP_GATEWAY_URL    gateway URL (default ` + DefaultGatewayURL + `)
  AP_API_KEY        API key, used outside the cluster
  AP_SA_TOKEN_FILE  ServiceAccount token file (default ` + DefaultSATokenFile + `)
  AP_PDS_URL        PDS for ap pds user create and link (default ` + defaultPDSURL + `)
  PDS_ADMIN_PASSWORD
                    its admin password; read with kubectl when not set
  AP_CONFIG_FILE    config file (default ~/.config/agent-platform/ap.env): lines
                    AP_GATEWAY_URL=... and AP_API_KEY=..., used when the
                    environment does not set them; mode 0600

Exit codes: 0 ok, 1 error, 2 usage, 3 authentication, 4 permission denied
(owner action required; do not retry), 5 deployed service failed (fix it and
redeploy), 6 timed out waiting for a deploy (not a failure; check ap status).
`

type usageError struct {
	msg  string
	code string // reported code; "usage" when empty
}

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{msg: fmt.Sprintf(format, a...)} }

// localError is a failure on this machine (reading the files to publish,
// writing a download) after the command line was accepted. Retrying the same
// command will not help until something local changes.
type localError struct{ err error }

func (e *localError) Error() string { return e.err.Error() }
func (e *localError) Unwrap() error { return e.err }

func localf(format string, a ...any) error { return &localError{fmt.Errorf(format, a...)} }

// errHelp signals that help was printed and the command should exit 0.
var errHelp = errors.New("help requested")

type cmd struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
	httpClient     *http.Client
	json           bool
	// stdoutIsData is set when stdout carries a download or a credential, so --json errors
	// are written to stderr instead.
	stdoutIsData bool
	inboxTiming  *inboxTiming // tests only
}

// Run executes ap with args (excluding the program name) and returns the
// process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	return run(args, &cmd{stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv})
}

func run(args []string, c *cmd) int {
	// Accept --json before the command name too.
	for len(args) > 0 && (args[0] == "--json" || args[0] == "-json") {
		c.json = true
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usageText)
		return ExitUsage
	}
	var err error
	switch name, rest := args[0], args[1:]; name {
	case "notify":
		err = c.notify(rest)
	case "whoami":
		err = c.whoami(rest)
	case "message":
		err = c.sub("message", rest, map[string]func([]string) error{"status": c.messageStatus})
	case "identity":
		err = c.sub("identity", rest, map[string]func([]string) error{
			"create": c.identityCreate, "list": c.identityList, "revoke": c.identityRevoke,
		})
	case "grant":
		err = c.sub("grant", rest, map[string]func([]string) error{
			"add": c.grantAdd, "list": c.grantList, "remove": c.grantRemove,
		})
	case "publish":
		err = c.publish(rest)
	case "share":
		err = c.share(rest)
	case "user":
		err = c.sub("user", rest, map[string]func([]string) error{
			"add": c.userAdd, "list": c.userList, "ls": c.userList, "rm": c.userRm,
		})
	case "page":
		err = c.sub("page", rest, map[string]func([]string) error{
			"list": c.pageList, "ls": c.pageList, "show": c.pageShow, "rm": c.pageRm,
			"pin": c.pagePin, "unpin": c.pageUnpin,
		})
	case "artifact":
		err = c.sub("artifact", rest, map[string]func([]string) error{
			"put": c.artifactPut, "get": c.artifactGet, "ls": c.artifactLs, "list": c.artifactLs, "rm": c.artifactRm,
		})
	case "deploy":
		err = c.deploy(rest)
	case "status":
		err = c.status(rest)
	case "logs":
		err = c.logs(rest)
	case "service":
		err = c.sub("service", rest, map[string]func([]string) error{"rm": c.serviceRm, "repo": c.serviceRepo})
	case "db":
		err = c.sub("db", rest, map[string]func([]string) error{"create": c.dbCreate})
	case "secret":
		err = c.sub("secret", rest, map[string]func([]string) error{
			"set": c.secretSet, "rm": c.secretRm, "list": c.secretList, "ls": c.secretList,
		})
	case "inbox":
		err = c.sub("inbox", rest, map[string]func([]string) error{
			"users": c.inboxUsers, "pause": c.inboxPause, "resume": c.inboxResume, "run": c.inboxRun,
		})
	case "github":
		err = c.sub("github", rest, map[string]func([]string) error{
			"token": c.githubTokenCmd, "credential": c.githubCredential,
		})
	case "pds":
		err = c.sub("pds", rest, map[string]func([]string) error{"user": c.pdsUser})
	case "protect":
		err = c.protect(rest, true)
	case "unprotect":
		err = c.protect(rest, false)
	case "expose":
		err = c.expose(rest)
	case "unexpose":
		err = c.unexpose(rest)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usageText)
		return ExitOK
	default:
		err = usagef("unknown command %q (run 'ap help')", name)
	}
	return c.report(err)
}

func (c *cmd) sub(group string, args []string, subs map[string]func([]string) error) error {
	for len(args) > 0 && (args[0] == "--json" || args[0] == "-json") {
		c.json = true
		args = args[1:]
	}
	if len(args) == 0 {
		return usagef("ap %s needs a subcommand (run 'ap help')", group)
	}
	f, ok := subs[args[0]]
	if !ok {
		return usagef("unknown command 'ap %s %s' (run 'ap help')", group, args[0])
	}
	return f(args[1:])
}

// report prints err (if any) in the selected format and maps it to an exit code.
func (c *cmd) report(err error) int {
	if err == nil || errors.Is(err, errHelp) {
		return ExitOK
	}
	var xErr *exitStatus
	if errors.As(err, &xErr) {
		return xErr.code // the command already printed its outcome
	}

	var (
		apiErr *APIError
		uErr   *usageError
		cErr   *configError
		lErr   *localError
		out    = struct {
			Error struct {
				Code          string `json:"code"`
				Message       string `json:"message"`
				Status        int    `json:"status,omitempty"`
				OwnerCommand  string `json:"owner_command,omitempty"`
				OwnerNotified *bool  `json:"owner_notified,omitempty"`
				Retryable     bool   `json:"retryable"`
			} `json:"error"`
			ExitCode int `json:"exit_code"`
		}{}
	)
	e := &out.Error
	switch {
	case errors.As(err, &apiErr):
		e.Code, e.Message, e.Status, e.OwnerCommand = apiErr.Code, apiErr.Message, apiErr.Status, apiErr.OwnerCommand
		if apiErr.OwnerCommand != "" {
			// owner_notified accompanies owner_command; if a gateway omits
			// it, assume the documented default of a queued notice.
			notified := apiErr.OwnerNotified == nil || *apiErr.OwnerNotified
			e.OwnerNotified = &notified
		}
		switch {
		case apiErr.OwnerCommand != "" || apiErr.Status == http.StatusForbidden:
			out.ExitCode = ExitForbidden
		case apiErr.Status == http.StatusUnauthorized:
			out.ExitCode = ExitAuth
		default:
			out.ExitCode = ExitError
			e.Retryable = apiErr.Status >= 500 || apiErr.Status == http.StatusTooManyRequests
		}
	case errors.As(err, &uErr):
		e.Code, e.Message, out.ExitCode = orDefault(uErr.code, "usage"), uErr.msg, ExitUsage
	case errors.As(err, &cErr):
		e.Code, e.Message, out.ExitCode = "no_credentials", cErr.msg, ExitAuth
	case errors.As(err, &lErr):
		e.Code, e.Message, out.ExitCode = "local_error", err.Error(), ExitError
	default:
		e.Code, e.Message, out.ExitCode, e.Retryable = "error", err.Error(), ExitError, true
	}

	if c.json {
		if c.stdoutIsData {
			enc := json.NewEncoder(c.stderr)
			enc.SetIndent("", "  ")
			_ = enc.Encode(out)
		} else {
			c.writeJSON(out)
		}
		return out.ExitCode
	}

	w := c.stderr
	switch {
	case e.OwnerCommand != "":
		fmt.Fprintf(w, "ap: permission denied: %s: %s\n", e.Code, e.Message)
		fmt.Fprintf(w, "The owner must run this command:\n\n    %s\n\n", e.OwnerCommand)
		if *e.OwnerNotified {
			fmt.Fprintln(w, "The owner has been notified with this command. Do not retry; tell your user it is waiting on the owner.")
		} else {
			fmt.Fprintln(w, "The owner has NOT been notified. Do not retry; pass this command on to your user or the owner yourself.")
		}
	case out.ExitCode == ExitForbidden:
		fmt.Fprintf(w, "ap: permission denied: %s: %s\n", e.Code, e.Message)
		fmt.Fprintln(w, "Retrying will not help. Ask the owner if you need this permission.")
	case apiErr != nil && out.ExitCode == ExitAuth:
		fmt.Fprintf(w, "ap: authentication failed: %s: %s\n", e.Code, e.Message)
		fmt.Fprintln(w, "The gateway rejected the credential (AP_API_KEY or ServiceAccount token). Check it; do not retry with the same one.")
	case apiErr != nil:
		fmt.Fprintf(w, "ap: gateway error: %s\n", apiErr.Error())
	case uErr != nil:
		fmt.Fprintf(w, "ap: %s\n", e.Message)
	default:
		fmt.Fprintf(w, "ap: %s\n", e.Message)
	}
	return out.ExitCode
}

func (c *cmd) writeJSON(v any) {
	enc := json.NewEncoder(c.stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// writeRaw prints a gateway response body in --json mode, normalised to
// indented JSON. An empty body (e.g. 204) prints {"ok": true}.
func (c *cmd) writeRaw(data []byte) {
	var v any
	if len(strings.TrimSpace(string(data))) == 0 || json.Unmarshal(data, &v) != nil {
		v = map[string]bool{"ok": true}
	}
	c.writeJSON(v)
}

// flags returns a FlagSet with --json registered.
func (c *cmd) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&c.json, "json", c.json, "print machine-readable JSON")
	return fs
}

// parse parses flags that may appear before, between or after positional
// arguments. Everything after a literal "--" is positional.
func (c *cmd) parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(c.stdout, usageText)
				return nil, errHelp
			}
			return nil, &usageError{msg: err.Error()}
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		pos, args = append(pos, rest[0]), rest[1:]
	}
	return append(pos, tail...), nil
}

func (c *cmd) client() (*Client, error) {
	cfg, err := LoadConfig(c.getenv)
	if err != nil {
		return nil, err
	}
	return NewClient(cfg, c.httpClient), nil
}

func exactArgs(cmdName string, pos []string, names ...string) error {
	if len(pos) != len(names) {
		return usagef("usage: ap %s <%s>", cmdName, strings.Join(names, "> <"))
	}
	return nil
}
