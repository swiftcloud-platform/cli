package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"cloud/internal/api"
	"cloud/internal/output"
	s3pkg "cloud/internal/s3"
	"cloud/internal/termsafe"
	"cloud/internal/wait"
)

/*
Object storage — phase 5's command half.

Two things are worth knowing before reading on.

First, buckets have two names. The display name is what a person chose and
what the API accepts in a path; the physical name is what exists on the
storage layer and what must go on the S3 wire. An s3:// URI here may use
either, because resolveBucket asks the platform and uses whatever it answers
with — so `cloud storage ls s3://pics` works even though the bucket is really
pics-84d0711bd48d.

Second, object bytes never touch the platform API. Every command below that
moves data asks the API once for the bucket's endpoint and key pair, then
talks to the region's S3 endpoint directly through internal/s3.
*/

var (
	bucketCreateRegion string
	bucketCreateSize   string
	bucketDeleteYes    bool
	bucketCredFormat   string
	lsRecursive        bool
	lsHuman            bool
	cpRecursive        bool
	syncDelete         bool
	syncDryRun         bool
	syncYes            bool
	syncAllowEmpty     bool
	rmRecursive        bool
	rmYes              bool
	presignExpires     time.Duration
	presignMethod      string
	presignViaAPIFlag  bool
	bucketVersioning   string
	bucketPublic       string
	bucketAddPrefix    []string
	bucketDelPrefix    []string
	bucketUpdateYes    bool
	restoreVersionID   string
	presignVersionID   string
	keyLabel           string
	keyRevokeYes       bool
	bucketDomainYes    bool
)

// ── table shapes ────────────────────────────────────────────────────────────

type bucketRows []api.Bucket

func (r bucketRows) Columns() []string {
	return []string{"NAME", "STATUS", "REGION", "OBJECTS", "SIZE", "BUCKET"}
}
func (r bucketRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, b := range r {
		out[i] = []string{b.Name, b.Status, b.Region, strconv.Itoa(b.ObjectCount), humanBytesString(b.SizeBytes), b.BucketName}
	}
	return out
}
func (r bucketRows) IDs() []string {
	out := make([]string, len(r))
	for i, b := range r {
		out[i] = b.Name
	}
	return out
}

// objectRows renders `ls`. Prefixes are shown as rows with no size, the way a
// directory listing does.
type objectRows struct {
	objects  []s3pkg.Object
	prefixes []string
	human    bool
}

func (r objectRows) Columns() []string { return []string{"MODIFIED", "SIZE", "KEY"} }
func (r objectRows) Rows() [][]string {
	out := make([][]string, 0, len(r.prefixes)+len(r.objects))
	for _, p := range r.prefixes {
		out = append(out, []string{"", "", p})
	}
	for _, o := range r.objects {
		size := strconv.FormatInt(o.Size, 10)
		if r.human {
			size = humanBytes(o.Size)
		}
		modified := ""
		if !o.LastModified.IsZero() {
			modified = o.LastModified.Local().Format("2006-01-02 15:04")
		}
		out = append(out, []string{modified, size, o.Key})
	}
	return out
}
func (r objectRows) IDs() []string {
	out := make([]string, 0, len(r.prefixes)+len(r.objects))
	out = append(out, r.prefixes...)
	for _, o := range r.objects {
		out = append(out, o.Key)
	}
	return out
}

// humanBytes renders a size the way `ls -h` does.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	f := float64(n)
	for i, u := range units {
		f /= unit
		if f < unit || i == len(units)-1 {
			if f < 10 {
				return fmt.Sprintf("%.1f %s", f, u)
			}
			return fmt.Sprintf("%.0f %s", f, u)
		}
	}
	return strconv.FormatInt(n, 10)
}

// humanBytesString renders the API's decimal-string size, which can exceed
// what an int64 holds comfortably in JSON.
func humanBytesString(s string) string {
	if s == "" {
		return ""
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	return humanBytes(n)
}

// ── bucket resolution ───────────────────────────────────────────────────────

// bucket is a resolved bucket: the physical name that goes on the S3 wire, and
// a client that can reach it.
type bucket struct {
	// Ref is what the user typed, used in every message back to them: seeing
	// a physical name they never used reads like the CLI went somewhere else.
	Ref      string
	Physical string
	Endpoint string
	// Region is the platform's region name, which is also the SigV4 signing
	// region — not the us-east-1 placeholder the platform once required.
	Region string
	Client *s3pkg.Client
}

// resolveBucket turns a bucket reference — display name, physical name or id —
// into a data-path client.
//
// One API call per command. The plan suggests caching the key pair in the
// keychain; that is an optimisation, and until it is written the CLI keeps no
// object-storage secret at rest.
func resolveBucket(ctx context.Context, ref string) (*bucket, error) {
	org, err := requireOrg()
	if err != nil {
		return nil, err
	}
	c, _, err := apiClient()
	if err != nil {
		return nil, err
	}
	res, err := c.GetOrgsOrgBucketsBucketCredentialsWithResponse(ctx, org, ref)
	if err != nil {
		return nil, reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return nil, err
	}
	cred, err := decoded(res.JSON200)
	if err != nil {
		return nil, err
	}
	client, err := s3pkg.New(s3pkg.Options{
		Endpoint:  cred.Endpoint,
		AccessKey: cred.AccessKeyId,
		SecretKey: cred.SecretAccessKey,
		Region:    cred.Region,
	})
	if err != nil {
		return nil, err
	}
	return &bucket{Ref: ref, Physical: cred.BucketName, Endpoint: cred.Endpoint,
		Region: cred.Region, Client: client}, nil
}

// parseRemote parses an s3:// argument and resolves its bucket.
func parseRemote(ctx context.Context, arg string) (*bucket, s3pkg.URI, error) {
	u, err := s3pkg.ParseURI(arg)
	if err != nil {
		return nil, s3pkg.URI{}, &UsageError{err}
	}
	b, err := resolveBucket(ctx, u.Bucket)
	if err != nil {
		return nil, s3pkg.URI{}, err
	}
	// From here on the physical name is what the wire sees.
	u.Bucket = b.Physical
	return b, u, nil
}

// storageErr maps a data-path error onto the CLI's exit codes, so a missing
// key exits 5 like a missing app and a revoked key does not look like a typo.
func storageErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, s3pkg.ErrNotFound):
		return &api.Error{Type: "not-found", Detail: err.Error()}
	case errors.Is(err, s3pkg.ErrDenied):
		// A write refused on a bucket that is over its limit looks identical
		// to a bad credential, and the two want opposite responses: one is
		// "delete something", the other "rotate your key".
		return fmt.Errorf("the storage layer refused this — either the bucket is read-only because it is over its storage limit, or the credential is no longer valid. `cloud storage bucket get` shows which: %w", err)
	}
	return err
}

// ── confirmation ────────────────────────────────────────────────────────────

// stdinIsTerminal reports whether r is an interactive terminal. A variable so
// tests can exercise the prompt; nothing else replaces it.
var stdinIsTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// confirmAction asks the user to type name back before doing action, unless
// yes is set. action completes the sentence "This will …", e.g.
// `make bucket "pics" publicly readable`.
//
// It is confirm (cmdutil.go) with the action spelled out instead of fixed to
// "permanently delete": opening a bucket, removing a variable and detaching a
// domain each deserve their own sentence. Without a terminal and without
// --yes it refuses, so a script never hangs on a prompt or proceeds on one it
// could not show. A candidate to merge into cmdutil.go alongside confirm.
func confirmAction(cmd *cobra.Command, yes bool, action, name string) error {
	if yes {
		return nil
	}
	in := cmd.InOrStdin()
	if !stdinIsTerminal(in) {
		return &UsageError{fmt.Errorf("refusing to %s without confirmation; pass --yes in scripts", action)}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "This will %s. Type %q to confirm: ", action, name)
	line, err := readLine(cmd.Context(), in)
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != name {
		return &UsageError{errors.New("that did not match; nothing was changed")}
	}
	return nil
}

// sampleKeys renders up to n keys for a confirmation, with a count of the
// rest, so a person sees what a prefix actually matched before agreeing.
func sampleKeys(w io.Writer, keys []string, n int) {
	for i, k := range keys {
		if i == n {
			fmt.Fprintf(w, "  … and %d more\n", len(keys)-n)
			return
		}
		fmt.Fprintf(w, "  %s\n", termsafe.String(k))
	}
}

// ── commands ────────────────────────────────────────────────────────────────

var storageCmd = &cobra.Command{
	Use:   "storage",
	Short: "Object storage: buckets and the objects in them",
	Long: `S3-compatible object storage.

"storage list" shows the buckets; "storage ls s3://bucket" shows what is
inside one. Buckets are managed through the platform ("storage bucket …");
objects move directly between this machine and the region's storage endpoint,
using the bucket's own credentials, and their bytes never pass through the
platform API.

Remote locations are written s3://bucket/key, and the bucket may be named
either way: the name you chose or the physical name the storage layer uses.`,
	Example: `  cloud storage list
  cloud storage ls s3://pics
  cloud storage cp ./photo.jpg s3://pics/2026/photo.jpg
  cloud storage sync ./site s3://pics/site --delete
  cloud storage presign s3://pics/photo.jpg --expires 1h`,
}

