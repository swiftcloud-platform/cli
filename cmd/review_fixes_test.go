package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"cloud/internal/config"
)

/*
Regression tests for the faults a review of the CLI found. Each test names the
behaviour that was wrong, so a failure here says which mistake came back.
*/

// within fails the test if fn has not returned in time: several of these
// faults were hangs, and a hang must fail a test rather than stall the suite.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

// ── copying between two buckets ─────────────────────────────────────────────

// The upload fails before it has read everything — a bucket over its limit —
// while the download still has megabytes to write. Nobody was left reading the
// pipe, and the command hung for ever.
func TestStreamBetween_AFailedUploadDoesNotHangTheDownload(t *testing.T) {
	uploadRefused := errors.New("access denied")
	var getErr error
	within(t, 10*time.Second, "streamBetween", func() {
		err := streamBetween(
			func(w io.Writer) error {
				_, getErr = io.Copy(w, io.LimitReader(neverEnding{}, 64<<20))
				return getErr
			},
			func(r io.Reader) error {
				_, _ = io.CopyN(io.Discard, r, 1<<20) // one part, then refused
				return uploadRefused
			},
		)
		if !errors.Is(err, uploadRefused) {
			t.Errorf("want the upload's error, got %v", err)
		}
	})
	if getErr == nil {
		t.Error("the download should have been stopped, not allowed to finish")
	}
}

// The download fails part-way. The upload used to see a clean end of stream
// and store what had arrived as though it were the whole object.
func TestStreamBetween_AFailedDownloadFailsTheUpload(t *testing.T) {
	connectionLost := errors.New("connection reset")
	var uploaded int64
	var uploadSawError error
	err := streamBetween(
		func(w io.Writer) error {
			_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
			return connectionLost
		},
		func(r io.Reader) error {
			uploaded, uploadSawError = io.Copy(io.Discard, r)
			return uploadSawError
		},
	)
	if !errors.Is(err, connectionLost) {
		t.Errorf("want the download's error, got %v", err)
	}
	if !errors.Is(uploadSawError, connectionLost) {
		t.Errorf("the upload must be told the stream broke (it read %d bytes and saw %v) — otherwise it stores a truncated object", uploaded, uploadSawError)
	}
}

func TestStreamBetween_CarriesEveryByteWhenBothSucceed(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789"), 100_000)
	var got bytes.Buffer
	err := streamBetween(
		func(w io.Writer) error { _, err := w.Write(payload); return err },
		func(r io.Reader) error { _, err := io.Copy(&got, r); return err },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Errorf("uploaded %d bytes, want %d", got.Len(), len(payload))
	}
}

type neverEnding struct{}

func (neverEnding) Read(p []byte) (int, error) { return len(p), nil }

// --recursive between two remote locations was accepted and ignored.
func TestCp_RemoteToRemoteRefusesRecursiveAndPrefixes(t *testing.T) {
	fake := storageSetup(t, map[string][]byte{"dir/a.txt": []byte("x")})
	for _, args := range [][]string{
		{"storage", "cp", "s3://pics/dir/", "s3://pics/copy/", "--recursive"},
		{"storage", "cp", "s3://pics/dir/a.txt", "s3://pics/copy/a.txt", "--recursive"},
		{"storage", "cp", "s3://pics/dir/", "s3://pics/copy/"},
		{"storage", "cp", "s3://pics", "s3://pics/copy/"},
	} {
		_, err := run(t, args...)
		if err == nil || ExitCode(err) != ExitUsage {
			t.Errorf("%v: want a usage error, got %v", args[2:], err)
		}
	}
	if len(fake.puts) != 0 || len(fake.deletes) != 0 {
		t.Errorf("nothing should have been copied: puts=%v", fake.puts)
	}
}

// ── sync --delete, downloading ──────────────────────────────────────────────

