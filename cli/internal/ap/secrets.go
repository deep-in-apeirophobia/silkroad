package ap

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"text/tabwriter"
)

// maxSecretBytes is the gateway's limit on a secret value.
const maxSecretBytes = 64 << 10

var repoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func secretPath(service, key string) string {
	return servicePath(service) + "/secrets/" + url.PathEscape(key)
}

// secretArgs parses `<service> <KEY>`. It never echoes extra arguments: they
// may be the secret value.
func (c *cmd) secretArgs(name string, args []string) (string, string, error) {
	pos, err := c.parse(c.flags(name), args)
	if err != nil {
		var uErr *usageError
		if errors.As(err, &uErr) && name == "secret set" {
			// The flag error may quote the value (e.g. --value=...).
			return "", "", usagef("usage: ap %s <service> <KEY>; the value is read from stdin or a prompt", name)
		}
		return "", "", err
	}
	if len(pos) > 2 && name == "secret set" {
		return "", "", usagef("refusing a secret value on the command line: arguments are saved in shell history " +
			"and visible in the process list. Run 'ap secret set <service> <KEY>' and type the value at the prompt, " +
			"or pipe it in: 'pass show stripe | ap secret set <service> <KEY>'. If you already typed it, " +
			"treat it as exposed: rotate it, and clear it from your shell history")
	}
	if len(pos) != 2 {
		return "", "", usagef("usage: ap %s <service> <KEY>", name)
	}
	if err := checkServiceName(pos[0]); err != nil {
		return "", "", err
	}
	if strings.Contains(pos[1], "=") {
		return "", "", usagef("refusing KEY=VALUE: a secret value must not be passed as an argument. " +
			"Pass the key alone and give the value on stdin or at the prompt; if the value was real, rotate it")
	}
	if err := checkKey(pos[1]); err != nil {
		return "", "", err
	}
	return pos[0], pos[1], nil
}

func (c *cmd) secretSet(args []string) error {
	svc, key, err := c.secretArgs("secret set", args)
	if err != nil {
		return err
	}
	value, err := c.readSecret(key)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	resp, err := cl.Stream(http.MethodPut, secretPath(svc, key), bytes.NewReader(value), int64(len(value)), "application/octet-stream")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if c.json {
		c.writeJSON(map[string]any{"ok": true, "service": svc, "key": key, "bytes": len(value)})
		return nil
	}
	fmt.Fprintf(c.stdout, "set secret %s for %s (%d bytes); a running service restarts to pick it up\n", key, svc, len(value))
	return nil
}

// readSecret reads the value from a hidden terminal prompt, or from stdin
// when it is not a terminal. One trailing newline is removed.
func (c *cmd) readSecret(key string) ([]byte, error) {
	var (
		data []byte
		err  error
	)
	if f, ok := c.stdin.(*os.File); ok && isTerminal(f) {
		data, err = c.promptHidden(f, key)
		if err == nil {
			err = checkPromptLength(data)
		}
	} else {
		// One byte more than the largest value plus CRLF, so input that
		// runs over is refused instead of stored cut short.
		data, err = io.ReadAll(io.LimitReader(c.stdin, maxSecretBytes+3))
		if err != nil {
			return nil, fmt.Errorf("reading the value from stdin: %w", err)
		}
		if len(data) > maxSecretBytes+2 {
			return nil, usagef("the value is over the 64 KiB limit")
		}
	}
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSuffix(data, []byte("\n"))
	data = bytes.TrimSuffix(data, []byte("\r"))
	if len(data) > maxSecretBytes {
		return nil, usagef("the value is over the 64 KiB limit")
	}
	if len(data) == 0 {
		return nil, usagef("empty value: type it at the prompt or pipe it on stdin")
	}
	return data, nil
}

// maxPromptBytes is the longest value accepted from a terminal prompt. A
// terminal in line mode silently cuts a longer line (at 4095 bytes on Linux,
// 1024 on macOS), so anything that may have been cut is refused.
const maxPromptBytes = 1022

func checkPromptLength(line []byte) error {
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) > maxPromptBytes {
		return usagef("too long for a terminal prompt; pipe the value on stdin")
	}
	return nil
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// promptHidden turns terminal echo off with stty (no cgo, no dependencies),
// reads one line and restores the terminal, also on Ctrl-C. It never falls
// back to an echoing prompt.
func (c *cmd) promptHidden(tty *os.File, key string) ([]byte, error) {
	stty := func(args ...string) (string, error) {
		cmd := exec.Command("stty", args...)
		cmd.Stdin = tty
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	saved, err := stty("-g")
	if err != nil {
		return nil, localf("cannot hide input on this terminal (stty: %v); pipe the value on stdin instead", err)
	}
	if _, err := stty("-echo"); err != nil {
		return nil, localf("cannot hide input on this terminal (stty: %v); pipe the value on stdin instead", err)
	}
	restore := func() { _, _ = stty(saved) }
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			restore()
			fmt.Fprintln(c.stderr)
			os.Exit(130)
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(sig)
		close(done)
		restore()
		fmt.Fprintln(c.stderr)
	}()
	fmt.Fprintf(c.stderr, "Value for %s (input hidden): ", key)
	line, err := bufio.NewReaderSize(tty, maxSecretBytes+2).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("reading the value: %w", err)
	}
	return line, nil
}

func (c *cmd) secretRm(args []string) error {
	svc, key, err := c.secretArgs("secret rm", args)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodDelete, secretPath(svc, key), nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "deleted secret %s for %s\n", key, svc)
	return nil
}

func (c *cmd) secretList(args []string) error {
	pos, err := c.parse(c.flags("secret list"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("secret list", pos, "service"); err != nil {
		return err
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodGet, servicePath(pos[0])+"/secrets", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	var keys []string
	if err := decodeList(data, "secrets", &keys); err != nil {
		return err
	}
	if len(keys) == 0 {
		fmt.Fprintf(c.stdout, "no secrets set for %s\n", pos[0])
		return nil
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	for _, k := range keys {
		fmt.Fprintln(tw, k)
	}
	return tw.Flush()
}

func (c *cmd) protect(args []string, on bool) error {
	name := "unprotect"
	method := http.MethodDelete
	if on {
		name, method = "protect", http.MethodPost
	}
	pos, err := c.parse(c.flags(name), args)
	if err != nil {
		return err
	}
	if err := exactArgs(name, pos, "service"); err != nil {
		return err
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(method, servicePath(pos[0])+"/protect", nil)
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	if on {
		fmt.Fprintf(c.stdout, "protected %s: it now accepts only images tagged with a default-branch commit SHA "+
			"(needs a repo on record: ap service repo %s <owner/name>)\n", pos[0], pos[0])
	} else {
		fmt.Fprintf(c.stdout, "unprotected %s: any allowed image is deployable\n", pos[0])
	}
	return nil
}

func (c *cmd) serviceRepo(args []string) error {
	pos, err := c.parse(c.flags("service repo"), args)
	if err != nil {
		return err
	}
	if err := exactArgs("service repo", pos, "service", "owner/name"); err != nil {
		return err
	}
	if err := checkServiceName(pos[0]); err != nil {
		return err
	}
	if !repoRE.MatchString(pos[1]) {
		return usagef("repository must be owner/name, got %q", pos[1])
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	data, err := cl.Do(http.MethodPut, servicePath(pos[0])+"/repo", map[string]string{"repo": pos[1]})
	if err != nil {
		return err
	}
	if c.json {
		c.writeRaw(data)
		return nil
	}
	fmt.Fprintf(c.stdout, "%s builds from %s\n", pos[0], pos[1])
	return nil
}
