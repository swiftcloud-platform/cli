package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"cloud/internal/api"
	"cloud/internal/auth"
	"cloud/internal/config"
	"cloud/internal/termsafe"
	"cloud/internal/version"
	"cloud/internal/wait"
)

/*
Shared plumbing for commands: building an authenticated client from the
resolved configuration and stored credential, turning platform errors into
sentences and exit codes, confirming destructive actions, and waiting on a
resource until its status is terminal.
*/

// AuthError marks "not signed in / token rejected" so main can exit 3.
type AuthError struct{ Err error }

func (e *AuthError) Error() string { return e.Err.Error() }
func (e *AuthError) Unwrap() error { return e.Err }

// credentialStore is where the current context's credential lives.
func credentialStore() (*auth.Store, error) {
	dir, err := config.Dir(os.Getenv)
	if err != nil {
		return nil, err
	}
	return &auth.Store{Dir: dir, Env: os.Getenv, Warn: func(m string) {
		fmt.Fprintln(rootCmd.ErrOrStderr(), termsafe.String(m))
	}}, nil
}

// envTokenWarned makes the CLOUD_TOKEN warning once per run; the root
// pre-run resets it.
var envTokenWarned bool

// warnEnvTokenHost says so on stderr when CLOUD_TOKEN is about to be sent to
// an API other than the compiled-in default. CLOUD_TOKEN is the CI path, and
// a CI job that also takes --api-url, CLOUD_API_URL or a context from
// somewhere less trusted would otherwise hand its token to that host without
// a trace in the log. Loopback is exempt: the token does not leave the machine.
func warnEnvTokenHost(w io.Writer, cred *auth.Credential) {
	if envTokenWarned || cred == nil || cred.Kind != auth.KindEnv || cfg == nil {
		return
	}
	host, def := apiHost(cfg.APIURL), apiHost(config.DefaultAPIURL)
	if host == def || config.IsLoopback(host) {
		return
	}
	envTokenWarned = true
	fmt.Fprintf(w, "warning: sending CLOUD_TOKEN to %s, not the default %s (API URL from %s)\n",
		host, def, orDash(cfg.Source["api_url"]))
}

// apiHost is the normalised host of an API URL, or "" if it does not parse.
func apiHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return config.NormalizeHost(u.Hostname())
}

// apiClient builds a client for the resolved API URL with the stored credential.
// Commands that need no credential (login, version) do not call this.
func apiClient() (*api.ClientWithResponses, *auth.Credential, error) {
	store, err := credentialStore()
	if err != nil {
		return nil, nil, err
	}
	cred, err := store.Load(cfg.APIURL)
	if err != nil {
		// The store's error already names the API it looked for and any hosts
		// that do have a credential — the difference between "sign in" and
		// "you signed in to a different host".
		return nil, nil, &AuthError{err}
	}
	warnEnvTokenHost(rootCmd.ErrOrStderr(), cred)
	if cred.Expired(time.Now()) {
		return nil, nil, &AuthError{fmt.Errorf("your sign-in expired on %s — run `cloud login` again", cred.ExpiresAt.Local().Format("2 Jan 15:04"))}
	}
	c, err := api.New(api.Options{BaseURL: cfg.APIURL, Token: cred.Token, UserAgent: version.UserAgent()})
	if err != nil {
		return nil, nil, err
	}
	return c, cred, nil
}

// check wraps api.Check so an unauthenticated response becomes an AuthError.
func check(res interface {
	StatusCode() int
}, raw *api.ClientWithResponses, body []byte, status int) error {
	_ = raw
	_ = res
	if status >= 200 && status < 300 {
		return nil
	}
	e := api.ErrorFromResponse(status, body)
	if errors.Is(e, api.ErrUnauthenticated) {
		return &AuthError{fmt.Errorf("%s (run `cloud login`, or check CLOUD_TOKEN)", e.Detail)}
	}
	return e
}

// apiErr is the short form used by every command: status + body → error.
func apiErr(status int, body []byte) error {
	return check(nil, nil, body, status)
}