// localTree makes a directory holding the given files and returns it.
func localTree(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("local"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// The fault itself: `sync s3://… ./dir --delete` deleted nothing and said
// nothing, in either the plan or the output.
func TestSyncDownload_DeleteRemovesLocalFilesNotAtTheSource(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	dir := localTree(t, "stale.txt", "sub/stale2.txt")

	_, stderr, err := runWithStderr(t, "storage", "sync", "s3://pics/site", dir, "--delete", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "stale.txt")) || exists(filepath.Join(dir, "sub", "stale2.txt")) {
		t.Errorf("files not at the source should be gone:\n%s", stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "remote" {
		t.Errorf("a.txt = %q, want the object's contents", got)
	}
	if !strings.Contains(stderr, "removing 2") {
		t.Errorf("the summary should count the removals:\n%s", stderr)
	}
}

func TestSyncDownload_WithoutDeleteKeepsLocalFiles(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	dir := localTree(t, "stale.txt")
	if _, err := run(t, "storage", "sync", "s3://pics/site", dir); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "stale.txt")) {
		t.Error("without --delete nothing local may be removed")
	}
}

// Deleting local files is confirmed like deleting objects — and the prompt
// must say it is local files that are going, not objects in the bucket.
func TestSyncDownload_DeleteNeedsConfirmationAndSaysWhatGoes(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	dir := localTree(t, "stale.txt", "other.txt")
	stale := filepath.Join(dir, "stale.txt")

	_, err := run(t, "storage", "sync", "s3://pics/site", dir, "--delete")
	if err == nil || ExitCode(err) != ExitUsage {
		t.Fatalf("a non-interactive --delete without --yes must be refused, got %v", err)
	}
	if !exists(stale) || exists(filepath.Join(dir, "a.txt")) {
		t.Error("a refused sync must change nothing")
	}

	fakeTerminal(t, "pics\n") // the answer for an upload; wrong here
	_, stderr, err := runWithStderr(t, "storage", "sync", "s3://pics/site", dir, "--delete")
	if err == nil || ExitCode(err) != ExitUsage {
		t.Fatalf("the wrong answer must refuse, got %v", err)
	}
	for _, want := range []string{"2 local file(s)", dir, "stale.txt", `Type "2"`} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the prompt should mention %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "from bucket") {
		t.Errorf("nothing is being deleted from the bucket, and the prompt says it is:\n%s", stderr)
	}
	if !exists(stale) {
		t.Error("nothing may be deleted after a refusal")
	}

	fakeTerminal(t, "2\n")
	if _, err := run(t, "storage", "sync", "s3://pics/site", dir, "--delete"); err != nil {
		t.Fatalf("typing the count should proceed: %v", err)
	}
	if exists(stale) || exists(filepath.Join(dir, "other.txt")) || !exists(filepath.Join(dir, "a.txt")) {
		t.Error("after confirmation the directory should mirror the source")
	}
}

func TestSyncDownload_DryRunListsRemovalsAndChangesNothing(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	dir := localTree(t, "stale.txt")
	out, stderr, err := runWithStderr(t, "storage", "sync", "s3://pics/site", dir, "--delete", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "remove") || !strings.Contains(out, "stale.txt") {
		t.Errorf("--dry-run should list the removal:\n%s", out)
	}
	if !strings.Contains(stderr, "remove 1") {
		t.Errorf("the summary should count it:\n%s", stderr)
	}
	if !exists(filepath.Join(dir, "stale.txt")) || exists(filepath.Join(dir, "a.txt")) {
		t.Error("--dry-run must change nothing")
	}
}

// A mistyped prefix lists nothing; with --delete that would empty the local
// directory.
func TestSyncDownload_DeleteRefusesAnEmptySource(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	dir := localTree(t, "precious.txt")
	_, err := run(t, "storage", "sync", "s3://pics/stie", dir, "--delete", "--yes")
	if err == nil || ExitCode(err) != ExitUsage || !strings.Contains(err.Error(), "--allow-empty-source") {
		t.Fatalf("expected a usage error naming --allow-empty-source, got %v", err)
	}
	if !exists(filepath.Join(dir, "precious.txt")) {
		t.Fatal("an empty source emptied the local directory")
	}
	if _, err := run(t, "storage", "sync", "s3://pics/stie", dir, "--delete", "--yes", "--allow-empty-source"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "precious.txt")) {
		t.Error("--allow-empty-source says emptying it is meant")
	}
}

