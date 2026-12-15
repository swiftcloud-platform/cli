package s3

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

/*
Regression tests for three faults a review found in the data path:

  - a same-bucket copy sent x-amz-copy-source unencoded, so a key holding "%",
    "+" or a space named a different object on the storage layer;
  - `sync s3://… ./dir --delete` planned no removals at all, so the flag was
    silently ignored when downloading;
  - a downloaded file was left 0600, whatever the umask, in a directory made
    0755 so that it could be served.
*/

// ── copy source ─────────────────────────────────────────────────────────────

func TestCopySource_IsURLEncodedPerSegment(t *testing.T) {
	for _, tc := range []struct{ bucket, key, want string }{
		{"pics", "a.txt", "pics/a.txt"},
		{"pics", "dir/sub/a.txt", "pics/dir/sub/a.txt"},
		// The separators stay; everything that would be decoded is encoded.
		{"pics", "my file.txt", "pics/my%20file.txt"},
		{"pics", "a+b.txt", "pics/a%2Bb.txt"},
		{"pics", "100%41.txt", "pics/100%2541.txt"},
		{"pics", "q?versionId=x#frag", "pics/q%3FversionId%3Dx%23frag"},
		{"pics", "dir/é.txt", "pics/dir/%C3%A9.txt"},
		{"pics", "keep-_.~ok", "pics/keep-_.~ok"},
		{"pics", "trailing/", "pics/trailing/"},
	} {
		if got := copySource(tc.bucket, tc.key); got != tc.want {
			t.Errorf("copySource(%q, %q) = %q, want %q", tc.bucket, tc.key, got, tc.want)
		}
	}
}

// What the server decodes must be the key that was asked for, whichever of
// the two decoders it uses: some read the header as a path, some as a query
// string, and they disagree about "+".
func TestCopySource_RoundTripsThroughBothDecoders(t *testing.T) {
	for _, key := range []string{"a+b c%41/d?e#f/é&g=h", "plain/key.txt", "x%2Fy", "sp  ace"} {
		enc := copySource("pics", key)
		want := "pics/" + key
		if got, err := pathUnescape(enc); err != nil || got != want {
			t.Errorf("path-decoding %q gave %q, %v; want %q", enc, got, err, want)
		}
		if got, err := queryUnescape(enc); err != nil || got != want {
			t.Errorf("query-decoding %q gave %q, %v; want %q", enc, got, err, want)
		}
	}
}

func TestCopy_SendsAnEncodedSourceHeader(t *testing.T) {
	var source, path string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		source, path = r.Header.Get("x-amz-copy-source"), r.URL.Path
		w.Header().Set("content-type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`))
		return true
	})
	err := c.Copy(context.Background(),
		URI{Bucket: "demo", Key: "reports/q1 2026+final%41.pdf"},
		URI{Bucket: "demo", Key: "archive/q1.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "demo/reports/q1%202026%2Bfinal%2541.pdf"; source != want {
		t.Errorf("x-amz-copy-source = %q, want %q", source, want)
	}
	if path != "/demo/archive/q1.pdf" {
		t.Errorf("destination path = %q", path)
	}
}

// ── sync --delete, downloading ──────────────────────────────────────────────

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func removals(actions []Action) []string {
	var out []string
	for _, a := range actions {
		if a.Kind == Remove {
			out = append(out, a.Key)
		}
	}
	sort.Strings(out)
	return out
}

func TestPlanDownload_DeletePlansLocalFilesNotAtTheSource(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "keep.txt"), "data")
	write(t, filepath.Join(dir, "stale.txt"), "old")
	write(t, filepath.Join(dir, "sub", "stale2.txt"), "old")
	remote := []Object{
		{Key: "site/keep.txt", Size: 4, ETag: "abc-2"}, // multipart: same size is a skip
		{Key: "site/new.txt", Size: 3, ETag: "x"},
	}

	plan, err := PlanDownload(remote, dir, "site", SyncOptions{Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(removals(plan), ","); got != "stale.txt,sub/stale2.txt" {
		t.Errorf("removals = %q, want stale.txt,sub/stale2.txt", got)
	}
	for _, a := range plan {
		if a.Kind != Remove {
			continue
		}
		// Each removal must be confined to the directory by RunDownload.
		if a.Root != dir || a.Rel == "" || filepath.IsAbs(a.Rel) {
			t.Errorf("removal %q must carry Root and a relative Rel: %+v", a.Key, a)
		}
	}
	if transfers, skips, removes, _ := Counts(plan); transfers != 1 || skips != 1 || removes != 2 {
		t.Errorf("plan = %d transfers, %d skips, %d removes", transfers, skips, removes)
	}
}

func TestPlanDownload_WithoutDeleteRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "stale.txt"), "old")
	plan, err := PlanDownload([]Object{{Key: "site/new.txt", Size: 3, ETag: "x"}}, dir, "site", SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := removals(plan); len(got) != 0 {
		t.Errorf("no removal may be planned without Delete: %v", got)
	}
}