// requireOrg returns the organisation to act in, from --org / CLOUD_ORG /
// context, with a hint when none is set.
func requireOrg() (string, error) {
	if cfg.Org == "" {
		return "", &UsageError{errors.New("no organisation selected — pass --org <slug>, set CLOUD_ORG, or run `cloud org use <slug>`")}
	}
	return cfg.Org, nil
}

// confirm asks the user to type the resource name back, unless --yes was given.
// Soft-deleted names are reusable on this platform, so the name is the whole
// safeguard against deleting the wrong thing from muscle memory.
func confirm(cmd *cobra.Command, yes bool, what, name string) error {
	if yes {
		return nil
	}
	in := cmd.InOrStdin()
	f, isFile := in.(*os.File)
	interactive := false
	if isFile {
		if st, err := f.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) != 0 {
			interactive = true
		}
	}
	if !interactive {
		return &UsageError{fmt.Errorf("refusing to delete %s %q without confirmation; pass --yes in scripts", what, name)}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "This will permanently delete %s %q. Type the name to confirm: ", what, name)
	line, err := readLine(cmd.Context(), in)
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != name {
		return &UsageError{errors.New("names did not match; nothing was deleted")}
	}
	return nil
}

// readLine reads one line from in, giving up when ctx is cancelled.
//
// A read from a terminal cannot be interrupted, and Ctrl-C now cancels the
// context rather than killing the process — so a prompt that simply blocked
// on the read would sit there after the first Ctrl-C. The read runs aside and
// is abandoned on cancellation; the process is about to exit anyway.
func readLine(ctx context.Context, in io.Reader) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ch := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(in).ReadString('\n')
		ch <- line
	}()
	select {
	case line := <-ch:
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// progressive is the word a power command prints while it works. Appending
// "ing" to the verb gave "Stoping".
func progressive(verb string) string {
	switch verb {
	case "start":
		return "Starting"
	case "stop":
		return "Stopping"
	case "restart":
		return "Restarting"
	}
	return strings.ToUpper(verb[:1]) + verb[1:] + "ing"
}

// healthProbe adapts /health to wait.Health.
func healthProbe(c *api.ClientWithResponses) wait.Health {
	return func(ctx context.Context) (bool, time.Duration, error) {
		res, err := c.GetHealthWithResponse(ctx)
		if err != nil {
			return true, 0, err // cannot tell; do not blame the worker
		}
		var h *api.Health
		if res.JSON200 != nil {
			h = res.JSON200
		} else if res.JSON503 != nil {
			h = res.JSON503
		}
		if h == nil {
			return true, 0, errors.New("health response not understood")
		}
		ok := string(h.Worker.Status) == "ok"
		var age time.Duration
		if h.Worker.AgeSeconds != nil {
			age = time.Duration(*h.Worker.AgeSeconds) * time.Second
		}
		return ok, age, nil
	}
}

// terminalStatus says whether a resource status is one worth stopping at.
//
// The platform's healthy state is "ready" — that is what the sync processors
// write for apps and databases alike. "running" is accepted too for any
// future resource that uses it. An earlier version listed only "running" and
// would have waited on a perfectly healthy app until the timeout.
func terminalStatus(status string) (done bool, failed bool) {
	switch status {
	case "ready", "running", "stopped", "suspended":
		return true, false
	case "failed", "error", "delete_failed":
		return true, true
	}
	return false, false
}

// appTerminal keeps the old name for callers.
func appTerminal(status string) (done bool, failed bool) { return terminalStatus(status) }

// waitForApp polls GET app until terminal, printing status changes to stderr.
func waitForApp(cmd *cobra.Command, c *api.ClientWithResponses, org, name string, timeout time.Duration) (*api.App, error) {
	var last *api.App
	poll := func(ctx context.Context) (string, bool, error) {
		res, err := c.GetOrgsOrgAppsAppWithResponse(ctx, org, name)
		if err != nil {
			return "", false, err
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return "", false, err
		}
		if res.JSON200 == nil {
			return "", false, fmt.Errorf("unexpected response from %s", cfg.APIURL)
		}
		last = res.JSON200
		done, failed := appTerminal(last.Status)
		if failed {
			return last.Status, false, &wait.ErrFailed{Status: last.Status, Reason: last.ErrorMessage}
		}
		return last.Status, done, nil
	}
	_, err := wait.Until(cmd.Context(), poll, healthProbe(c), wait.Options{
		Interval: 3 * time.Second,
		Timeout:  timeout,
		OnStatus: func(s string) {
			if !flagQuiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "  %s\n", termsafe.String(s))
				// While a rollout is in flight the newest revision is not yet
				// the one serving. Saying which is more use than a spinner.
				if last != nil && last.LatestRevision != "" && last.ServingRevision != last.LatestRevision {
					fmt.Fprintf(cmd.ErrOrStderr(), "    rolling out %s (%s still serving)\n",
						termsafe.String(last.LatestRevision), termsafe.String(orDash(last.ServingRevision)))
				}
			}
		},
		CheckCommand: "cloud app get " + name,
	})
	if err != nil {
		return last, err
	}
	return last, notServing(last)
}