// --delete reaches only into the directory it was pointed at.
func TestSyncDownload_DeleteStaysInsideTheTarget(t *testing.T) {
	storageSetup(t, map[string][]byte{"site/a.txt": []byte("remote")})
	parent := localTree(t, "sibling.txt", "target/stale.txt")
	if _, err := run(t, "storage", "sync", "s3://pics/site", filepath.Join(parent, "target"), "--delete", "--yes"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(parent, "sibling.txt")) {
		t.Error("a file beside the target directory was removed")
	}
	if exists(filepath.Join(parent, "target", "stale.txt")) {
		t.Error("the stale file inside the target should be gone")
	}
}

// ── Ctrl-C ──────────────────────────────────────────────────────────────────

func TestExitCode_ACancelledCommandIsAnInterrupt(t *testing.T) {
	for name, err := range map[string]error{
		"bare":    context.Canceled,
		"wrapped": fmt.Errorf("could not reach the API: %w", context.Canceled),
		"usage":   &UsageError{context.Canceled},
	} {
		if got := ExitCode(err); got != ExitInterrupted {
			t.Errorf("%s: exit %d, want %d", name, got, ExitInterrupted)
		}
	}
	if ExitInterrupted != 130 {
		t.Errorf("ExitInterrupted = %d; shells report SIGINT as 130", ExitInterrupted)
	}
	if got := ExitCode(context.DeadlineExceeded); got != ExitError {
		t.Errorf("a timeout is a failure, not an interrupt: exit %d", got)
	}
}

// Ctrl-C now cancels the context instead of killing the process, so a prompt
// blocked on the terminal has to notice — or the first Ctrl-C does nothing.
func TestReadLine_ReturnsWhenTheContextIsCancelled(t *testing.T) {
	pr, pw := io.Pipe() // a terminal nobody types on
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	within(t, 5*time.Second, "readLine", func() {
		if _, err := readLine(ctx, pr); !errors.Is(err, context.Canceled) {
			t.Errorf("want context.Canceled, got %v", err)
		}
	})
}

func TestReadLine_ReadsOneLine(t *testing.T) {
	line, err := readLine(context.Background(), strings.NewReader("web\nignored\n"))
	if err != nil || strings.TrimSpace(line) != "web" {
		t.Errorf("readLine = %q, %v", line, err)
	}
	// End of input without a newline is still an answer, as it always was.
	line, err = readLine(context.Background(), strings.NewReader("web"))
	if err != nil || line != "web" {
		t.Errorf("readLine at EOF = %q, %v", line, err)
	}
}

func TestConfirmAction_CtrlCAtThePromptCancels(t *testing.T) {
	old := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { stdinIsTerminal = old })
	pr, pw := io.Pipe() // a terminal nobody types on
	defer func() { _ = pw.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	// A command of its own, so the cancelled context is not left on the real
	// tree for later tests to inherit.
	c := &cobra.Command{Use: "probe"}
	c.SetContext(ctx)
	c.SetIn(pr)
	c.SetErr(io.Discard)
	within(t, 5*time.Second, "the confirmation prompt", func() {
		err := confirmAction(c, false, `make bucket "pics" publicly readable`, "pics")
		if ExitCode(err) != ExitInterrupted {
			t.Errorf("want an interrupt, got %v", err)
		}
	})
}

// A prompt answered normally is unaffected by any of that.
func TestConfirmAction_StillTakesAnAnswer(t *testing.T) {
	old := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { stdinIsTerminal = old })
	for answer, wantOK := range map[string]bool{"pics\n": true, "  pics  \n": true, "nope\n": false, "": false} {
		c := &cobra.Command{Use: "probe"}
		c.SetContext(context.Background())
		c.SetIn(strings.NewReader(answer))
		c.SetErr(io.Discard)
		err := confirmAction(c, false, "do the thing", "pics")
		if (err == nil) != wantOK {
			t.Errorf("answer %q: err = %v, want ok=%v", answer, err, wantOK)
		}
		if err != nil && ExitCode(err) != ExitUsage {
			t.Errorf("answer %q: a wrong answer is a usage error, got exit %d", answer, ExitCode(err))
		}
	}
}

