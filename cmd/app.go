package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"cloud/internal/api"
	"cloud/internal/output"
	"cloud/internal/termsafe"
)

// ── table shapes ────────────────────────────────────────────────────────────

type appRows []api.App

func (r appRows) Columns() []string { return []string{"NAME", "STATUS", "IMAGE", "REPLICAS", "URL"} }
func (r appRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, a := range r {
		out[i] = []string{a.Name, a.Status, a.Image, fmt.Sprintf("%d–%d", a.ReplicasMin, a.ReplicasMax), a.Url}
	}
	return out
}
func (r appRows) IDs() []string {
	out := make([]string, len(r))
	for i, a := range r {
		out[i] = a.Name
	}
	return out
}

type domainRows []api.CustomDomain

func (r domainRows) Columns() []string { return []string{"DOMAIN", "ROUTING", "TLS", "NOTE"} }
func (r domainRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, d := range r {
		// TLS is shown exactly as the platform reports it. "pending" here is a
		// true statement; nothing on this page may claim a certificate exists.
		out[i] = []string{d.Domain, d.Status, d.Tls, d.Message}
	}
	return out
}
func (r domainRows) IDs() []string {
	out := make([]string, len(r))
	for i, d := range r {
		out[i] = d.Domain
	}
	return out
}

// ── commands ────────────────────────────────────────────────────────────────

var appCmd = &cobra.Command{
	Use:   "app",
	Short: "Container apps",
	Long: `Container apps: an image, a port, a replica range and an https URL.

Every command below except "list" takes the app's name as its first argument,
before any flags. Apps belong to an organisation, taken from --org, CLOUD_ORG
or the current context, so the name alone is enough to identify one.`,
	Example: `  cloud app list
  cloud app create demo --image nginx:1.27 --wait
  cloud app get demo
  cloud app logs demo -f
  cloud app domain list demo`,
}

var appListCmd = &cobra.Command{
	Use:   "list",
	Short: "List apps in the organisation",
	Example: `  cloud app list
  cloud app list -o json
  cloud app list --quiet            # names only, one per line, for scripts`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.GetOrgsOrgAppsWithResponse(cmd.Context(), org, nil)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		list, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		return printer.Print(appRows(list.Items))
	},
}

var (
	createImage, createRegion, createDesc, createSize string
	createPort, createMin, createMax                  int
	createEnv                                         []string
	createEnvFile                                     string
	domainRemoveYes                                   bool
	createRegServer, createRegUser                    string
	createRegPassStdin                                bool
	flagWait                                          bool
	flagTimeout                                       time.Duration
)