var bucketCmd = &cobra.Command{
	Use:   "bucket",
	Short: "Buckets in the organisation",
	Long: `Create, inspect and delete buckets, and read the credentials that
reach them.

A bucket's usage figures are measured periodically rather than live, so a
freshly uploaded object may not be counted yet.`,
	Example: `  cloud storage bucket list
  cloud storage bucket create photos --region zm-lsk-1 --wait
  cloud storage bucket credentials photos --format env`,
}

// storageListCmd is "cloud storage list", the sibling of "cloud app list" and
// "cloud dns list": every service lists its principal resource one word in.
// For storage that resource is the bucket, so this and "storage bucket list"
// are the same command under two names.
var storageListCmd = &cobra.Command{
	Use:   "list",
	Short: "List buckets",
	Long: `List the organisation's buckets.

The same as "cloud storage bucket list". To list the objects inside a bucket,
use "cloud storage ls s3://bucket".`,
	Example: `  cloud storage list
  cloud storage list -o json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error { return listBuckets(cmd) },
}

var bucketListCmd = &cobra.Command{
	Use:   "list",
	Short: "List buckets",
	Example: `  cloud storage bucket list
  cloud storage bucket list -o json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error { return listBuckets(cmd) },
}

func listBuckets(cmd *cobra.Command) error {
	org, err := requireOrg()
	if err != nil {
		return err
	}
	c, _, err := apiClient()
	if err != nil {
		return err
	}
	res, err := c.GetOrgsOrgBucketsWithResponse(cmd.Context(), org, nil)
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
	return printer.Print(bucketRows(list.Items))
}

var bucketCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a bucket",
	Long: `Create a bucket. The name must be unique in the organisation and
follow S3 naming rules — lowercase letters, digits, dots and hyphens.

The bucket gets a physical name of its own on the storage layer; both names
work everywhere the CLI takes a bucket.`,
	Example: `  cloud storage bucket create photos
  cloud storage bucket create photos --region zm-lsk-1 --wait`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		region := bucketCreateRegion
		if region == "" {
			region = cfg.Region
		}
		if region == "" {
			return &UsageError{errors.New("no region given — pass --region, set CLOUD_REGION, or add one to your context (see `cloud region list`)")}
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		body := api.PostOrgsOrgBucketsJSONRequestBody{Name: args[0], Region: region}
		if bucketCreateSize != "" {
			body.Size = &bucketCreateSize
		}
		res, err := c.PostOrgsOrgBucketsWithResponse(cmd.Context(), org, body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		b, err := decoded(res.JSON201)
		if err != nil {
			return err
		}
		if flagWait {
			waited, err := waitForBucket(cmd, c, org, b.Name, flagTimeout)
			if err != nil {
				return err
			}
			if waited != nil {
				b = waited
			}
		}
		if !flagQuiet && printer.Format == output.Table {
			fmt.Fprintf(cmd.ErrOrStderr(), "Created %s — status: %s\n", b.Name, termsafe.String(b.Status))
			fmt.Fprintf(cmd.ErrOrStderr(), "Address objects as s3://%s/… (physical name %s)\n", b.Name, termsafe.String(b.BucketName))
			return nil
		}
		return printer.Print(bucketRows{*b})
	},
}

// waitForBucket polls until the bucket's status is terminal.
func waitForBucket(cmd *cobra.Command, c *api.ClientWithResponses, org, name string, timeout time.Duration) (*api.Bucket, error) {
	deadline := time.Now().Add(timeout)
	var last *api.Bucket
	for {
		res, err := c.GetOrgsOrgBucketsBucketWithResponse(cmd.Context(), org, name)
		if err != nil {
			return last, reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return last, err
		}
		b, err := decoded(res.JSON200)
		if err != nil {
			return last, err
		}
		last = b
		done, failed := terminalStatus(b.Status)
		if failed {
			// Same error type, and now the same reason, as apps and databases.
			return last, &wait.ErrFailed{Status: b.Status, Reason: b.ErrorMessage}
		}
		if done {
			return last, nil
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "  %s\n", termsafe.String(b.Status))
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("bucket %s was still %q after %s", b.Name, b.Status, timeout)
		}
		select {
		case <-cmd.Context().Done():
			return last, cmd.Context().Err()
		case <-time.After(3 * time.Second):
		}
	}
}

var bucketGetCmd = &cobra.Command{
	Use:   "get <name>",
	Short: "Show a bucket",
	Example: `  cloud storage bucket get photos
  cloud storage bucket get photos -o json | jq -r .bucketName`,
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
		res, err := c.GetOrgsOrgBucketsBucketWithResponse(cmd.Context(), org, args[0])
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		b, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		if !flagQuiet && printer.Format == output.Table {
			if b.ErrorMessage != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", termsafe.String(fmt.Sprint(b.ErrorMessage)))
			}
			printBucketAccess(cmd, b)
		}
		return printer.Print(bucketRows{*b})
	},
}

var bucketDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a bucket and everything in it",
	Long: `Delete a bucket. Every object in it is purged; this cannot be undone.

You are asked to type the bucket's name to confirm, because the name is the
only safeguard — a deleted name becomes available again. Use --yes in scripts.`,
	Example: `  cloud storage bucket delete photos
  cloud storage bucket delete photos --yes`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if err := confirm(cmd, bucketDeleteYes, "bucket", args[0]); err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgBucketsBucketWithResponse(cmd.Context(), org, args[0])
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleting %s and its contents\n", args[0])
		}
		return nil
	},
}

var bucketCredentialsCmd = &cobra.Command{
	Use:   "credentials <name>",
	Short: "Print S3 credentials for a bucket",
	Long: `Print the access key that reaches this bucket, in a form other tools
can use. Requires write-level permission.

The credential is the organisation's own S3 identity for the region: it can
reach this organisation's buckets and nothing else. Use path-style addressing,
and sign with the platform's region name — every format below already sets
both. Older configurations signing with us-east-1 keep working; the storage
layer accepts either.`,
	Example: `  cloud storage bucket credentials photos
  eval "$(cloud storage bucket credentials photos --format env)" && aws s3 ls
  cloud storage bucket credentials photos --format aws-profile >> ~/.aws/credentials
  cloud storage bucket credentials photos --format rclone >> ~/.config/rclone/rclone.conf`,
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
		res, err := c.GetOrgsOrgBucketsBucketCredentialsWithResponse(cmd.Context(), org, args[0])
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		cred, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		if printer.Format != output.Table {
			return printer.Print(cred)
		}
		text, err := renderBucketCredential(*cred, args[0], bucketCredFormat)
		if err != nil {
			return err
		}
		fmt.Fprint(cmd.OutOrStdout(), text)
		return nil
	},
}

// renderBucketCredential writes a credential in a form another tool accepts.
// Values are single-quoted for env output so a secret containing a shell
// metacharacter survives being eval'd.
//
// Every field is checked before anything is rendered: the output is appended
// to ~/.aws/credentials or rclone.conf, or eval'd, so a newline in a value
// from the API (or in the bucket name the user typed) would inject a line of
// configuration — a second profile, a different endpoint — into a file the
// user trusts. Nothing in a real credential contains a control character.
func renderBucketCredential(c api.BucketCredentials, ref, format string) (string, error) {
	profile := "cloud-" + ref
	// The platform's own region name is the signing region. us-east-1 is only
	// a fallback for a platform that does not report one — it was the required
	// value before, and configurations carrying it still work.
	region := c.Region
	if region == "" {
		region = "us-east-1"
	}
	switch format {
	case "env", "aws-profile", "rclone":
	default:
		return "", &UsageError{fmt.Errorf("--format %q is not env, aws-profile or rclone", format)}
	}
	for _, f := range [][2]string{
		{"access key id", c.AccessKeyId},
		{"secret access key", c.SecretAccessKey},
		{"endpoint", c.Endpoint},
		{"bucket name", c.BucketName},
		{"region", region},
		{"bucket reference", ref},
	} {
		if hasControl(f[1]) {
			return "", fmt.Errorf("the %s contains a control character; refusing to write it into a configuration", f[0])
		}
	}
	if format != "env" && strings.ContainsAny(ref, "[]") {
		return "", &UsageError{fmt.Errorf("%q cannot name a %s section: it contains \"[\" or \"]\"", ref, format)}
	}
	switch format {
	case "env":
		var b strings.Builder
		for _, kv := range [][2]string{
			{"AWS_ACCESS_KEY_ID", c.AccessKeyId},
			{"AWS_SECRET_ACCESS_KEY", c.SecretAccessKey},
			{"AWS_DEFAULT_REGION", region},
			{"AWS_REGION", region},
			{"AWS_ENDPOINT_URL_S3", c.Endpoint},
		} {
			fmt.Fprintf(&b, "%s='%s'\n", kv[0], shellEscape(kv[1]))
		}
		// The physical name is what the tool must address.
		fmt.Fprintf(&b, "# bucket: %s\n", c.BucketName)
		return b.String(), nil
	case "aws-profile":
		return fmt.Sprintf(`[%s]
aws_access_key_id = %s
aws_secret_access_key = %s
region = %s
endpoint_url = %s
# bucket: %s
`, profile, c.AccessKeyId, c.SecretAccessKey, region, c.Endpoint, c.BucketName), nil
	case "rclone":
		return fmt.Sprintf(`[%s]
type = s3
provider = Other
access_key_id = %s
secret_access_key = %s
endpoint = %s
region = %s
force_path_style = true
# bucket: %s
`, profile, c.AccessKeyId, c.SecretAccessKey, c.Endpoint, region, c.BucketName), nil
	}
	return "", &UsageError{fmt.Errorf("--format %q is not env, aws-profile or rclone", format)}
}