// ── secrets on stdin ────────────────────────────────────────────────────────

func TestStdinPassword(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "hunter2\n", "hunter2"},
		{"no newline", "hunter2", "hunter2"},
		{"crlf", "hunter2\r\n", "hunter2"},
		// A password may contain spaces; this used to be "not exactly one token".
		{"inner space", "correct horse battery\n", "correct horse battery"},
		{"edge spaces are the user's", "  padded \n", "  padded "},
		{"tab", "a\tb\n", "a\tb"},
	} {
		got, err := stdinPassword(strings.NewReader(tc.in))
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	for name, in := range map[string]string{
		"empty":       "",
		"only a line": "\n",
		"two lines":   "first\nsecond\n",
		"too long":    strings.Repeat("x", stdinLimit+1),
	} {
		_, err := stdinPassword(strings.NewReader(in))
		if err == nil || ExitCode(err) != ExitUsage {
			t.Errorf("%s: want a usage error, got %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "first") {
			t.Errorf("%s: the error must not echo the secret: %v", name, err)
		}
	}
	// Exactly at the limit is fine; one past it is refused, never truncated.
	atLimit := strings.Repeat("x", stdinLimit)
	if got, err := stdinPassword(strings.NewReader(atLimit)); err != nil || got != atLimit {
		t.Errorf("a secret of exactly %d bytes must be accepted whole: %v", stdinLimit, err)
	}
}

func TestStdinToken_RefusesRatherThanTruncates(t *testing.T) {
	long := strings.Repeat("a", stdinLimit+50)
	if _, err := stdinToken(strings.NewReader(long)); err == nil || ExitCode(err) != ExitUsage {
		t.Errorf("an over-long token must be a usage error, not a silently shortened token: %v", err)
	}
	if got, err := stdinToken(strings.NewReader("  sc_abc123\n")); err != nil || got != "sc_abc123" {
		t.Errorf("stdinToken = %q, %v", got, err)
	}
	if _, err := stdinToken(strings.NewReader("two tokens\n")); err == nil {
		t.Error("a token still may not contain a space")
	}
}

func TestAppUpdate_RegistryPasswordMayContainSpaces(t *testing.T) {
	f := newEnvFake(t, map[string]string{})
	testStdin = strings.NewReader("correct horse battery\n")
	_, err := run(t, "app", "update", "notifie",
		"--registry-server", "ghcr.io", "--registry-username", "deploy", "--registry-password-stdin")
	if err != nil {
		t.Fatalf("a password with spaces is a valid password: %v", err)
	}
	ra, _ := f.last["registryAuth"].(map[string]any)
	if ra["password"] != "correct horse battery" {
		t.Errorf("password sent = %q", ra["password"])
	}
}

// ── app update --clear-registry ─────────────────────────────────────────────

// --clear-registry returned early with a fixed body, so anything else asked
// for in the same command was dropped and the command still said "Updated".
func TestAppUpdate_ClearRegistryKeepsTheOtherChanges(t *testing.T) {
	f := newEnvFake(t, map[string]string{})
	_, err := run(t, "app", "update", "notifie", "--clear-registry", "--port", "3000", "--description", "notification service")
	if err != nil {
		t.Fatal(err)
	}
	if v, present := f.last["registryAuth"]; !present || v != nil {
		t.Errorf("registryAuth must still be an explicit null, got %#v (present=%v)", v, present)
	}
	if f.last["containerPort"] != float64(3000) {
		t.Errorf("containerPort = %#v, want 3000 — the port was dropped", f.last["containerPort"])
	}
	if f.last["description"] != "notification service" {
		t.Errorf("description = %#v — the description was dropped", f.last["description"])
	}
}

func TestClearRegistryBody_SendsOnlyWhatWasAsked(t *testing.T) {
	f := newEnvFake(t, map[string]string{})
	if _, err := run(t, "app", "update", "notifie", "--clear-registry"); err != nil {
		t.Fatal(err)
	}
	if len(f.last) != 1 {
		t.Errorf("a bare --clear-registry must send registryAuth and nothing else: %v", f.last)
	}
	// An empty description is a value — "clear it" — not an absent flag.
	if _, err := run(t, "app", "update", "notifie", "--clear-registry", "--description", ""); err != nil {
		t.Fatal(err)
	}
	if v, present := f.last["description"]; !present || v != "" {
		t.Errorf(`--description "" should be sent as an empty string, got %#v (present=%v)`, v, present)
	}
}

// ── help examples ───────────────────────────────────────────────────────────

// The `app env` help showed "env set notifie SENDGRID_KEY --from-stdin
// SENDGRID_KEY", which fails: the bare name is not KEY=VALUE.
func TestAppEnv_TheFromStdinExampleInHelpWorks(t *testing.T) {
	f := newEnvFake(t, map[string]string{})
	testStdin = strings.NewReader("SG.secret\n")
	_, err := run(t, "app", "env", "set", "notifie", "SENDGRID_KEY", "--from-stdin", "SENDGRID_KEY")
	if err == nil || ExitCode(err) != ExitUsage {
		t.Fatalf("the old example's form is a usage error, got %v", err)
	}

	for _, c := range []string{appEnvCmd.Example, appEnvSetCmd.Example} {
		for _, line := range strings.Split(c, "\n") {
			fields := strings.Fields(line)
			i := indexOf(fields, "--from-stdin")
			if i < 0 {
				continue
			}
			// Everything between "set <app>" and the flag is a positional
			// argument, and each of those must be KEY=VALUE.
			if set := indexOf(fields, "set"); set >= 0 {
				for _, arg := range fields[set+2 : i] {
					if !strings.Contains(arg, "=") {
						t.Errorf("help example would fail — %q is not KEY=VALUE:\n%s", arg, line)
					}
				}
			}
		}
	}

	testStdin = strings.NewReader("SG.secret\n")
	if _, err := run(t, "app", "env", "set", "notifie", "--from-stdin", "SENDGRID_KEY"); err != nil {
		t.Fatalf("the example as now written must work: %v", err)
	}
	if got := f.vars["SENDGRID_KEY"]; got != "SG.secret" {
		t.Errorf("SENDGRID_KEY = %q", got)
	}
}

func indexOf(fields []string, want string) int {
	for i, f := range fields {
		if f == want {
			return i
		}
	}
	return -1
}

// ── wording ─────────────────────────────────────────────────────────────────

func TestProgressive(t *testing.T) {
	for verb, want := range map[string]string{"start": "Starting", "stop": "Stopping", "restart": "Restarting"} {
		if got := progressive(verb); got != want {
			t.Errorf("progressive(%q) = %q, want %q", verb, got, want)
		}
	}
}

func TestVMStop_SaysStopping(t *testing.T) {
	vmSetup(t, "owner-token")
	_, stderr, err := runWithStderr(t, "vm", "stop", "web")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "Stopping web") || strings.Contains(stderr, "Stoping") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestDBStop_SaysStopping(t *testing.T) {
	dbSetup(t, map[string]http.HandlerFunc{
		"/api/v1/orgs/acme/databases/orders/stop": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(dbJSON))
		},
	})
	_, stderr, err := runWithStderr(t, "db", "stop", "orders")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "Stopping orders") || strings.Contains(stderr, "Stoping") {
		t.Errorf("stderr = %q", stderr)
	}
}