var appCreateCmd = &cobra.Command{
	Use:   "create <name> --image <ref>",
	Short: "Create an app from a container image",
	Long: `Create an app. The name is yours to choose and is how every other
command refers to it; --image is the only required flag.

The app is created immediately but starts as "deploying"; pass --wait to
block until it is ready (or fails), which is when the https URL works.

Environment variables come from --env KEY=VALUE (repeatable) or --env-file,
which reads a KEY=VALUE file in the format "cloud app env set --help"
describes. A secret belongs in the file rather than on the command line, where
it would land in shell history; --env wins over the file for the same name.`,
	Example: `  cloud app create demo --image nginx:1.27
  cloud app create api --image ghcr.io/acme/api:1.4 --port 3000 --min 1 --max 5 --wait

  # environment variables: repeat --env, or keep secrets out of argv with --env-file
  cloud app create api --image ghcr.io/acme/api:1.4 --env LOG_LEVEL=debug --env TZ=Africa/Lusaka
  cloud app create api --image ghcr.io/acme/api:1.4 --env-file .env

  # a private registry; the password is read from stdin, never from argv
  echo "$REGISTRY_TOKEN" | cloud app create api --image registry.acme.io/api:1.4 \
      --registry-server registry.acme.io --registry-username deploy --registry-password-stdin`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		region := createRegion
		if region == "" {
			region = cfg.Region
		}
		if region == "" {
			return &UsageError{errors.New("no region given — pass --region, set CLOUD_REGION, or add one to your context (see `cloud region list`)")}
		}
		env := map[string]string{}
		if createEnvFile != "" {
			if env, err = readEnvFile(createEnvFile); err != nil {
				return err
			}
		}
		flagEnv, err := parseEnv(createEnv)
		if err != nil {
			return err
		}
		for k, v := range flagEnv {
			env[k] = v
		}
		body := api.PostOrgsOrgAppsJSONRequestBody{
			Name: args[0], Image: createImage, Region: region,
			ContainerPort: &createPort, ReplicasMin: &createMin, ReplicasMax: &createMax,
		}
		if createDesc != "" {
			body.Description = &createDesc
		}
		if createSize != "" {
			body.Size = &createSize
		}
		if len(env) > 0 {
			body.EnvVars = &env
		}
		if createRegServer != "" || createRegUser != "" || createRegPassStdin {
			if createRegServer == "" || createRegUser == "" || !createRegPassStdin {
				return &UsageError{errors.New("private registry needs --registry-server, --registry-username and --registry-password-stdin together")}
			}
			pw, err := stdinPassword(cmd.InOrStdin())
			if err != nil {
				return err
			}
			body.RegistryAuth = &struct {
				Password string `json:"password"`
				Server   string `json:"server"`
				Username string `json:"username"`
			}{Password: pw, Server: createRegServer, Username: createRegUser}
		}

		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.PostOrgsOrgAppsWithResponse(cmd.Context(), org, body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		app, err := decoded(res.JSON201)
		if err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Created %s (%s). Status: %s\n", app.Name, termsafe.String(app.Id), termsafe.String(app.Status))
		}
		if flagWait {
			app, err = waitForApp(cmd, c, org, app.Name, flagTimeout)
			if err != nil {
				return err
			}
		}
		if printer.Format == output.Table && !flagQuiet {
			if app.Url != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\n", termsafe.String(app.Url))
			}
			return nil
		}
		return printer.Print(appRows{*app})
	},
}

var appGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Show an app",
	Example: `  cloud app get demo
  cloud app get demo -o yaml         # every field, including env and image
  cloud app get demo -o json | jq -r .url`,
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
		res, err := c.GetOrgsOrgAppsAppWithResponse(cmd.Context(), org, args[0])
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
		if printer.Format != output.Table {
			return printer.Print(a)
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Name         %s\nStatus       %s\nURL          %s\nImage        %s\nRegion       %s\nPort         %d\nReplicas     %d–%d\nSize         %s\n",
			termsafe.String(a.Name), termsafe.String(a.Status), termsafe.String(orDash(a.Url)), termsafe.String(a.Image),
			termsafe.String(orDash(a.Region)), a.ContainerPort, a.ReplicasMin, a.ReplicasMax, termsafe.String(orDash(a.Size)))
		// A status alone is not actionable. The platform sets errorMessage
		// when it knows why, so print it directly under the status it explains.
		if a.ErrorMessage != "" {
			fmt.Fprintf(out, "Reason       %s\n", termsafe.String(a.ErrorMessage))
		}
		// The image field is what was asked for; the serving revision is what
		// answers requests. They diverge while a rollout is in flight, and stay
		// diverged when the newest revision never became ready — which is the
		// state that used to be invisible.
		if a.LatestRevision != "" && a.ServingRevision != a.LatestRevision {
			fmt.Fprintf(out, "Revision     %s serving, %s is newest\n", termsafe.String(orDash(a.ServingRevision)), termsafe.String(a.LatestRevision))
			fmt.Fprintln(out, "             the newest revision is not taking traffic")
		} else if a.ServingRevision != "" {
			fmt.Fprintf(out, "Revision     %s\n", termsafe.String(a.ServingRevision))
		}
		if a.Description != "" {
			fmt.Fprintf(out, "Description  %s\n", termsafe.String(a.Description))
		}
		if a.RegistryAuth.Server != "" {
			fmt.Fprintf(out, "Registry     %s as %s\n", termsafe.String(a.RegistryAuth.Server), termsafe.String(a.RegistryAuth.Username))
		}
		if len(a.EnvVars) > 0 {
			fmt.Fprintf(out, "Env          %d variable(s); `--output json` to see them\n", len(a.EnvVars))
		}
		fmt.Fprintf(out, "Created      %s\n", a.CreatedAt.Local().Format("2006-01-02 15:04"))
		return nil
	},
}

