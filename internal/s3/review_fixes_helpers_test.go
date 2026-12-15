package s3

import (
	"net/url"
	"os"
	"path/filepath"
)

// pathUnescape and queryUnescape are the two ways a storage server decodes
// the copy-source header.
func pathUnescape(s string) (string, error)  { return url.PathUnescape(s) }
func queryUnescape(s string) (string, error) { return url.QueryUnescape(s) }

// currentUmask reports the process umask without changing it for longer than
// it takes to look, by creating a file and reading back what it was given.
func currentUmask() int {
	dir, err := os.MkdirTemp("", "umask")
	if err != nil {
		return 0o022
	}
	defer func() { _ = os.RemoveAll(dir) }()
	f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_CREATE|os.O_WRONLY, 0o777)
	if err != nil {
		return 0o022
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0o022
	}
	return 0o777 &^ int(info.Mode().Perm())
}