// hasControl reports whether s contains a control character — CR, LF, NUL,
// ESC, DEL and the rest — which no credential field legitimately carries.
func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

var storageLsCmd = &cobra.Command{
	Use:   "ls [s3://bucket[/prefix]]",
	Short: "List buckets, or objects in a bucket",
	Long: `With no argument, list the organisation's buckets. With an s3://
location, list what is under it.

By default the listing is shallow: keys directly under the prefix, plus the
prefixes beneath it shown like directories. --recursive lists every object.`,
	Example: `  cloud storage ls
  cloud storage ls s3://pics
  cloud storage ls s3://pics/2026/ --human
  cloud storage ls s3://pics --recursive --quiet    # keys only, for scripts`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return bucketListCmd.RunE(cmd, nil)
		}
		b, u, err := parseRemote(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		objects, prefixes, err := b.Client.List(cmd.Context(), u, lsRecursive)
		if err != nil {
			return storageErr(err)
		}
		return printer.Print(objectRows{objects: objects, prefixes: prefixes, human: lsHuman})
	},
}

var storageStatCmd = &cobra.Command{
	Use:   "stat s3://bucket/key",
	Short: "Show one object's size, type and ETag",
	Example: `  cloud storage stat s3://pics/photo.jpg
  cloud storage stat s3://pics/photo.jpg -o json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		b, u, err := parseRemote(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		o, err := b.Client.Stat(cmd.Context(), u)
		if err != nil {
			return storageErr(err)
		}
		if printer.Format != output.Table {
			return printer.Print(o)
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Key           %s\n", termsafe.String(o.Key))
		fmt.Fprintf(out, "Size          %s (%d bytes)\n", humanBytes(o.Size), o.Size)
		fmt.Fprintf(out, "Content-Type  %s\n", termsafe.String(o.ContentType))
		fmt.Fprintf(out, "ETag          %s\n", termsafe.String(o.ETag))
		fmt.Fprintf(out, "Modified      %s\n", o.LastModified.Local().Format(time.RFC1123))
		return nil
	},
}

var storageCatCmd = &cobra.Command{
	Use:   "cat s3://bucket/key",
	Short: "Stream an object to stdout",
	Long: `Stream one object to stdout, for piping. Nothing is written to disk,
and no progress is printed, so the output is exactly the object's bytes.`,
	Example: `  cloud storage cat s3://pics/notes.txt
  cloud storage cat s3://pics/data.json | jq .
  cloud storage cat s3://pics/archive.tar.gz | tar tz`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		b, u, err := parseRemote(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if u.IsPrefix() {
			return &UsageError{fmt.Errorf("%s names a bucket or prefix, not an object", args[0])}
		}
		_, err = b.Client.Get(cmd.Context(), u, cmd.OutOrStdout())
		return storageErr(err)
	},
}

var storageCpCmd = &cobra.Command{
	Use:   "cp <src> <dst>",
	Short: "Copy objects to, from or within object storage",
	Long: `Copy between this machine and object storage, or between two
locations in storage. Exactly one of the two arguments may be local.

A destination ending in "/" — or naming a bucket — keeps the source's file
name; otherwise the destination is the key to write. --recursive copies a
whole directory or prefix. A source of "-" reads stdin, which needs a
destination key since there is no file name to borrow.

A copy within one bucket is done by the storage layer, so the bytes never come
down to this machine. Between two buckets they are streamed through it, since
each bucket is reached with its own credential.`,
	Example: `  cloud storage cp ./photo.jpg s3://pics/2026/photo.jpg
  cloud storage cp ./site s3://pics/site --recursive
  cloud storage cp s3://pics/photo.jpg ./photo.jpg
  cloud storage cp s3://pics/2026/ ./backup --recursive
  cloud storage cp s3://pics/a.jpg s3://pics/b.jpg

  # "-" reads stdin, so nothing needs a temporary file first
  pg_dump mydb | gzip | cloud storage cp - s3://backups/mydb.sql.gz`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		src, dst := args[0], args[1]
		switch {
		case !s3pkg.IsURI(src) && !s3pkg.IsURI(dst):
			return &UsageError{errors.New("at least one of the two locations must be an s3:// location; use cp(1) for local copies")}
		case s3pkg.IsURI(src) && s3pkg.IsURI(dst):
			return copyRemoteToRemote(cmd, src, dst)
		case !s3pkg.IsURI(src):
			return copyLocalToRemote(cmd, src, dst)
		default:
			return copyRemoteToLocal(cmd, src, dst)
		}
	},
}

func copyLocalToRemote(cmd *cobra.Command, src, dst string) error {
	b, u, err := parseRemote(cmd.Context(), dst)
	if err != nil {
		return err
	}

	// "-" means stdin, so a command can pipe into storage without a temporary
	// file: pg_dump … | cloud storage cp - s3://backups/db.sql. There is no
	// file name to fall back on, so the destination must name the key.
	if src == "-" {
		if u.IsPrefix() {
			return &UsageError{errors.New("reading from stdin needs a destination key, not a prefix — say s3://bucket/name rather than s3://bucket/")}
		}
		if err := b.Client.Put(cmd.Context(), s3pkg.URI{Bucket: b.Physical, Key: u.Key}, cmd.InOrStdin(), ""); err != nil {
			return storageErr(err)
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Uploaded stdin → s3://%s/%s\n", b.Ref, u.Key)
		}
		return nil
	}

	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if !cpRecursive {
			return &UsageError{fmt.Errorf("%s is a directory; pass --recursive to copy it", src)}
		}
		files, err := s3pkg.WalkDir(src)
		if err != nil {
			return err
		}
		plan, err := s3pkg.PlanUpload(files, nil, u.Key, s3pkg.SyncOptions{})
		if err != nil {
			return err
		}
		return runPlan(cmd, b, plan, true)
	}
	key := u.Key
	if u.IsPrefix() {
		key = u.Join(filepath.Base(src)).Key
	}
	// #nosec G304 -- src is the file the user asked to upload.
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := b.Client.Put(cmd.Context(), s3pkg.URI{Bucket: b.Physical, Key: key}, f, s3pkg.ContentType(src)); err != nil {
		return storageErr(err)
	}
	if !flagQuiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "Uploaded %s → s3://%s/%s (%s)\n", src, b.Ref, key, humanBytes(info.Size()))
	}
	return nil
}

func copyRemoteToLocal(cmd *cobra.Command, src, dst string) error {
	b, u, err := parseRemote(cmd.Context(), src)
	if err != nil {
		return err
	}
	if cpRecursive || u.IsPrefix() {
		if !cpRecursive {
			return &UsageError{fmt.Errorf("%s names a prefix; pass --recursive to copy everything under it", src)}
		}
		// A recursive copy takes the key as a directory: s3://b/photo.jpg
		// means photo.jpg/…, never photo.jpg.bak.
		u.Key = s3pkg.DirPrefix(u.Key)
		objects, _, err := b.Client.List(cmd.Context(), u, true)
		if err != nil {
			return storageErr(err)
		}
		plan, err := s3pkg.PlanDownload(objects, dst, u.Key, s3pkg.SyncOptions{})
		if err != nil {
			return err
		}
		return runPlan(cmd, b, plan, false)
	}
	return downloadObject(cmd, b, u, dst)
}

// downloadObject fetches one object to dst: the file itself, or — when dst is
// an existing directory — a file inside it named after the key's last segment.
//
// That name comes from the key, so it is checked like any recursive download:
// a key ending "/.." or, on Windows, "..\x" must not become a path out of dst.
func downloadObject(cmd *cobra.Command, b *bucket, u s3pkg.URI, dst string) error {
	a := s3pkg.Action{Kind: s3pkg.Transfer, Key: u.Key, LocalPath: dst}
	if info, err := os.Stat(dst); err == nil && info.IsDir() {
		name := u.Key[strings.LastIndex(u.Key, "/")+1:]
		path, err := s3pkg.SafeLocalPath(dst, name)
		if err != nil {
			return &UsageError{fmt.Errorf("cannot name a local file after %s: %w — give the destination file name instead of a directory", u, err)}
		}
		a.LocalPath, a.Root, a.Rel = path, dst, filepath.FromSlash(name)
	}
	return runPlan(cmd, b, []s3pkg.Action{a}, false)
}

