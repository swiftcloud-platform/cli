package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"cloud/internal/api"
	"cloud/internal/output"
	"cloud/internal/termsafe"
)

/*
Environment variables, and the other settings that were create-only.

Two things about the platform shape this file.

The API replaces the whole map: PATCH with envVars sets exactly what you send,
so adding one variable means reading the current set, merging, and writing it
back. That read-modify-write is done here rather than asked of the user, and
it is why two people running `env set` on the same app at the same moment can
lose one of the two changes — the last write wins, as it would in the
dashboard.

Every update redeploys the app, because the platform rolls a new revision
when the row changes. So `env set` costs a rollout; it is not a
free metadata edit, and the command says so.
*/

var (
	envShowValues bool
	envFile       string
	envFromStdin  string
	envUnsetYes   bool
	updatePort    int
	updateDesc    string
	updateRegSrv  string
	updateRegUser string
	updateRegPass bool
	updateRegClr  bool
)

// envRows lists variables. Values are masked unless asked for: these hold API
// keys in practice, whatever the platform calls them, and a listing is the
// thing most likely to be read over someone's shoulder or pasted into a chat.
type envRows struct {
	vars map[string]string
	show bool
}

func (r envRows) Columns() []string { return []string{"NAME", "VALUE"} }
func (r envRows) Rows() [][]string {
	keys := r.keys()
	out := make([][]string, len(keys))
	for i, k := range keys {
		v := r.vars[k]
		if !r.show {
			v = maskValue(v)
		}
		out[i] = []string{k, v}
	}
	return out
}
func (r envRows) IDs() []string { return r.keys() }

func (r envRows) keys() []string {
	keys := make([]string, 0, len(r.vars))
	for k := range r.vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// maskValue hides a value completely behind a fixed-width mask. Showing a few
// characters, or a mask as long as the value, leaks the length and part of
// the secret to anyone reading over a shoulder or a pasted screenshot; an
// empty value stays visibly empty, since that is not a secret.
func maskValue(v string) string {
	if v == "" {
		return ""
	}
	return valueMask
}

const valueMask = "••••••••"

// envChange is one variable in the result of `env set` / `env unset`, for
// -o json and -o yaml: the name and what happened to it, never the value.
type envChange struct {
	Name   string `json:"name" yaml:"name"`
	Status string `json:"status" yaml:"status"` // "set", "removed" or "unchanged"
}

// envChangeResult is what `env set` and `env unset` print for a machine.
// The table form is never printed (those commands speak in sentences on
// stderr), but it is Tabular so --quiet lists the names.
type envChangeResult struct {
	App            string      `json:"app" yaml:"app"`
	LatestRevision string      `json:"latestRevision,omitempty" yaml:"latestRevision,omitempty"`
	Variables      []envChange `json:"variables" yaml:"variables"`
}

func (r envChangeResult) Columns() []string { return []string{"NAME", "STATUS"} }
func (r envChangeResult) Rows() [][]string {
	out := make([][]string, len(r.Variables))
	for i, v := range r.Variables {
		out[i] = []string{v.Name, v.Status}
	}
	return out
}
func (r envChangeResult) IDs() []string {
	out := make([]string, 0, len(r.Variables))
	for _, v := range r.Variables {
		if v.Status != "removed" {
			out = append(out, v.Name)
		}
	}
	return out
}

// newEnvChangeResult describes the map after a write: every variable now set,
// marked "set" when this command wrote it, plus the ones it removed.
func newEnvChangeResult(app, revision string, vars map[string]string, set, removed []string) envChangeResult {
	status := map[string]string{}
	for k := range vars {
		status[k] = "unchanged"
	}
	for _, k := range set {
		status[k] = "set"
	}
	for _, k := range removed {
		status[k] = "removed"
	}
	names := make([]string, 0, len(status))
	for k := range status {
		names = append(names, k)
	}
	sort.Strings(names)
	r := envChangeResult{App: app, LatestRevision: revision, Variables: make([]envChange, len(names))}
	for i, k := range names {
		r.Variables[i] = envChange{Name: k, Status: status[k]}
	}
	return r
}

// readEnvFile opens and parses a --env-file.
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path) // #nosec G304 -- the file the user named
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	vars, err := parseEnvFile(f)
	if err != nil {
		return nil, &UsageError{fmt.Errorf("%s: %w", path, err)}
	}
	return vars, nil
}

