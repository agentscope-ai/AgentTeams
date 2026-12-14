package supervisor

import (
	"os"
	"testing"
)

// shortTempDir returns a temporary directory whose path is short enough for a
// unix-domain socket on every supported host. t.TempDir() honours $TMPDIR, and
// macOS caps sun_path at 104 bytes while its default $TMPDIR is
// /var/folders/<...>/T/<testname><n>/NNN (bind: invalid argument). Prefer /tmp
// there, falling back to t.TempDir() when it is absent.
func shortTempDir(t *testing.T) string {
	t.Helper()
	if fi, err := os.Stat("/tmp"); err == nil && fi.IsDir() {
		dir, err := os.MkdirTemp("/tmp", "atf-sock-")
		if err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
	}
	return t.TempDir()
}