func copyRemoteToRemote(cmd *cobra.Command, src, dst string) error {
	// One object at a time between two remote locations. --recursive used to
	// be accepted and ignored here, which then failed on a key that did not
	// exist; saying so is better than a "not found" for a prefix that is there.
	if cpRecursive {
		return &UsageError{errors.New("--recursive is not supported between two s3:// locations; copy one object at a time, or sync through a local directory")}
	}
	if u, err := s3pkg.ParseURI(src); err == nil && u.IsPrefix() {
		return &UsageError{fmt.Errorf("%s names a bucket or prefix; a copy between two s3:// locations takes one object", src)}
	}
	sb, su, err := parseRemote(cmd.Context(), src)
	if err != nil {
		return err
	}
	db, du, err := parseRemoteReusing(cmd.Context(), dst, sb)
	if err != nil {
		return err
	}
	return copyBetween(cmd, sb, su, db, du)
}

// parseRemoteReusing is parseRemote, except that when arg names the bucket
// already resolved as have it reuses that resolution instead of asking the
// platform for the same credential twice.
func parseRemoteReusing(ctx context.Context, arg string, have *bucket) (*bucket, s3pkg.URI, error) {
	u, err := s3pkg.ParseURI(arg)
	if err != nil {
		return nil, s3pkg.URI{}, &UsageError{err}
	}
	if have != nil && (u.Bucket == have.Ref || u.Bucket == have.Physical) {
		u.Bucket = have.Physical
		return have, u, nil
	}
	return parseRemote(ctx, arg)
}

// remoteDestKey is the key a remote→remote copy writes: du's key, or the
// source's name under it when du is a prefix.
func remoteDestKey(su, du s3pkg.URI) string {
	if du.IsPrefix() {
		return du.Join((s3pkg.Object{Key: su.Key}).Name()).Key
	}
	return du.Key
}

// copyBetween copies one object between two resolved locations.
func copyBetween(cmd *cobra.Command, sb *bucket, su s3pkg.URI, db *bucket, du s3pkg.URI) error {
	key := remoteDestKey(su, du)
	// Same bucket: let the storage layer do it and keep the bytes there.
	if sb.Physical == db.Physical {
		if err := sb.Client.Copy(cmd.Context(), su, s3pkg.URI{Bucket: db.Physical, Key: key}); err != nil {
			return storageErr(err)
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Copied within %s: %s → %s\n", sb.Ref, su.Key, key)
		}
		return nil
	}
	// Different buckets, each with its own credential: stream through.
	if err := streamBetween(
		func(w io.Writer) error {
			_, err := sb.Client.Get(cmd.Context(), su, w)
			return err
		},
		func(r io.Reader) error {
			return db.Client.Put(cmd.Context(), s3pkg.URI{Bucket: db.Physical, Key: key}, r, s3pkg.ContentType(su.Key))
		},
	); err != nil {
		return storageErr(err)
	}
	if !flagQuiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "Copied s3://%s/%s → s3://%s/%s\n", sb.Ref, su.Key, db.Ref, key)
	}
	return nil
}

// streamBetween pipes what get writes into put, and makes each side's failure
// the other's.
//
// Both halves matter. If the download fails part-way and the pipe is merely
// closed, the upload sees a clean end of stream and stores a truncated object
// as though it were whole — so the writer is closed with the error, and the
// upload fails with it. If the upload fails before reading everything, nobody
// is left reading the pipe and the download would block on its next write for
// ever — so the reader is closed with the error, which unblocks it.
//
// The download's error is reported in preference: when both fail, the upload
// usually failed because the download did.
func streamBetween(get func(io.Writer) error, put func(io.Reader) error) error {
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := get(pw)
		_ = pw.CloseWithError(err) // a nil error closes with io.EOF
		errc <- err
	}()
	putErr := put(pr)
	if putErr != nil {
		_ = pr.CloseWithError(putErr)
	} else {
		_ = pr.Close()
	}
	if getErr := <-errc; getErr != nil && !errors.Is(getErr, putErr) {
		return getErr
	}
	return putErr
}

var storageSyncCmd = &cobra.Command{
	Use:   "sync <src> <dst>",
	Short: "Make a destination match a source",
	Long: `Copy what has changed, and nothing else. A file is transferred when
its size differs, or when sizes match and the checksums differ.

One case cannot be checked: an object stored in several parts has an ETag that
hashes its parts rather than its contents, so a same-size file is left alone
and --dry-run says so. Sizes still catch every change that alters length.

--delete removes what is at the destination with no counterpart at the source,
in either direction: objects under the destination prefix when uploading,
files under the destination directory when downloading — never anything
outside it, and never a directory or a symlink. Transfers finish before any
deletion, so an interrupted sync never leaves the destination short. Whenever
a sync would delete anything it lists a sample and asks you to confirm — by
typing the bucket name for objects, or the number of files for local files;
--yes skips that in scripts. A source with nothing in it at all is refused
under --delete — that is almost always a wrong path, and it would empty the
destination — unless --allow-empty-source says it is meant.

A remote location is a directory: s3://pics/site means site/…, never
site.html.`,
	Example: `  cloud storage sync ./site s3://pics/site
  cloud storage sync ./site s3://pics/site --delete
  cloud storage sync ./site s3://pics/site --delete --yes
  cloud storage sync ./site s3://pics/site --dry-run
  cloud storage sync s3://pics/site ./backup`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		src, dst := args[0], args[1]
		opts := s3pkg.SyncOptions{Delete: syncDelete}
		switch {
		case !s3pkg.IsURI(src) && s3pkg.IsURI(dst):
			b, u, err := parseRemote(cmd.Context(), dst)
			if err != nil {
				return err
			}
			files, err := s3pkg.WalkDir(src)
			if err != nil {
				return err
			}
			if syncDelete && len(files) == 0 && !syncAllowEmpty && !syncDryRun {
				return &UsageError{fmt.Errorf("%s contains no files, so --delete would remove everything under %s; check the path, or pass --allow-empty-source if emptying it is the intent", src, dst)}
			}
			u.Key = s3pkg.DirPrefix(u.Key)
			remote, _, err := b.Client.List(cmd.Context(), u, true)
			if err != nil {
				return storageErr(err)
			}
			plan, err := s3pkg.PlanUpload(files, remote, u.Key, opts)
			if err != nil {
				return err
			}
			return runPlan(cmd, b, plan, true)
		case s3pkg.IsURI(src) && !s3pkg.IsURI(dst):
			b, u, err := parseRemote(cmd.Context(), src)
			if err != nil {
				return err
			}
			u.Key = s3pkg.DirPrefix(u.Key)
			remote, _, err := b.Client.List(cmd.Context(), u, true)
			if err != nil {
				return storageErr(err)
			}
			// The mirror image of the empty-directory check above: a prefix
			// with nothing under it is almost always a typo, and --delete
			// would then remove every file in the local directory.
			if syncDelete && len(remote) == 0 && !syncAllowEmpty && !syncDryRun {
				return &UsageError{fmt.Errorf("nothing is stored under %s, so --delete would remove every file in %s; check the location, or pass --allow-empty-source if emptying it is the intent", src, dst)}
			}
			plan, err := s3pkg.PlanDownload(remote, dst, u.Key, opts)
			if err != nil {
				return err
			}
			return runPlan(cmd, b, plan, false)
		default:
			return &UsageError{errors.New("sync copies between a local directory and an s3:// location; exactly one side must be local")}
		}
	},
}