// appEnvVars fetches an app's current variables, which every write needs
// first because the platform replaces the whole map.
func appEnvVars(ctx context.Context, c *api.ClientWithResponses, org, app string) (map[string]string, string, error) {
	res, err := c.GetOrgsOrgAppsAppWithResponse(ctx, org, app)
	if err != nil {
		return nil, "", reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return nil, "", err
	}
	a, err := decoded(res.JSON200)
	if err != nil {
		return nil, "", err
	}
	// Copied rather than returned directly: callers mutate it before writing
	// the whole map back, and the response's map should not be the thing they
	// edit in place.
	vars := make(map[string]string, len(a.EnvVars))
	for k, v := range a.EnvVars {
		vars[k] = v
	}
	return vars, a.LatestRevision, nil
}

// patchEnvVars writes the whole map back and reports the redeploy. set and
// removed name what this command changed, for the machine-readable result.
func patchEnvVars(cmd *cobra.Command, c *api.ClientWithResponses, org, app string, vars map[string]string, priorRevision string, set, removed []string) error {
	body := api.PatchOrgsOrgAppsAppJSONRequestBody{EnvVars: &vars}
	res, err := c.PatchOrgsOrgAppsAppWithResponse(cmd.Context(), org, app, body)
	if err != nil {
		return reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return err
	}
	a, err := decoded(res.JSON200)
	if err != nil {
		return err
	}
	if !flagQuiet && printer.Format == output.Table {
		w := cmd.ErrOrStderr()
		fmt.Fprintf(w, "%s now records %d variable(s).\n", a.Name, len(vars))
		// Saying "a new revision is rolling out" was asserting an outcome we
		// had not observed — and when the platform silently created no
		// revision, that sentence was the only thing standing between an
		// operator and the belief that their change had applied. Report what
		// the record actually shows instead.
		switch {
		case a.LatestRevision == "":
			fmt.Fprintf(w, "The platform applies variables by rolling a new revision; check it took with `cloud app get %s`.\n", a.Name)
		case a.LatestRevision != priorRevision:
			fmt.Fprintf(w, "Rolling out %s.\n", termsafe.String(a.LatestRevision))
		default:
			// Careful here: the record can lag the cluster. The platform used
			// to write the revision columns only on its two-minute sync, so a
			// revision that had already rolled still read as the old one — and
			// a message that concluded "the rollout did not start" from that
			// would be the same mistake, made by us, in the opposite
			// direction. Report the record and let time settle it.
			if a.ErrorMessage != "" {
				// The platform knows why — most often "nothing to roll out".
				fmt.Fprintf(w, "%s\n", termsafe.String(a.ErrorMessage))
			} else {
				fmt.Fprintf(w, "No new revision recorded yet (still %s) — the record can lag the cluster by a couple of minutes. Re-check with `cloud app get %s`; if it has not advanced after that, the rollout did not start.\n", termsafe.String(a.LatestRevision), a.Name)
			}
		}
		return nil
	}
	return printer.Print(newEnvChangeResult(a.Name, a.LatestRevision, vars, set, removed))
}

// envKey is what a variable name may be: the portable shell identifier.
var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envFileMaxLine is the longest line parseEnvFile accepts. A PEM key or a
// JSON blob on one line easily passes bufio's 64 KiB default.
const envFileMaxLine = 1 << 20

// parseEnvFile reads a .env file of KEY=VALUE lines.
//
// What it accepts, deliberately a small and predictable subset of what
// various dotenv libraries do:
//
//   - blank lines and lines starting with # are ignored; a UTF-8 byte-order
//     mark at the start of the file is dropped;
//   - an optional `export ` before the key;
//   - whitespace around the key and around the value is trimmed;
//   - a value in matching single or double quotes is taken exactly as written
//     between them — no escape sequences, no variable expansion, no
//     multi-line values — and only a # comment may follow the closing quote;
//   - an unquoted value ends at a " #" (whitespace then #), which starts a
//     comment; a # with no space before it is part of the value;
//   - a key must match [A-Za-z_][A-Za-z0-9_]*, and a key given twice is an
//     error rather than last-one-wins.
//
// Errors name the line number and never echo the line, which may hold a
// secret.
func parseEnvFile(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	seenAt := map[string]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), envFileMaxLine)
	line := 0
	for sc.Scan() {
		line++
		s := sc.Text()
		if line == 1 {
			s = strings.TrimPrefix(s, "\uFEFF")
		}
		s = strings.TrimSpace(s)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(s, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			s = strings.TrimSpace(rest)
		}
		k, v, ok := strings.Cut(s, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("line %d is not KEY=VALUE", line)
		}
		if !envKey.MatchString(k) {
			return nil, fmt.Errorf("line %d: %q is not a valid variable name (letters, digits and _, not starting with a digit)", line, k)
		}
		if first, dup := seenAt[k]; dup {
			return nil, fmt.Errorf("line %d: %s is already set on line %d", line, k, first)
		}
		val, err := envFileValue(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("line %d (%s): %w", line, k, err)
		}
		seenAt[k] = line
		out[k] = val
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("line %d is longer than %d KiB", line+1, envFileMaxLine>>10)
		}
		return nil, err
	}
	return out, nil
}