var (
	deployImage string
	deployForce bool
)

var appDeployCmd = &cobra.Command{
	Use:   "deploy <name> --image <ref>",
	Short: "Roll out a new image",
	Long: `Roll out a new image for an existing app. Nothing else about the app
changes — port, replica range, environment and domains are kept.

Deploying the tag an app already runs does nothing: the platform has nothing
to change, so no revision is created. That is right for an unchanged image and
wrong for a rebuilt one pushed under the same tag — for that, --force rolls a
revision anyway and re-resolves the tag to whatever it points at now.

Without --wait the command returns as soon as the rollout is accepted; with it,
the CLI polls until the app is running again or the rollout fails.`,
	Example: `  cloud app deploy demo --image nginx:1.27
  cloud app deploy api --image ghcr.io/acme/api:1.5 --wait
  cloud app deploy api --image ghcr.io/acme/api:1.5 --wait --timeout 3m

  # rebuilt and pushed under the same tag — without --force this does nothing
  cloud app deploy api --image ghcr.io/acme/api:latest --force --wait`,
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
		body := api.PostOrgsOrgAppsAppDeployJSONRequestBody{Image: deployImage}
		if deployForce {
			body.Force = &deployForce
		}
		res, err := c.PostOrgsOrgAppsAppDeployWithResponse(cmd.Context(), org, args[0], body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		app, err := decoded(res.JSON202)
		if err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Deploying %s → %s\n", app.Name, deployImage)
		}
		if flagWait {
			if app, err = waitForApp(cmd, c, org, app.Name, flagTimeout); err != nil {
				return err
			}
		}
		if printer.Format == output.Table {
			printAppURL(cmd, app)
			return nil
		}
		return printer.Print(appRows{*app})
	},
}

var scaleMin, scaleMax int

var appScaleCmd = &cobra.Command{
	Use:   "scale <name> --min N --max N",
	Short: "Change the replica range",
	Long: `Change how far an app is allowed to scale. Pass one flag or both; a
flag you leave out is left as it is.

A minimum of 0 lets the app scale to zero when idle, which costs nothing but
adds a cold start to the next request.`,
	Example: `  cloud app scale demo --min 1 --max 5
  cloud app scale demo --max 10        # raise the ceiling, keep the floor
  cloud app scale demo --min 0         # allow scale to zero when idle`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("min") && !cmd.Flags().Changed("max") {
			return &UsageError{errors.New("pass --min and/or --max")}
		}
		org, err := requireOrg()
		if err != nil {
			return err
		}
		body := api.PatchOrgsOrgAppsAppJSONRequestBody{}
		if cmd.Flags().Changed("min") {
			body.ReplicasMin = &scaleMin
		}
		if cmd.Flags().Changed("max") {
			body.ReplicasMax = &scaleMax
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
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s now scales %d–%d\n", a.Name, a.ReplicasMin, a.ReplicasMax)
		}
		if printer.Format != output.Table {
			return printer.Print(appRows{*a})
		}
		return nil
	},
}

var logsFollow bool
var logsTail int
var logsSince time.Duration

var appLogsCmd = &cobra.Command{
	Use:   "logs <name>",
	Short: "Print recent logs; -f to follow",
	Example: `  cloud app logs demo
  cloud app logs demo -f               # keep streaming until Ctrl-C
  cloud app logs demo --tail 1000
  cloud app logs demo --since 10m       # only the last ten minutes
  cloud app logs demo --tail 2000 | grep -i error`,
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
		since, err := sinceSeconds(logsSince)
		if err != nil {
			return err
		}
		params := &api.GetOrgsOrgAppsAppLogsParams{Tail: &logsTail, Since: since}
		if logsFollow {
			params.Follow = &logsFollow
		}
		// Raw response: the body is a stream we copy line by line, not JSON.
		res, err := c.GetOrgsOrgAppsAppLogs(cmd.Context(), org, args[0], params)
		if err != nil {
			return reachErr(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != 200 {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
			return apiErr(res.StatusCode, body)
		}
		lines, err := streamLines(cmd, res.Body)
		if err != nil {
			return err
		}
		if lines == 0 {
			reportNoLogs(cmd, args[0], logsFollow)
		}
		return nil
	},
}

var deleteYes bool

var appDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete an app and everything about it",
	Long: `Delete an app, its deployments and its custom domains.

You are asked to type the app's name to confirm, because the name is the only
safeguard: deleted names become available again. Use --yes in scripts.`,
	Example: `  cloud app delete demo
  cloud app delete demo --yes          # no prompt, for scripts`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if err := confirm(cmd, deleteYes, "app", args[0]); err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgAppsAppWithResponse(cmd.Context(), org, args[0])
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %s\n", args[0])
		}
		return nil
	},
}