// A first sync into a directory that does not exist yet has nothing to remove
// and must not fail looking for it.
func TestPlanDownload_DeleteIntoAMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-yet")
	plan, err := PlanDownload([]Object{{Key: "site/new.txt", Size: 3, ETag: "x"}}, dir, "site", SyncOptions{Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	if transfers, _, removes, _ := Counts(plan); transfers != 1 || removes != 0 {
		t.Errorf("plan = %d transfers, %d removes; want 1 and 0", transfers, removes)
	}
}

// A symlink in the target is not a file the sync put there, and removing what
// it points at would reach outside the directory.
func TestPlanDownload_DeleteLeavesSymlinksAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "precious.txt")
	write(t, outside, "keep me")
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanDownload(nil, dir, "site", SyncOptions{Delete: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := removals(plan); len(got) != 0 {
		t.Errorf("a symlink must not be planned for removal: %v", got)
	}
}

// Downloads finish before anything is removed, and what was planned is what
// goes.
func TestRunDownload_RemovesLocalFilesAfterDownloading(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "stale.txt")
	write(t, stale, "old")
	var staleSeenDuringGet bool
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		_, err := os.Stat(stale)
		staleSeenDuringGet = err == nil
		_, _ = w.Write([]byte("new"))
		return true
	})
	var removed string
	err := c.RunDownload(context.Background(), "demo", []Action{
		{Kind: Remove, Key: "stale.txt", LocalPath: stale, Root: dir, Rel: "stale.txt"},
		{Kind: Transfer, Key: "site/new.txt", LocalPath: filepath.Join(dir, "new.txt"), Root: dir, Rel: "new.txt", Size: 3},
	}, func(a Action, _, _ int64) {
		if a.Kind == Remove {
			removed = a.Reason
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !staleSeenDuringGet {
		t.Error("the stale file was removed before the download finished")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale.txt should be gone (stat: %v)", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "new.txt")); string(got) != "new" {
		t.Errorf("new.txt = %q", got)
	}
	if removed != "1 removed" {
		t.Errorf("progress should report the removal, got %q", removed)
	}
}

// A failed download leaves the directory as it was: nothing is removed.
func TestRunDownload_FailedDownloadRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "stale.txt")
	write(t, stale, "old")
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	err := c.RunDownload(context.Background(), "demo", []Action{
		{Kind: Remove, Key: "stale.txt", LocalPath: stale, Root: dir, Rel: "stale.txt"},
		{Kind: Transfer, Key: "site/new.txt", LocalPath: filepath.Join(dir, "new.txt"), Root: dir, Rel: "new.txt", Size: 3},
	}, nil)
	if err == nil {
		t.Fatal("the download should have failed")
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("stale.txt must survive a failed sync: %v", err)
	}
}

// The removal goes through the os.Root, so a Rel that climbs out is refused
// rather than followed — whatever produced it.
func TestRunDownload_RemovalCannotLeaveTheDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "target")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "outside.txt")
	write(t, outside, "keep me")
	c, _ := newTestClient(t, nil)
	err := c.RunDownload(context.Background(), "demo", []Action{
		{Kind: Remove, Key: "../outside.txt", LocalPath: outside, Root: dir, Rel: filepath.Join("..", "outside.txt")},
	}, nil)
	if err == nil {
		t.Error("a removal outside the directory must be an error")
	}
	if _, statErr := os.Stat(outside); statErr != nil {
		t.Errorf("a file outside the target was removed: %v", statErr)
	}
}

// ── file modes ──────────────────────────────────────────────────────────────

func TestRunDownload_FilesAreNotOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes on Windows")
	}
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		_, _ = w.Write([]byte("payload"))
		return true
	})
	dir := t.TempDir()
	rooted := filepath.Join(dir, "sub", "rooted.txt")
	named := filepath.Join(dir, "named.txt")
	if err := c.RunDownload(context.Background(), "demo", []Action{
		// A recursive download or sync: written through the os.Root.
		{Kind: Transfer, Key: "a", LocalPath: rooted, Root: dir, Rel: filepath.Join("sub", "rooted.txt")},
		// A single `cp s3://… ./file`: a path the user named.
		{Kind: Transfer, Key: "b", LocalPath: named},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// The mode asked for is 0644; the test's umask may narrow it, but it must
	// never be the 0600 a temporary file is created with by default.
	want := os.FileMode(0o644) &^ os.FileMode(currentUmask())
	for _, p := range []string{rooted, named} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", filepath.Base(p), got, want)
		}
	}
	if want == 0o600 {
		t.Skip("the umask here hides the difference this test is for")
	}
}