// envFileValue interprets the text after "=", already trimmed.
func envFileValue(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if q := v[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(v[1:], q)
		if end < 0 {
			return "", errors.New("the quote is not closed (values cannot span lines)")
		}
		rest := strings.TrimSpace(v[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", errors.New("unexpected text after the closing quote (quotes have no escapes; use the other quote character or --from-stdin)")
		}
		return v[1 : end+1], nil
	}
	for j := 1; j < len(v); j++ {
		if v[j] == '#' && (v[j-1] == ' ' || v[j-1] == '\t') {
			return strings.TrimSpace(v[:j]), nil
		}
	}
	return v, nil
}

var appEnvCmd = &cobra.Command{
	Use:   "env",
	Short: "Environment variables on an app",
	Long: `Read and change an app's environment variables.

Changing them rolls out a new revision, because the platform redeploys when
the app changes — so these are not free metadata edits.

Values are masked in the listing by default. The platform treats them as
configuration rather than secrets and will return them, but people put API
keys here, so revealing them is opt-in.`,
	Example: `  cloud app env list notifie
  cloud app env set notifie LOG_LEVEL=debug
  cloud app env set notifie --from-stdin SENDGRID_KEY < key.txt
  cloud app env set notifie --env-file .env
  cloud app env unset notifie OLD_FLAG`,
}

var appEnvListCmd = &cobra.Command{
	Use:   "list <app>",
	Short: "List an app's environment variables",
	Long: `List the variables set on an app.

Values are masked unless --show-values is given; -o json always returns them
in full, since that output is meant for another program.`,
	Example: `  cloud app env list notifie
  cloud app env list notifie --show-values
  cloud app env list notifie -o json | jq -r .SENDGRID_KEY
  cloud app env list notifie --quiet          # names only`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		vars, _, err := appEnvVars(cmd.Context(), c, org, args[0])
		if err != nil {
			return err
		}
		if printer.Format != output.Table {
			return printer.Print(vars)
		}
		if len(vars) == 0 && !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s has no environment variables.\n", args[0])
			return nil
		}
		return printer.Print(envRows{vars: vars, show: envShowValues})
	},
}