// ── domains ─────────────────────────────────────────────────────────────────

var appDomainCmd = &cobra.Command{
	Use:   "domain",
	Short: "Custom domains on an app",
	Long: `Attach your own hostnames to an app, alongside the URL it already has.

The app comes first in every one of these commands and the hostname second:
"cloud app domain add <app> <hostname>". Adding a domain prints the CNAME
target to create in your DNS; TLS is issued once that record resolves.`,
	Example: `  cloud app domain list demo
  cloud app domain add demo www.example.com
  cloud app domain remove demo www.example.com`,
}

var appDomainListCmd = &cobra.Command{
	Use:   "list <app>",
	Short: "List custom domains and their routing/TLS state",
	Long: `List the custom domains attached to one app, with whether traffic is
routing and whether a TLS certificate has been issued.

The argument is the app's name, not a domain — "cloud app domain list demo"
lists every hostname on the app called "demo".`,
	Example: `  cloud app domain list demo
  cloud app domain list demo -o json`,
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
		res, err := c.GetOrgsOrgAppsAppDomainsWithResponse(cmd.Context(), org, args[0], nil)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		list, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		return printer.Print(domainRows(list.Items))
	},
}

var appDomainAddCmd = &cobra.Command{
	Use:   "add <app> <hostname>",
	Short: "Attach a custom domain (prints the CNAME target if DNS is not yet pointing at us)",
	Long: `Attach a hostname to an app: the app's name first, then the hostname.

If DNS is not yet pointing here, the CNAME target to create is printed. TLS is
issued after that record resolves, so re-run "domain list" to watch it turn.`,
	Example: `  cloud app domain add demo www.example.com
  cloud app domain add demo api.example.com`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.PostOrgsOrgAppsAppDomainsWithResponse(cmd.Context(), org, args[0], api.PostOrgsOrgAppsAppDomainsJSONRequestBody{Domain: strings.ToLower(args[1])})
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		d, err := decoded(res.JSON201)
		if err != nil {
			return err
		}
		if !flagQuiet && printer.Format == output.Table {
			fmt.Fprintf(cmd.ErrOrStderr(), "Attached %s — routing: %s, TLS: %s\n", termsafe.String(d.Domain), termsafe.String(fmt.Sprint(d.Status)), termsafe.String(fmt.Sprint(d.Tls)))
			if d.Message != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", termsafe.String(fmt.Sprint(d.Message)))
			}
			return nil
		}
		return printer.Print(domainRows{*d})
	},
}