// runPlan prints a plan and, unless --dry-run, carries it out.
func runPlan(cmd *cobra.Command, b *bucket, plan []s3pkg.Action, upload bool) error {
	transfers, skips, removes, bytes := s3pkg.Counts(plan)
	errOut := cmd.ErrOrStderr()
	// A key that would write outside the target directory is skipped, and
	// said so even under --quiet: it is a file the user asked for and has not
	// got, and possibly someone trying to plant one.
	var unsafe int
	for _, a := range plan {
		if a.Unsafe {
			unsafe++
			fmt.Fprintf(errOut, "warning: skipped %s — its key would write outside the target directory\n", termsafe.String(a.Key))
		}
	}
	if syncDryRun {
		for _, a := range plan {
			fmt.Fprintf(cmd.OutOrStdout(), "%-8s %s — %s\n", a.Kind, termsafe.String(a.Key), termsafe.String(a.Reason))
		}
		fmt.Fprintf(errOut, "\nWould transfer %d, skip %d, remove %d (%s). Nothing was changed.\n",
			transfers, skips, removes, humanBytes(bytes))
		return nil
	}
	if removes > 0 {
		var keys []string
		for _, a := range plan {
			if a.Kind == s3pkg.Remove {
				keys = append(keys, a.Key)
			}
		}
		// What is about to go, and so what the person must type, depends on
		// the direction: objects in a bucket for an upload, files on this
		// machine for a download. Saying "bucket" for the second would name
		// the one place nothing is being deleted from.
		what := fmt.Sprintf("%d object(s) in %s", removes, b.Ref)
		action := fmt.Sprintf("permanently delete %d object(s) from bucket %q", removes, b.Ref)
		answer := b.Ref
		if !upload {
			dir := localRemovalDir(plan)
			what = fmt.Sprintf("%d local file(s) under %s", removes, dir)
			action = fmt.Sprintf("permanently delete %d local file(s) under %s", removes, dir)
			answer = strconv.Itoa(removes)
		}
		if !syncYes {
			fmt.Fprintf(errOut, "%s are not at the source and will be deleted:\n", what)
			sampleKeys(errOut, keys, 5)
		}
		if err := confirmAction(cmd, syncYes, action, answer); err != nil {
			return err
		}
	}
	if !flagQuiet && (transfers+removes) > 0 {
		fmt.Fprintf(errOut, "Transferring %d file(s), %s", transfers, humanBytes(bytes))
		if removes > 0 {
			fmt.Fprintf(errOut, "; removing %d", removes)
		}
		fmt.Fprintln(errOut)
	}
	var progress s3pkg.Progress
	if !flagQuiet {
		progress = func(a s3pkg.Action, _, _ int64) {
			if a.Kind == s3pkg.Transfer {
				fmt.Fprintf(errOut, "  %s (%s)\n", termsafe.String(a.Key), humanBytes(a.Size))
			}
		}
	}
	var err error
	if upload {
		err = b.Client.RunUpload(cmd.Context(), b.Physical, plan, progress)
	} else {
		err = b.Client.RunDownload(cmd.Context(), b.Physical, plan, progress)
	}
	if err != nil {
		return storageErr(err)
	}
	if !flagQuiet && transfers+removes == 0 {
		fmt.Fprintf(errOut, "Nothing to do — %d file(s) already match.\n", skips-unsafe)
	}
	if unsafe > 0 {
		return fmt.Errorf("%d object(s) were not downloaded because their keys would write outside the target directory", unsafe)
	}
	return nil
}

// localRemovalDir is the directory a download plan removes files from.
func localRemovalDir(plan []s3pkg.Action) string {
	for _, a := range plan {
		if a.Kind == s3pkg.Remove && a.Root != "" {
			return a.Root
		}
	}
	return "the destination"
}

var storageMvCmd = &cobra.Command{
	Use:   "mv <src> <dst>",
	Short: "Move an object (copy, then delete the source)",
	Long: `Move an object. This is a copy followed by a delete of the source,
and the delete only happens once the copy has succeeded.

There is no atomic move in S3, so an interruption between the two leaves the
object at both locations rather than at neither — the safe direction.

mv moves one object or file. It does not read stdin ("-"), since there is no
source to remove afterwards, and it refuses a move onto itself, which would
copy the object over itself and then delete it.`,
	Example: `  cloud storage mv s3://pics/old.jpg s3://pics/new.jpg
  cloud storage mv ./photo.jpg s3://pics/photo.jpg
  cloud storage mv s3://pics/photo.jpg ./photo.jpg`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		src, dst := args[0], args[1]
		srcRemote, dstRemote := s3pkg.IsURI(src), s3pkg.IsURI(dst)
		switch {
		case src == "-":
			return &UsageError{errors.New("mv cannot move stdin; use `cloud storage cp - s3://…`")}
		case !srcRemote && !dstRemote:
			return &UsageError{errors.New("at least one of the two locations must be an s3:// location; use mv(1) for local moves")}
		case !srcRemote:
			if err := copyLocalToRemote(cmd, src, dst); err != nil {
				return err
			}
			if err := os.Remove(src); err != nil {
				return err
			}
		default:
			// The source is resolved once and reused for the delete: asking
			// the platform again would be a second credential fetch, and a
			// second chance for the answer to differ.
			sb, su, err := parseRemote(cmd.Context(), src)
			if err != nil {
				return err
			}
			if su.IsPrefix() {
				return &UsageError{fmt.Errorf("%s names a bucket or prefix; mv moves one object", src)}
			}
			if dstRemote {
				db, du, err := parseRemoteReusing(cmd.Context(), dst, sb)
				if err != nil {
					return err
				}
				if sb.Physical == db.Physical && su.Key == remoteDestKey(su, du) {
					return &UsageError{fmt.Errorf("%s and %s are the same object; nothing to move", src, dst)}
				}
				if err := copyBetween(cmd, sb, su, db, du); err != nil {
					return err
				}
			} else if err := downloadObject(cmd, sb, su, dst); err != nil {
				return err
			}
			if err := sb.Client.Delete(cmd.Context(), su); err != nil {
				return storageErr(err)
			}
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed %s\n", src)
		}
		return nil
	},
}

var storageRmCmd = &cobra.Command{
	Use:   "rm s3://bucket/key",
	Short: "Delete objects",
	Long: `Delete one object, or everything under a prefix with --recursive.

A recursive delete takes the key as a directory: s3://pics/site --recursive
deletes site/… and nothing else — not site.html, not site2/, and not an object
named exactly "site" (delete that one without --recursive).

It shows the prefix and a sample of what it would remove and asks you to type
the count, because a prefix is easy to mistype and there is no undo. --yes
skips the prompt for scripts.`,
	Example: `  cloud storage rm s3://pics/old.jpg
  cloud storage rm s3://pics/2025/ --recursive
  cloud storage rm s3://pics/2025/ --recursive --yes`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		b, u, err := parseRemote(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if !rmRecursive {
			if u.IsPrefix() {
				return &UsageError{fmt.Errorf("%s names a bucket or prefix; pass --recursive to delete everything under it", args[0])}
			}
			if err := b.Client.Delete(cmd.Context(), u); err != nil {
				return storageErr(err)
			}
			if !flagQuiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %s\n", args[0])
			}
			return nil
		}
		// "site" means the directory site/, never site.html or site2/….
		u.Key = s3pkg.DirPrefix(u.Key)
		where := (s3pkg.URI{Bucket: b.Ref, Key: u.Key}).String()
		objects, _, err := b.Client.List(cmd.Context(), u, true)
		if err != nil {
			return storageErr(err)
		}
		if len(objects) == 0 {
			if !flagQuiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "Nothing under %s\n", where)
			}
			return nil
		}
		keys := make([]string, len(objects))
		var total int64
		for i, o := range objects {
			keys[i] = o.Key
			total += o.Size
		}
		if !rmYes {
			fmt.Fprintf(cmd.ErrOrStderr(), "Under %s: %d object(s), %s, including\n", where, len(keys), humanBytes(total))
			sampleKeys(cmd.ErrOrStderr(), keys, 5)
		}
		if err := confirmAction(cmd, rmYes,
			fmt.Sprintf("permanently delete %d object(s) under %s", len(keys), where), strconv.Itoa(len(keys))); err != nil {
			return err
		}
		if err := b.Client.DeleteMany(cmd.Context(), b.Physical, keys); err != nil {
			return storageErr(err)
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %d object(s)\n", len(keys))
		}
		return nil
	},
}

var storagePresignCmd = &cobra.Command{
	Use:   "presign s3://bucket/key",
	Short: "Make a time-limited URL for one object",
	Long: `Print a URL that grants access to one object for a while, without a
credential — for sharing a file, or letting a service upload one.

The URL is signed on this machine by default, which needs no API call. Pass
--platform to have the platform mint it instead; use that if a locally signed
URL is ever refused by the storage layer.

--method put returns a URL that accepts an upload of that key.`,
	Example: `  cloud storage presign s3://pics/photo.jpg
  cloud storage presign s3://pics/photo.jpg --expires 24h
  cloud storage presign s3://pics/upload.jpg --method put --expires 15m
  cloud storage presign s3://pics/photo.jpg --platform`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		method := strings.ToLower(presignMethod)
		if method != "get" && method != "put" {
			return &UsageError{fmt.Errorf("--method %q is not get or put", presignMethod)}
		}
		if presignExpires <= 0 || presignExpires > 7*24*time.Hour {
			return &UsageError{errors.New("--expires must be between 1s and 168h (7 days)")}
		}
		u, err := s3pkg.ParseURI(args[0])
		if err != nil {
			return &UsageError{err}
		}
		if u.IsPrefix() {
			return &UsageError{fmt.Errorf("%s names a bucket or prefix, not an object", args[0])}
		}
		// A version can only be addressed through the platform: signing one
		// locally would need the versionId in the request, which this client
		// does not construct.
		if presignVersionID != "" && !presignViaAPIFlag {
			return &UsageError{errors.New("--version-id needs --platform: a link to one specific version is minted by the platform, not signed locally")}
		}
		if presignViaAPIFlag {
			return presignViaPlatform(cmd, u, method)
		}
		b, ru, err := parseRemote(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		var url string
		if method == "put" {
			url, err = b.Client.PresignPut(cmd.Context(), ru, presignExpires)
		} else {
			url, err = b.Client.Presign(cmd.Context(), ru, presignExpires)
		}
		if err != nil {
			return storageErr(err)
		}
		fmt.Fprintln(cmd.OutOrStdout(), url)
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Valid until %s\n", time.Now().Add(presignExpires).Local().Format(time.RFC1123))
		}
		return nil
	},
}