var appEnvSetCmd = &cobra.Command{
	Use:   "set <app> [KEY=VALUE ...]",
	Short: "Set environment variables, keeping the rest",
	Long: `Add or change variables, leaving the others alone.

The platform replaces the whole set on write, so this reads the current
variables, merges yours in, and writes them back. Two people setting different
variables at the same moment can therefore lose one of the two changes.

A value that is a secret should not go in the command line, where it lands in
shell history: --from-stdin NAME reads exactly one value from stdin, and
--env-file reads a whole KEY=VALUE file.

The file takes one KEY=VALUE per line, optionally prefixed by "export ".
Blank lines and lines starting with # are skipped, and " #" ends an unquoted
value. A value in single or double quotes is taken literally — there are no
escape sequences and no multi-line values. Names must be letters, digits and
underscores, not starting with a digit, and each may appear only once.

Setting a variable redeploys the app.`,
	Example: `  cloud app env set notifie LOG_LEVEL=debug
  cloud app env set notifie LOG_LEVEL=debug TZ=Africa/Lusaka

  # a secret, kept out of argv and history
  cloud app env set notifie --from-stdin SENDGRID_KEY < key.txt
  pass show sendgrid | cloud app env set notifie --from-stdin SENDGRID_KEY

  # a whole file
  cloud app env set notifie --env-file .env`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		app := args[0]
		incoming := map[string]string{}

		if envFile != "" {
			parsed, err := readEnvFile(envFile)
			if err != nil {
				return err
			}
			for k, v := range parsed {
				incoming[k] = v
			}
		}
		if envFromStdin != "" {
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
			if err != nil {
				return err
			}
			// One value, with the trailing newline a here-doc or a file adds.
			incoming[envFromStdin] = strings.TrimRight(string(data), "\r\n")
		}
		for _, pair := range args[1:] {
			k, v, ok := strings.Cut(pair, "=")
			if !ok || k == "" {
				return &UsageError{fmt.Errorf("%q is not KEY=VALUE", pair)}
			}
			incoming[k] = v
		}
		if len(incoming) == 0 {
			return &UsageError{errors.New("nothing to set — pass KEY=VALUE, --env-file or --from-stdin")}
		}

		c, _, err := apiClient()
		if err != nil {
			return err
		}
		vars, prior, err := appEnvVars(cmd.Context(), c, org, app)
		if err != nil {
			return err
		}
		set := make([]string, 0, len(incoming))
		for k, v := range incoming {
			vars[k] = v
			set = append(set, k)
		}
		return patchEnvVars(cmd, c, org, app, vars, prior, set, nil)
	},
}

var appEnvUnsetCmd = &cobra.Command{
	Use:   "unset <app> KEY [KEY ...]",
	Short: "Remove environment variables",
	Long: `Remove variables, leaving the others alone. Removing a variable
redeploys the app.

A name that is not set is reported rather than ignored, because a silent
success is indistinguishable from a typo in the name.

A removed value cannot be read back afterwards, so you are asked to type the
app's name to confirm. Use --yes in scripts.`,
	Example: `  cloud app env unset notifie OLD_FLAG
  cloud app env unset notifie OLD_FLAG LEGACY_URL --yes`,
	Args: cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		app, names := args[0], args[1:]
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		vars, prior, err := appEnvVars(cmd.Context(), c, org, app)
		if err != nil {
			return err
		}
		var missing []string
		for _, k := range names {
			if _, ok := vars[k]; !ok {
				missing = append(missing, k)
				continue
			}
			delete(vars, k)
		}
		if len(missing) > 0 {
			return &UsageError{fmt.Errorf("%s has no variable named %s", app, strings.Join(missing, ", "))}
		}
		if err := confirmAction(cmd, envUnsetYes,
			fmt.Sprintf("remove %s from app %q and redeploy it", strings.Join(names, ", "), app), app); err != nil {
			return err
		}
		return patchEnvVars(cmd, c, org, app, vars, prior, nil, names)
	},
}

var appUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Change an app's port, description or registry credentials",
	Long: `Change settings that were previously only available at creation.

The image is changed with "cloud app deploy", the replica range with "cloud
app scale", and environment variables with "cloud app env" — this covers what
is left. Any change redeploys the app.

Rotating a registry token is the common case: pass the new credentials with
--registry-password-stdin so the password never reaches argv.

The size (pricing tier) cannot be changed from the CLI or the API. An owner or
admin can move an app to a larger size from the app's page in the dashboard.`,
	Example: `  cloud app update notifie --port 3000
  cloud app update notifie --description "notification service"

  # rotate a registry token
  echo "$NEW_TOKEN" | cloud app update notifie \
      --registry-server ghcr.io --registry-username deploy --registry-password-stdin

  # stop using a private registry
  cloud app update notifie --clear-registry`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		body := api.PatchOrgsOrgAppsAppJSONRequestBody{}
		changed := false
		if cmd.Flags().Changed("port") {
			body.ContainerPort = &updatePort
			changed = true
		}
		if cmd.Flags().Changed("description") {
			body.Description = &updateDesc
			changed = true
		}
		if updateRegClr {
			if updateRegSrv != "" || updateRegUser != "" || updateRegPass {
				return &UsageError{errors.New("--clear-registry cannot be combined with the other --registry flags")}
			}
			// The API takes null to mean "forget the credentials"; the
			// generated type spells that as a nil pointer on a set field,
			// which the encoder omits — so this goes through as a raw patch,
			// carrying whatever else was asked for in the same command.
			return clearRegistry(cmd, org, args[0], body)
		}
		if updateRegSrv != "" || updateRegUser != "" || updateRegPass {
			if updateRegSrv == "" || updateRegUser == "" || !updateRegPass {
				return &UsageError{errors.New("registry credentials need --registry-server, --registry-username and --registry-password-stdin together")}
			}
			pass, err := stdinPassword(cmd.InOrStdin())
			if err != nil {
				return err
			}
			body.RegistryAuth = &struct {
				Password string `json:"password"`
				Server   string `json:"server"`
				Username string `json:"username"`
			}{Password: pass, Server: updateRegSrv, Username: updateRegUser}
			changed = true
		}
		if !changed {
			return &UsageError{errors.New("nothing to change — pass --port, --description, the --registry flags, or --clear-registry")}
		}

		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.PatchOrgsOrgAppsAppWithResponse(cmd.Context(), org, args[0], body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		a, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		if !flagQuiet && printer.Format == output.Table {
			fmt.Fprintf(cmd.ErrOrStderr(), "Updated %s. The platform applies changes by rolling a new revision; check it took with `cloud app get %s`.\n", a.Name, a.Name)
			return nil
		}
		return printer.Print(appRows{*a})
	},
}