var appDomainRemoveCmd = &cobra.Command{
	Use:   "remove <app> <hostname>",
	Short: "Detach a custom domain",
	Long: `Detach a hostname from an app. The app keeps running on its own URL and
any other domains; only this hostname stops routing.

You are asked to type the hostname to confirm, since the site at that name
stops answering at once. Use --yes in scripts.`,
	Example: `  cloud app domain remove demo www.example.com
  cloud app domain remove demo www.example.com --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		host := strings.ToLower(args[1])
		if err := confirmAction(cmd, domainRemoveYes,
			fmt.Sprintf("detach %s from app %q; it stops routing immediately", host, args[0]), host); err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgAppsAppDomainsDomainWithResponse(cmd.Context(), org, args[0], host)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed %s from %s\n", args[1], args[0])
		}
		return nil
	},
}

// ── helpers ─────────────────────────────────────────────────────────────────

func reachErr(err error) error { return fmt.Errorf("could not reach %s: %w", cfg.APIURL, err) }

// parseEnv turns --env KEY=VALUE flags into a map; a bare KEY is an error, not an empty value.
func parseEnv(pairs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, &UsageError{fmt.Errorf("--env %q is not KEY=VALUE", p)}
		}
		out[k] = v
	}
	return out, nil
}

func init() {
	f := appCreateCmd.Flags()
	f.StringVar(&createImage, "image", "", "container image reference (required)")
	f.StringVar(&createRegion, "region", "", "region name (default from context / CLOUD_REGION)")
	f.StringVar(&createDesc, "description", "", "short description")
	f.StringVar(&createSize, "size", "", "pricing tier (see /pricing)")
	f.IntVar(&createPort, "port", 8080, "port the container listens on")
	f.IntVar(&createMin, "min", 0, "minimum replicas (0 = scale to zero)")
	f.IntVar(&createMax, "max", 3, "maximum replicas")
	f.StringArrayVar(&createEnv, "env", nil, "environment variable KEY=VALUE (repeatable)")
	f.StringVar(&createEnvFile, "env-file", "", "read environment variables from a KEY=VALUE file (keeps secrets out of argv)")
	f.StringVar(&createRegServer, "registry-server", "", "private registry host")
	f.StringVar(&createRegUser, "registry-username", "", "private registry user")
	f.BoolVar(&createRegPassStdin, "registry-password-stdin", false, "read the registry password from stdin")
	_ = appCreateCmd.MarkFlagRequired("image")

	appDeployCmd.Flags().StringVar(&deployImage, "image", "", "new image reference (required)")
	appDeployCmd.Flags().BoolVar(&deployForce, "force", false, "roll a new revision even if nothing changed (a rebuilt image under the same tag)")
	_ = appDeployCmd.MarkFlagRequired("image")

	appScaleCmd.Flags().IntVar(&scaleMin, "min", 0, "minimum replicas")
	appScaleCmd.Flags().IntVar(&scaleMax, "max", 0, "maximum replicas")

	appLogsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "keep streaming")
	appLogsCmd.Flags().IntVar(&logsTail, "tail", 200, "number of recent lines")
	appLogsCmd.Flags().DurationVar(&logsSince, "since", 0, "only logs from the last duration, e.g. 10m or 2h (max 30 days)")

	appDeleteCmd.Flags().BoolVarP(&deleteYes, "yes", "y", false, "skip the confirmation (scripts)")

	for _, c := range []*cobra.Command{appCreateCmd, appDeployCmd} {
		c.Flags().BoolVar(&flagWait, "wait", false, "wait until the app reaches a terminal status")
		c.Flags().DurationVar(&flagTimeout, "timeout", 10*time.Minute, "how long --wait waits")
	}

	appDomainRemoveCmd.Flags().BoolVarP(&domainRemoveYes, "yes", "y", false, "skip the confirmation (scripts)")
	appDomainCmd.AddCommand(appDomainListCmd, appDomainAddCmd, appDomainRemoveCmd)
	appCmd.AddCommand(appListCmd, appCreateCmd, appGetCmd, appDeployCmd, appScaleCmd, appLogsCmd, appDeleteCmd, appDomainCmd)
	rootCmd.AddCommand(appCmd)
}

// printAppURL prints where the app answers — but only when something is
// answering. A URL printed for a stopped app is an invitation to a connection
// refused, and the status is the more useful thing to say instead.
func printAppURL(cmd *cobra.Command, app *api.App) {
	if flagQuiet {
		return
	}
	// A deploy that changed nothing leaves the app ready and puts the reason in
	// errorMessage, so printing it only for a non-serving app would hide
	// exactly the case the user needs to hear about.
	if app.ErrorMessage != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", termsafe.String(app.ErrorMessage))
	}
	switch app.Status {
	case "ready", "running":
		if app.Url != "" {
			fmt.Fprintln(cmd.OutOrStdout(), termsafe.String(app.Url))
		}
	default:
		fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s and is not serving; no URL to give you yet.\n", app.Name, termsafe.String(app.Status))
	}
}