// notServing turns a terminal-but-not-running state into an error.
//
// `stopped` and `suspended` are terminal without being failures, so a wait
// returned success for them — and the caller then printed the app's URL, which
// answers nothing. Suspension in particular is enforcement acting on the
// account, never an outcome anyone asked a deploy for, so it must not exit 0.
func notServing(a *api.App) error {
	if a == nil {
		return nil
	}
	// `stopped` is legitimate: deploying to a stopped app leaves it stopped.
	return suspendedErr(a.Name, a.Status, a.ErrorMessage)
}

// suspendedErr is the error a --wait returns when the resource it waited on
// came to rest suspended — for apps, VMs and databases alike. `stopped` is
// not an error: `vm stop --wait` and `db stop --wait` ask for exactly that.
func suspendedErr(name, status, reason string) error {
	if status != "suspended" {
		return nil
	}
	msg := "suspended — the platform stopped it; check the organisation's billing status"
	if reason != "" {
		msg = "suspended — " + reason
	}
	return fmt.Errorf("%s is %s", termsafe.String(name), termsafe.String(msg))
}

// deref returns "" for a nil string pointer (generated optional fields).
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// stdinLimit is the most a secret read from stdin may weigh. One more byte is
// read than this so that something longer is refused rather than cut short:
// a truncated token fails later, somewhere that does not say why.
const stdinLimit = 4096

// stdinToken reads a token from stdin for --token-stdin.
func stdinToken(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, stdinLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > stdinLimit {
		return "", &UsageError{fmt.Errorf("the token on stdin is longer than %d bytes", stdinLimit)}
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", &UsageError{errors.New("no token on stdin")}
	}
	if strings.ContainsAny(tok, " \t\n") {
		return "", &UsageError{errors.New("stdin must contain exactly one token")}
	}
	return tok, nil
}

// stdinPassword reads one line from stdin for --registry-password-stdin.
//
// It is not stdinToken: a token never contains a space, but a password may,
// and refusing one as "not exactly one token" was a wrong answer about a
// valid password. Only the line ending that echo or a file adds is removed;
// spaces inside and around the value are the user's. More than one line is
// refused, since nothing says which one was meant.
func stdinPassword(r io.Reader) (string, error) {
	const what = "registry password"
	data, err := io.ReadAll(io.LimitReader(r, stdinLimit+1))
	if err != nil {
		return "", err
	}
	if len(data) > stdinLimit {
		return "", &UsageError{fmt.Errorf("the %s on stdin is longer than %d bytes", what, stdinLimit)}
	}
	secret := strings.TrimRight(string(data), "\r\n")
	if secret == "" {
		return "", &UsageError{fmt.Errorf("no %s on stdin", what)}
	}
	if strings.ContainsAny(secret, "\r\n") {
		return "", &UsageError{fmt.Errorf("stdin must contain the %s on a single line", what)}
	}
	return secret, nil
}

// decoded returns the 2xx body, or an error when the platform answered
// 2xx with something the client could not decode (a proxy page, say).
func decoded[T any](p *T) (*T, error) {
	if p == nil {
		return nil, fmt.Errorf("unexpected response from %s: success status without a JSON body", cfg.APIURL)
	}
	return p, nil
}