// ── SSH public keys ─────────────────────────────────────────────────────────

func TestReadSSHKey_AcceptsEveryOpenSSHKeyType(t *testing.T) {
	for _, key := range []string{
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 me@laptop",
		"ssh-rsa AAAAB3NzaC1yc2E me@laptop",
		"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTY me@laptop",
		"ecdsa-sha2-nistp384 AAAAE2VjZHNhLXNoYTItbmlzdHAzODQ",
		"sk-ssh-ed25519@openssh.com AAAAGnNrLXNzaC1lZDI1NTE5 yubikey",
		"sk-ecdsa-sha2-nistp256@openssh.com AAAAInNrLWVjZHNh yubikey",
	} {
		// As a literal argument: this was taken for a file name unless it
		// began "ssh-".
		got, err := readSSHKey(key)
		if err != nil || got != key {
			t.Errorf("literal %q: got %q, %v", strings.Fields(key)[0], got, err)
		}
		// And from a file, with the newline ssh-keygen ends it on.
		path := filepath.Join(t.TempDir(), "id.pub")
		if err := os.WriteFile(path, []byte(key+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err = readSSHKey(path)
		if err != nil || got != key {
			t.Errorf("file holding %q: got %q, %v", strings.Fields(key)[0], got, err)
		}
	}
}

func TestReadSSHKey_RefusesWhatIsNotAPublicKey(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(private, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXk\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readSSHKey(private)
	if err == nil || ExitCode(err) != ExitUsage {
		t.Errorf("a private key must be refused as a usage error, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "b3BlbnNzaC1rZXk") {
		t.Errorf("the refusal must not echo the file: %v", err)
	}

	empty := filepath.Join(dir, "empty.pub")
	_ = os.WriteFile(empty, nil, 0o644)
	if _, err := readSSHKey(empty); err == nil || ExitCode(err) != ExitUsage {
		t.Errorf("an empty file must be a usage error, got %v", err)
	}
	if _, err := readSSHKey(filepath.Join(dir, "missing.pub")); err == nil {
		t.Error("a missing file must be an error")
	}
}

// A file that happens to be named like a key type is still a file: a key has
// a second field, a file name does not.
func TestReadSSHKey_AFileNamedLikeAKeyTypeIsRead(t *testing.T) {
	t.Chdir(t.TempDir())
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 me@laptop"
	if err := os.WriteFile("ssh-keys.pub", []byte(key+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readSSHKey("ssh-keys.pub")
	if err != nil || got != key {
		t.Errorf("readSSHKey(\"ssh-keys.pub\") = %q, %v; want the file's contents", got, err)
	}
}

// ── login ───────────────────────────────────────────────────────────────────

func TestSignedInLine_NamesAnExpiryOnlyWhenThereIsOne(t *testing.T) {
	got := signedInLine("a@b.zm", time.Time{})
	if got != "Signed in as a@b.zm." {
		t.Errorf("with no expiry: %q", got)
	}
	if strings.Contains(got, "valid until") || strings.Contains(got, "00:00") {
		t.Errorf("the zero time must never be printed as a date: %q", got)
	}
	when := time.Date(2030, 3, 4, 15, 30, 0, 0, time.Local)
	if got := signedInLine("a@b.zm", when); !strings.Contains(got, "Session valid until Mon 4 Mar 15:30") {
		t.Errorf("with an expiry: %q", got)
	}
	if got := signedInLine("a@b.zm\x1b[2J", time.Time{}); strings.Contains(got, "\x1b") {
		t.Errorf("the address comes from the platform and must be sanitised: %q", got)
	}
}

// deviceLoginFake is a platform whose device flow approves at once; meStatus
// and expiresIn say what /me answers and whether the token names an expiry.
func deviceLoginFake(t *testing.T, meStatus, expiresIn int) (dir string) {
	t.Helper()
	var base string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/device/code", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "d", "user_code": "ABCD1234", "verification_uri": base + "/device", "expires_in": 600, "interval": 1,
		})
	})
	mux.HandleFunc("/api/auth/device/token", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "sess", "token_type": "Bearer", "expires_in": expiresIn})
	})
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) {
		if meStatus != http.StatusOK {
			problem(w, meStatus, "unauthenticated", "that session is not valid")
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"user":{"id":"u1","email":"a@b.zm"},"auth":{"kind":"session"},"organizations":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base = srv.URL
	dir = t.TempDir()
	t.Setenv("CLOUD_CONFIG_DIR", dir)
	t.Setenv("CLOUD_API_URL", srv.URL+"/api/v1")
	t.Setenv("CLOUD_TOKEN", "")
	t.Setenv("CLOUD_ORG", "")
	saved := openBrowser
	openBrowser = func(string) error { return nil }
	t.Cleanup(func() { openBrowser = saved })
	return dir
}

func storedTokens(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(dir, "tokens"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// The browser login saved the token and only then asked the API whether it
// worked, so a token the API refused stayed on disk looking like a session.
func TestLogin_DoesNotStoreATokenTheAPIRejects(t *testing.T) {
	dir := deviceLoginFake(t, http.StatusUnauthorized, 600)
	_, err := run(t, "login")
	if err == nil || ExitCode(err) != ExitAuth {
		t.Fatalf("want an auth error, got %v", err)
	}
	if got := storedTokens(t, dir); len(got) != 0 {
		t.Errorf("a rejected token was stored: %v", got)
	}
}

func TestLogin_StoresTheTokenOnceTheAPIAcceptsIt(t *testing.T) {
	dir := deviceLoginFake(t, http.StatusOK, 600)
	_, stderr, err := runWithStderr(t, "login")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedTokens(t, dir); len(got) != 1 {
		t.Errorf("want one stored credential, got %v", got)
	}
	if !strings.Contains(stderr, "Session valid until") {
		t.Errorf("an expiry was given, so it should be shown:\n%s", stderr)
	}
}

func TestLogin_WithNoExpiryDoesNotInventADate(t *testing.T) {
	deviceLoginFake(t, http.StatusOK, 0)
	_, stderr, err := runWithStderr(t, "login")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "Signed in as a@b.zm.") {
		t.Errorf("stderr:\n%s", stderr)
	}
	if strings.Contains(stderr, "valid until") || strings.Contains(stderr, "1 Jan 00:00") {
		t.Errorf("a session with no known expiry was given one:\n%s", stderr)
	}
}

// ── the organisation default and the API it belongs to ──────────────────────

// `CLOUD_API_URL=http://localhost… cloud login` saved the local platform's
// organisation into a context that points at production.
func TestLogin_DoesNotSaveAnOrganisationFromAnotherAPI(t *testing.T) {
	dir := loginFake(t, `[{"id":"o1","slug":"local-dev","name":"Local","role":"owner"}]`)
	// Undo loginFake's context: this run reaches the fake through the
	// environment alone, which is the case under test.
	apiURL := configContextAPIURL(t, dir, "default")
	if err := os.Remove(filepath.Join(dir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUD_API_URL", apiURL)

	testStdin = strings.NewReader("owner-token\n")
	_, stderr, err := runWithStderr(t, "login", "--token-stdin")
	if err != nil {
		t.Fatalf("the sign-in itself must still succeed: %v", err)
	}
	if got := configAfter(t, dir); strings.Contains(got, "local-dev") {
		t.Errorf("an organisation from %s was saved as a default for production:\n%s", apiURL, got)
	}
	for _, want := range []string{"local-dev", "not saved", "CLOUD_API_URL", "cloud context set"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("login should say %q so the next step is clear:\n%s", want, stderr)
		}
	}
	if got := storedTokens(t, dir); len(got) != 1 {
		t.Errorf("the credential should still be stored: %v", got)
	}
}

// The advice the refusal gives has to work when followed.
func TestOrgUse_TheSuggestedContextCommandWorks(t *testing.T) {
	setup(t, "owner-token")
	t.Setenv("CLOUD_ORG", "")
	apiURL := os.Getenv("CLOUD_API_URL")
	if _, err := run(t, "org", "use", "beta"); err == nil {
		t.Fatal("expected the refusal this test follows the advice of")
	}
	if _, err := run(t, "context", "set", "local", "--api-url", apiURL, "--org", "beta", "--use"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUD_API_URL", "")
	out, err := run(t, "whoami", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"org": "beta"`) || !strings.Contains(out, apiURL) {
		t.Errorf("the context should carry both the API and the organisation:\n%s", out)
	}
	// And from inside that context, `org use` saves as it always did.
	if _, err := run(t, "org", "use", "acme"); err != nil {
		t.Fatalf("org use inside a context for that API must save: %v", err)
	}
}

func TestSameAPIURL(t *testing.T) {
	if !sameAPIURL("https://cloud.co.zm/api/v1/", config.DefaultAPIURL) {
		t.Error("a trailing slash is not a different API")
	}
	if sameAPIURL("http://localhost:5173/api/v1", config.DefaultAPIURL) {
		t.Error("localhost is not production")
	}
}

func configContextAPIURL(t *testing.T, dir, name string) string {
	t.Helper()
	f, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return f.Contexts[name].APIURL
}

// ── cloud update -o json ────────────────────────────────────────────────────

// -o json printed the two versions and returned before doing anything, so
// `cloud update -o json --yes` replaced nothing and exited 0.
func TestUpdate_JSONOutputDoesNotSkipTheUpdate(t *testing.T) {
	updateAgainst(t) // a release whose checksum never matches
	setVersion(t, "9.9.8")
	out, err := run(t, "update", "-o", "json", "--yes")
	if err == nil {
		t.Fatalf("the update must have been attempted (and refused on its checksum), but the command succeeded:\n%s", out)
	}
	if !strings.Contains(err.Error(), "checksum") {
		t.Errorf("want the checksum refusal that proves the install ran, got %v", err)
	}
	if strings.Contains(out, `"updated": true`) {
		t.Errorf("a failed update must not be reported as done:\n%s", out)
	}
}

func TestUpdate_JSONCheckReportsWithoutUpdating(t *testing.T) {
	updateAgainst(t)
	setVersion(t, "9.9.8")
	out, err := run(t, "update", "--check", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got["current"] != "9.9.8" || got["latest"] != "9.9.9" || got["updated"] != false {
		t.Errorf("report = %v", got)
	}
}

func TestUpdate_JSONReportsWhenAlreadyCurrent(t *testing.T) {
	updateAgainst(t)
	setVersion(t, "9.9.9")
	out, err := run(t, "update", "-o", "json", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("a script asking for JSON must get JSON even when there is nothing to do: %v\n%s", err, out)
	}
	if got["updated"] != false {
		t.Errorf("report = %v", got)
	}
}

// Without --yes and without a terminal, JSON mode refuses like table mode
// does, rather than going ahead unattended.
func TestUpdate_JSONStillNeedsConfirmation(t *testing.T) {
	updateAgainst(t)
	setVersion(t, "9.9.8")
	_, err := run(t, "update", "-o", "json")
	if err == nil || ExitCode(err) != ExitUsage {
		t.Fatalf("want a usage error asking for --yes, got %v", err)
	}
}

// ── app get ─────────────────────────────────────────────────────────────────

// Status, image and URL come from the platform and were printed raw, while
// every other field on the same screen was sanitised.
func TestAppGet_StripsEscapeSequencesFromEveryField(t *testing.T) {
	body := appBody("STATUS", "", "r1", "r1")
	body = strings.Replace(body, `"status":"STATUS"`, `"status":"ready\u001b[2J"`, 1)
	body = strings.Replace(body, `"image":"ghcr.io/x/y:v1.2.5"`, `"image":"ghcr.io/x/y:v1\u001b]0;owned\u0007"`, 1)
	body = strings.Replace(body, `"url":"https://notifie.example"`, `"url":"https://notifie.example\u009b2J"`, 1)
	appFake(t, body)
	out, err := run(t, "app", "get", "notifie")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out, "\x1b\x07") {
		t.Errorf("an escape sequence reached the terminal:\n%q", out)
	}
	if !strings.Contains(out, "ready") {
		t.Errorf("the status itself should still be shown:\n%s", out)
	}
}