// presignViaPlatform asks the API to mint the URL, for the case where a
// locally signed one is refused.
func presignViaPlatform(cmd *cobra.Command, u s3pkg.URI, method string) error {
	org, err := requireOrg()
	if err != nil {
		return err
	}
	c, _, err := apiClient()
	if err != nil {
		return err
	}
	seconds := int(presignExpires.Seconds())
	m := api.PresignRequestMethod(strings.ToUpper(method))
	body := api.PostOrgsOrgBucketsBucketPresignJSONRequestBody{Key: u.Key, Method: &m, ExpiresIn: &seconds}
	if presignVersionID != "" {
		body.VersionId = &presignVersionID
	}
	res, err := c.PostOrgsOrgBucketsBucketPresignWithResponse(cmd.Context(), org, u.Bucket, body)
	if err != nil {
		return reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return err
	}
	p, err := decoded(res.JSON200)
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), p.Url)
	if !flagQuiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "Valid until %s\n", p.ExpiresAt.Local().Format(time.RFC1123))
	}
	return nil
}

func init() {
	bucketCreateCmd.Flags().StringVar(&bucketCreateRegion, "region", "", "region name (default from context / CLOUD_REGION)")
	bucketCreateCmd.Flags().StringVar(&bucketCreateSize, "size", "", "pricing tier (see /pricing)")
	bucketCreateCmd.Flags().BoolVar(&flagWait, "wait", false, "wait until the bucket is ready")
	bucketCreateCmd.Flags().DurationVar(&flagTimeout, "timeout", 5*time.Minute, "how long --wait waits")

	bucketDeleteCmd.Flags().BoolVarP(&bucketDeleteYes, "yes", "y", false, "skip the confirmation (scripts)")
	bucketCredentialsCmd.Flags().StringVar(&bucketCredFormat, "format", "env", "env, aws-profile or rclone")

	storageLsCmd.Flags().BoolVarP(&lsRecursive, "recursive", "r", false, "list every object, not just this level")
	storageLsCmd.Flags().BoolVar(&lsHuman, "human", false, "print sizes as KiB/MiB/GiB")

	storageCpCmd.Flags().BoolVarP(&cpRecursive, "recursive", "r", false, "copy a directory or prefix")

	storageSyncCmd.Flags().BoolVar(&syncDelete, "delete", false, "remove what is at the destination but not at the source (objects, or local files when downloading)")
	storageSyncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "print what would move, change nothing")
	storageSyncCmd.Flags().BoolVarP(&syncYes, "yes", "y", false, "skip the confirmation before --delete removes anything (scripts)")
	storageSyncCmd.Flags().BoolVar(&syncAllowEmpty, "allow-empty-source", false, "let --delete run when the source has nothing in it, emptying the destination")

	storageRmCmd.Flags().BoolVarP(&rmRecursive, "recursive", "r", false, "delete everything under a prefix")
	storageRmCmd.Flags().BoolVarP(&rmYes, "yes", "y", false, "skip the confirmation (scripts)")

	storagePresignCmd.Flags().DurationVar(&presignExpires, "expires", time.Hour, "how long the URL stays valid (max 168h)")
	storagePresignCmd.Flags().StringVar(&presignMethod, "method", "get", "get for downloading, put for uploading")
	storagePresignCmd.Flags().BoolVar(&presignViaAPIFlag, "platform", false, "have the platform mint the URL instead of signing locally")
	storagePresignCmd.Flags().StringVar(&presignVersionID, "version-id", "", "link to one specific version (needs --platform, GET only)")

	bucketUpdateCmd.Flags().StringVar(&bucketVersioning, "versioning", "", "on or off")
	bucketUpdateCmd.Flags().StringVar(&bucketPublic, "public", "", "on or off — every object readable by anyone")
	bucketUpdateCmd.Flags().StringArrayVar(&bucketAddPrefix, "public-prefix", nil, "open one folder to the public (repeatable)")
	bucketUpdateCmd.Flags().StringArrayVar(&bucketDelPrefix, "remove-public-prefix", nil, "close a folder again (repeatable)")
	bucketUpdateCmd.Flags().BoolVarP(&bucketUpdateYes, "yes", "y", false, "skip the confirmation when opening access or turning versioning off (scripts)")

	bucketKeysAddCmd.Flags().StringVar(&keyLabel, "label", "", "a name to recognise this key by (max 60 characters)")
	bucketKeysRevokeCmd.Flags().BoolVarP(&keyRevokeYes, "yes", "y", false, "skip the confirmation (scripts)")
	bucketKeysCmd.AddCommand(bucketKeysListCmd, bucketKeysAddCmd, bucketKeysRevokeCmd)

	bucketDomainsRemoveCmd.Flags().BoolVarP(&bucketDomainYes, "yes", "y", false, "skip the confirmation (scripts)")
	bucketDomainsCmd.AddCommand(bucketDomainsListCmd, bucketDomainsAddCmd, bucketDomainsRemoveCmd)

	bucketCmd.AddCommand(bucketListCmd, bucketCreateCmd, bucketGetCmd, bucketDeleteCmd, bucketCredentialsCmd,
		bucketUpdateCmd, bucketKeysCmd, bucketDomainsCmd)
	storageVersionsCmd.Flags().BoolVar(&lsHuman, "human", false, "print sizes as KiB/MiB/GiB")
	// Not MarkFlagRequired: the command's own check names the command that
	// lists the ids, which cobra's "required flag not set" cannot.
	storageRestoreCmd.Flags().StringVar(&restoreVersionID, "version-id", "", "the version to put back (required; see `cloud storage versions`)")

	storageCmd.AddCommand(storageListCmd, bucketCmd, storageLsCmd, storageCpCmd, storageSyncCmd, storageMvCmd,
		storageRmCmd, storageCatCmd, storageStatCmd, storagePresignCmd,
		storageVersionsCmd, storageRestoreCmd)
	rootCmd.AddCommand(storageCmd)
}

// printBucketAccess reports what is public and what is versioned. Both are
// states a person needs to be able to see without reading JSON, and public
// access especially: a bucket that anyone on the internet can read should
// never be a surprise discovered later.
func printBucketAccess(cmd *cobra.Command, b *api.Bucket) {
	w := cmd.ErrOrStderr()
	versioning := "off"
	if b.Versioning {
		versioning = "on"
	}
	fmt.Fprintf(w, "Versioning   %s\n", versioning)
	if b.ReadOnly {
		fmt.Fprintln(w, "Read-only    yes — over the storage limit, so its keys cannot write until usage drops")
	}
	switch {
	case b.PublicAccess:
		fmt.Fprintln(w, "Public       yes — every object is readable by anyone on the internet")
	case len(b.PublicPrefixes) > 0:
		fmt.Fprintf(w, "Public       no, except these folders: %s\n", termsafe.String(strings.Join(b.PublicPrefixes, ", ")))
	default:
		fmt.Fprintln(w, "Public       no")
	}
}

// onOff parses a flag that may only be on or off, so that --public maybe is a
// usage error rather than a silent no-op.
func onOff(flag, value string) (bool, error) {
	switch strings.ToLower(value) {
	case "on", "true", "yes":
		return true, nil
	case "off", "false", "no":
		return false, nil
	}
	return false, &UsageError{fmt.Errorf("--%s %q is not on or off", flag, value)}
}

var bucketUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Change versioning or public access on a bucket",
	Long: `Turn object versioning on or off, and choose what the public can read.

--public on makes every object in the bucket readable by anyone on the
internet; the bucket still cannot be listed, but any object whose key someone
knows or guesses is fetchable. --public-prefix opens one folder while the rest
of the bucket stays private, which is usually what a website or an asset
folder wants.

Both prefix flags are repeatable, and they are applied to the folders the
bucket already has, so adding one does not remove the others.

Anything that opens access asks you to type the bucket name, because it takes
effect immediately and cannot be undone for anyone who has already fetched the
object. So does --versioning off, after which an overwrite or delete keeps no
earlier version. Use --yes in scripts.

The platform proves a public rule before recording it: it writes a probe
object, fetches it without credentials and deletes it. If your region cannot
honour the rule, the change is refused and the reason says so.`,
	Example: `  cloud storage bucket update photos --versioning on
  cloud storage bucket update photos --public-prefix site --public-prefix assets
  cloud storage bucket update photos --remove-public-prefix assets
  cloud storage bucket update photos --public on --yes
  cloud storage bucket update photos --public off`,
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
		body := api.PatchOrgsOrgBucketsBucketJSONRequestBody{}
		changed := false
		if cmd.Flags().Changed("versioning") {
			on, err := onOff("versioning", bucketVersioning)
			if err != nil {
				return err
			}
			body.Versioning = &on
			changed = true
		}
		opens := false
		if cmd.Flags().Changed("public") {
			on, err := onOff("public", bucketPublic)
			if err != nil {
				return err
			}
			body.PublicAccess = &on
			changed = true
			opens = opens || on
		}

		// The prefix list is replaced wholesale by the API, so build the new
		// one from what the bucket has now rather than from nothing.
		if len(bucketAddPrefix) > 0 || len(bucketDelPrefix) > 0 {
			cur, err := bucketPublicPrefixes(cmd.Context(), c, org, args[0])
			if err != nil {
				return err
			}
			next, added := mergePrefixes(cur, bucketAddPrefix, bucketDelPrefix)
			body.PublicPrefixes = &next
			changed = true
			opens = opens || added
		}
		if !changed {
			return &UsageError{errors.New("nothing to change — pass --versioning, --public, --public-prefix or --remove-public-prefix")}
		}

		versioningOff := body.Versioning != nil && !*body.Versioning
		if (opens || versioningOff) && !bucketUpdateYes {
			if err := confirmBucketUpdate(cmd, args[0], body, opens, versioningOff); err != nil {
				return err
			}
		}

		res, err := c.PatchOrgsOrgBucketsBucketWithResponse(cmd.Context(), org, args[0], body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		b, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		if !flagQuiet && printer.Format == output.Table {
			fmt.Fprintf(cmd.ErrOrStderr(), "Updated %s.\n", b.Name)
			printBucketAccess(cmd, b)
			return nil
		}
		return printer.Print(bucketRows{*b})
	},
}

// bucketPublicPrefixes reads the folders currently open, because the API
// replaces the whole list and the CLI must not silently drop the others.
func bucketPublicPrefixes(ctx context.Context, c *api.ClientWithResponses, org, ref string) ([]string, error) {
	res, err := c.GetOrgsOrgBucketsBucketWithResponse(ctx, org, ref)
	if err != nil {
		return nil, reachErr(err)
	}
	if err := apiErr(res.StatusCode(), res.Body); err != nil {
		return nil, err
	}
	b, err := decoded(res.JSON200)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), b.PublicPrefixes...), nil
}

// mergePrefixes applies additions and removals to the current list, and
// reports whether anything new was opened. Prefixes are compared with their
// slashes trimmed, the way the platform stores them, so "site" and "/site/"
// are the same folder.
func mergePrefixes(current, add, remove []string) ([]string, bool) {
	trim := func(s string) string { return strings.Trim(strings.TrimSpace(s), "/") }
	have := make([]string, 0, len(current)+len(add))
	seen := map[string]bool{}
	for _, p := range current {
		t := trim(p)
		if t != "" && !seen[t] {
			seen[t] = true
			have = append(have, t)
		}
	}
	opened := false
	for _, p := range add {
		t := trim(p)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		have = append(have, t)
		opened = true
	}
	drop := map[string]bool{}
	for _, p := range remove {
		drop[trim(p)] = true
	}
	out := make([]string, 0, len(have))
	for _, p := range have {
		if !drop[p] {
			out = append(out, p)
		}
	}
	return out, opened
}

// confirmBucketUpdate spells out what an update does before it does it — what
// becomes public, and what turning versioning off gives up — and asks for the
// bucket's name once, whichever of the two it is.
func confirmBucketUpdate(cmd *cobra.Command, name string, body api.PatchOrgsOrgBucketsBucketJSONRequestBody, opens, versioningOff bool) error {
	w := cmd.ErrOrStderr()
	var actions []string
	if opens {
		if body.PublicAccess != nil && *body.PublicAccess {
			fmt.Fprintf(w, "Every object in %s becomes readable by anyone on the internet, immediately.\n", name)
		}
		if body.PublicPrefixes != nil && len(*body.PublicPrefixes) > 0 {
			for _, p := range *body.PublicPrefixes {
				fmt.Fprintf(w, "Everything under %s/ becomes readable by anyone on the internet, immediately.\n", p)
			}
		}
		fmt.Fprintln(w, "Anyone who fetches an object while it is public keeps their copy; closing access later does not undo that.")
		if body.PublicAccess != nil && *body.PublicAccess {
			actions = append(actions, fmt.Sprintf("make bucket %q publicly readable", name))
		} else {
			actions = append(actions, fmt.Sprintf("make folders in bucket %q publicly readable", name))
		}
	}
	if versioningOff {
		fmt.Fprintf(w, "With versioning off, an object in %s that is overwritten or deleted from now on keeps no earlier version to restore.\n", name)
		actions = append(actions, fmt.Sprintf("turn versioning off for bucket %q", name))
	}
	return confirmAction(cmd, false, strings.Join(actions, " and "), name)
}

// ── object versions ─────────────────────────────────────────────────────────

type versionRows []api.ObjectVersion

func (r versionRows) Columns() []string {
	return []string{"VERSION", "MODIFIED", "SIZE", "LATEST", "STATE"}
}
func (r versionRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, v := range r {
		modified := ""
		if v.LastModified != "" {
			if t, err := time.Parse(time.RFC3339, v.LastModified); err == nil {
				modified = t.Local().Format("2006-01-02 15:04")
			} else {
				modified = v.LastModified
			}
		}
		size, state := strconv.FormatInt(int64(v.Size), 10), "stored"
		if v.DeleteMarker {
			// A delete marker records that the key was deleted. It has no
			// content, so a size would be a fiction.
			size, state = "", "deleted"
		} else if lsHuman {
			size = humanBytes(int64(v.Size))
		}
		latest := ""
		if v.IsLatest {
			latest = "yes"
		}
		out[i] = []string{v.VersionId, modified, size, latest, state}
	}
	return out
}
func (r versionRows) IDs() []string {
	out := make([]string, len(r))
	for i, v := range r {
		out[i] = v.VersionId
	}
	return out
}

var storageVersionsCmd = &cobra.Command{
	Use:   "versions s3://bucket/key",
	Short: "List an object's versions, newest first",
	Long: `List every version the storage layer holds for one object.

Versions exist only while versioning is on for the bucket — see
"cloud storage bucket update <name> --versioning on". An object that was
never versioned lists nothing, which is not an error.

A row marked "deleted" is a delete marker: the record of the key being
deleted, with no content behind it. The version beneath it still exists and
can be restored.`,
	Example: `  cloud storage versions s3://pics/site/index.html
  cloud storage versions s3://pics/site/index.html --human
  cloud storage versions s3://pics/photo.jpg -o json | jq -r '.versions[0].versionId'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		u, err := s3pkg.ParseURI(args[0])
		if err != nil {
			return &UsageError{err}
		}
		if u.IsPrefix() {
			return &UsageError{fmt.Errorf("%s names a bucket or prefix, not an object", args[0])}
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.GetOrgsOrgBucketsBucketVersionsWithResponse(cmd.Context(), org, u.Bucket,
			&api.GetOrgsOrgBucketsBucketVersionsParams{Key: u.Key})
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
		if printer.Format != output.Table {
			return printer.Print(list)
		}
		if len(list.Versions) == 0 && !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "No versions for %s. Versioning must be on before a change keeps its predecessor: `cloud storage bucket update %s --versioning on`.\n", args[0], u.Bucket)
			return nil
		}
		return printer.Print(versionRows(list.Versions))
	},
}

var storageRestoreCmd = &cobra.Command{
	Use:   "restore s3://bucket/key --version-id <id>",
	Short: "Put a previous version back",
	Long: `Copy a previous version back onto the key, making it current.

Nothing is lost: the copy becomes a new version, so the version you restored
from and the one you replaced both remain. Restoring is therefore safe to
repeat, and reversible by restoring the other way.

Find the version id with "cloud storage versions".`,
	Example: `  cloud storage versions s3://pics/site/index.html
  cloud storage restore s3://pics/site/index.html --version-id 3AbCdEf...`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if restoreVersionID == "" {
			return &UsageError{errors.New("--version-id is required; list them with `cloud storage versions <location>`")}
		}
		u, err := s3pkg.ParseURI(args[0])
		if err != nil {
			return &UsageError{err}
		}
		if u.IsPrefix() {
			return &UsageError{fmt.Errorf("%s names a bucket or prefix, not an object", args[0])}
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.PostOrgsOrgBucketsBucketRestoreWithResponse(cmd.Context(), org, u.Bucket,
			api.PostOrgsOrgBucketsBucketRestoreJSONRequestBody{Key: u.Key, VersionId: restoreVersionID})
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Restored %s from version %s. That copy is now the current version, and the one it replaced is still in the history.\n", args[0], restoreVersionID)
		}
		return nil
	},
}

// ── access keys ─────────────────────────────────────────────────────────────

type keyRows []api.AccessKey

func (r keyRows) Columns() []string { return []string{"ID", "ACCESS KEY", "LABEL", "CREATED"} }
func (r keyRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, k := range r {
		created := k.CreatedAt
		if t, err := time.Parse(time.RFC3339, k.CreatedAt); err == nil {
			created = t.Local().Format("2006-01-02 15:04")
		}
		out[i] = []string{k.Id, k.AccessKeyId, k.Label, created}
	}
	return out
}
func (r keyRows) IDs() []string {
	out := make([]string, len(r))
	for i, k := range r {
		out[i] = k.Id
	}
	return out
}