// clearRegistryBody is the PATCH body for --clear-registry: registryAuth as an
// explicit null, beside the port and description when those were given too.
//
// It used to be the fixed string {"registryAuth":null}, so `--port 3000
// --clear-registry` cleared the registry, dropped the port and reported
// success. The field names are the generated type's own.
func clearRegistryBody(other api.PatchOrgsOrgAppsAppJSONRequestBody) ([]byte, error) {
	patch := map[string]any{"registryAuth": nil}
	if other.ContainerPort != nil {
		patch["containerPort"] = *other.ContainerPort
	}
	if other.Description != nil {
		patch["description"] = *other.Description
	}
	return json.Marshal(patch)
}

// clearRegistry sends registryAuth: null, which the generated body type cannot
// express — an omitted field and a null one are the same nil pointer there,
// and only the null means "forget these credentials". other carries the rest
// of the update.
func clearRegistry(cmd *cobra.Command, org, app string, other api.PatchOrgsOrgAppsAppJSONRequestBody) error {
	payload, err := clearRegistryBody(other)
	if err != nil {
		return err
	}
	c, _, err := apiClient()
	if err != nil {
		return err
	}
	res, err := c.PatchOrgsOrgAppsAppWithBodyWithResponse(cmd.Context(), org, app,
		"application/json", bytes.NewReader(payload))
	if err != nil {
		return reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return err
	}
	a, err := decoded(res.JSON200)
	if err != nil {
		return err
	}
	if !flagQuiet && printer.Format == output.Table {
		fmt.Fprintf(cmd.ErrOrStderr(), "Removed the registry credentials from %s. Check the rollout with `cloud app get %s`.\n", a.Name, a.Name)
		return nil
	}
	return printer.Print(appRows{*a})
}

func init() {
	appEnvListCmd.Flags().BoolVar(&envShowValues, "show-values", false, "print values instead of masking them")

	appEnvSetCmd.Flags().StringVar(&envFile, "env-file", "", "read KEY=VALUE lines from a file")
	appEnvSetCmd.Flags().StringVar(&envFromStdin, "from-stdin", "", "read one variable's value from stdin, named by this flag")
	appEnvUnsetCmd.Flags().BoolVarP(&envUnsetYes, "yes", "y", false, "skip the confirmation (scripts)")

	appUpdateCmd.Flags().IntVar(&updatePort, "port", 0, "port the container listens on")
	appUpdateCmd.Flags().StringVar(&updateDesc, "description", "", "short description")
	appUpdateCmd.Flags().StringVar(&updateRegSrv, "registry-server", "", "private registry host")
	appUpdateCmd.Flags().StringVar(&updateRegUser, "registry-username", "", "private registry user")
	appUpdateCmd.Flags().BoolVar(&updateRegPass, "registry-password-stdin", false, "read the registry password from stdin")
	appUpdateCmd.Flags().BoolVar(&updateRegClr, "clear-registry", false, "forget the stored registry credentials")

	appEnvCmd.AddCommand(appEnvListCmd, appEnvSetCmd, appEnvUnsetCmd)
	appCmd.AddCommand(appEnvCmd, appUpdateCmd)
}