var bucketKeysCmd = &cobra.Command{
	Use:   "keys",
	Short: "Access keys for the organisation's storage",
	Long: `The key pairs that reach this organisation's buckets.

They belong to the organisation, not to one bucket, so a key listed here works
for every bucket the organisation owns. At most two can be active at once and
at least one must remain, which is what makes rotation possible without an
outage: add the second, move your systems over, then revoke the first.

Changes take about a minute to reach the storage servers.`,
	Example: `  cloud storage bucket keys list photos
  cloud storage bucket keys add photos --label ci
  cloud storage bucket keys revoke photos <id>`,
}

var bucketKeysListCmd = &cobra.Command{
	Use:   "list <bucket>",
	Short: "List the active access keys",
	Long: `List the organisation's active key pairs. Secrets are not shown —
they exist only in the response that created them.`,
	Example: `  cloud storage bucket keys list photos
  cloud storage bucket keys list photos -o json`,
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
		res, err := c.GetOrgsOrgBucketsBucketKeysWithResponse(cmd.Context(), org, args[0], nil)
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
		return printer.Print(keyRows(list.Items))
	},
}

var bucketKeysAddCmd = &cobra.Command{
	Use:   "add <bucket>",
	Short: "Add an access key pair",
	Long: `Create a second key pair so you can rotate without an outage: add
this one, move your systems onto it, then revoke the old one.

The secret is shown once, here, and the platform cannot show it again. Put it
somewhere before you close the terminal.

Two pairs may be active at a time, so adding a third is refused until one is
revoked. The new key works within about a minute.`,
	Example: `  cloud storage bucket keys add photos
  cloud storage bucket keys add photos --label "ci deploy"
  cloud storage bucket keys add photos -o json | jq -r .secretAccessKey`,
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
		body := api.PostOrgsOrgBucketsBucketKeysJSONRequestBody{}
		if keyLabel != "" {
			body.Label = &keyLabel
		}
		res, err := c.PostOrgsOrgBucketsBucketKeysWithResponse(cmd.Context(), org, args[0], body)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		k, err := decoded(res.JSON201)
		if err != nil {
			return err
		}
		if printer.Format != output.Table {
			return printer.Print(k)
		}
		// The secret goes to stdout so it can be captured; everything else is
		// commentary and goes to stderr, so `… | tee key.txt` gets the key and
		// not the prose.
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "%s\n%s\n", k.AccessKeyId, k.SecretAccessKey)
		if !flagQuiet {
			w := cmd.ErrOrStderr()
			fmt.Fprintf(w, "\nKey %s added.\n", termsafe.String(k.Id))
			fmt.Fprintln(w, "The secret above is shown once and cannot be retrieved again.")
			if k.Note != nil && *k.Note != "" {
				fmt.Fprintf(w, "%s\n", termsafe.String(*k.Note))
			}
		}
		return nil
	},
}

var bucketKeysRevokeCmd = &cobra.Command{
	Use:   "revoke <bucket> <key-id>",
	Short: "Revoke an access key pair",
	Long: `Revoke a key pair. Anything still using it stops working within about
a minute, so move your systems across before revoking.

The last active key cannot be revoked — there would be no way to reach the
bucket afterwards. Add a replacement first.

You are asked to confirm by typing the key's id, because the id is the only
thing distinguishing the key you mean from the one your systems are using.`,
	Example: `  cloud storage bucket keys list photos
  cloud storage bucket keys revoke photos ak_01H...
  cloud storage bucket keys revoke photos ak_01H... --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if !keyRevokeYes {
			fmt.Fprintf(cmd.ErrOrStderr(), "Anything still using key %s stops working within about a minute.\n", args[1])
		}
		if err := confirm(cmd, keyRevokeYes, "key", args[1]); err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgBucketsBucketKeysWithResponse(cmd.Context(), org, args[0],
			api.DeleteOrgsOrgBucketsBucketKeysJSONRequestBody{KeyId: args[1]})
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Revoked %s. It stops working within about a minute.\n", args[1])
		}
		return nil
	},
}

// ── custom hostnames on a bucket ────────────────────────────────────────────

type bucketDomainRows []api.BucketDomain

func (r bucketDomainRows) Columns() []string {
	return []string{"DOMAIN", "STATUS", "TLS", "NEXT STEP"}
}
func (r bucketDomainRows) Rows() [][]string {
	out := make([][]string, len(r))
	for i, dm := range r {
		// The message is the whole point while a domain is pending — it says
		// what to do next — so it is a column rather than a footnote.
		out[i] = []string{dm.Domain, dm.Status, dm.Tls, dm.Message}
	}
	return out
}
func (r bucketDomainRows) IDs() []string {
	out := make([]string, len(r))
	for i, dm := range r {
		out[i] = dm.Domain
	}
	return out
}

var bucketDomainsCmd = &cobra.Command{
	Use:   "domains",
	Short: "Custom hostnames in front of a public bucket",
	Long: `Serve a bucket's objects from your own hostname over https.

The bucket, or a folder in it, must be public first: a custom hostname on a
private bucket could only ever answer "access denied", so the platform refuses
it rather than letting you build something that cannot work.

Adding one prints the CNAME target to create. The platform re-checks every
fifteen minutes, issues a certificate once DNS is correct, and "domains list"
is how you watch that happen — the NEXT STEP column says what it is waiting
for.`,
	Example: `  cloud storage bucket domains add pics assets.example.com
  cloud storage bucket domains list pics
  cloud storage bucket domains remove pics assets.example.com`,
}

var bucketDomainsListCmd = &cobra.Command{
	Use:   "list <bucket>",
	Short: "List the hostnames on a bucket, and what each is waiting for",
	Example: `  cloud storage bucket domains list pics
  cloud storage bucket domains list pics -o json`,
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
		res, err := c.GetOrgsOrgBucketsBucketDomainsWithResponse(cmd.Context(), org, args[0], nil)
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
		if len(list.Items) == 0 && !flagQuiet && printer.Format == output.Table {
			fmt.Fprintf(cmd.ErrOrStderr(), "No custom hostnames on %s.\n", args[0])
			return nil
		}
		return printer.Print(bucketDomainRows(list.Items))
	},
}

var bucketDomainsAddCmd = &cobra.Command{
	Use:   "add <bucket> <hostname>",
	Short: "Attach a custom hostname to a public bucket",
	Long: `Attach your own hostname to a public bucket.

The bucket must already be public, or have a public folder — see
"cloud storage bucket update --public". A hostname on a private bucket would
answer "access denied" to everyone, so the platform refuses it.

This prints the CNAME target to create in your DNS. Nothing serves until that
record resolves; the platform checks every fifteen minutes and issues the
certificate itself once it does.`,
	Example: `  cloud storage bucket domains add pics assets.example.com
  cloud storage bucket domains list pics     # watch it progress`,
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
		res, err := c.PostOrgsOrgBucketsBucketDomainsWithResponse(cmd.Context(), org, args[0],
			api.PostOrgsOrgBucketsBucketDomainsJSONRequestBody{Domain: strings.ToLower(args[1])})
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		dm, err := decoded(res.JSON201)
		if err != nil {
			return err
		}
		if printer.Format != output.Table {
			return printer.Print(dm)
		}
		if !flagQuiet {
			w := cmd.ErrOrStderr()
			fmt.Fprintf(w, "Attached %s to %s.\n", termsafe.String(dm.Domain), args[0])
			if dm.Target != "" {
				fmt.Fprintf(w, "Create a CNAME record: %s → %s\n", termsafe.String(dm.Domain), termsafe.String(fmt.Sprint(dm.Target)))
			}
			if dm.Message != "" {
				fmt.Fprintf(w, "%s\n", termsafe.String(fmt.Sprint(dm.Message)))
			}
			fmt.Fprintf(w, "Watch it with `cloud storage bucket domains list %s`.\n", args[0])
		}
		return nil
	},
}

var bucketDomainsRemoveCmd = &cobra.Command{
	Use:   "remove <bucket> <hostname-or-id>",
	Short: "Remove a custom hostname",
	Long: `Detach a hostname from a bucket. Anything pointing at it stops
resolving to your objects, so this asks you to confirm the name unless --yes.

The bucket keeps serving on its own S3 hostname, and its objects are
unchanged.`,
	Example: `  cloud storage bucket domains remove pics assets.example.com
  cloud storage bucket domains remove pics assets.example.com --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if err := confirm(cmd, bucketDomainYes, "hostname", args[1]); err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgBucketsBucketDomainsWithResponse(cmd.Context(), org, args[0],
			api.DeleteOrgsOrgBucketsBucketDomainsJSONRequestBody{DomainId: args[1]})
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed %s from %s.\n", args[1], args[0])
		}
		return nil
	},
}
