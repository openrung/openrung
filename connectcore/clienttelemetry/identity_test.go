package clienttelemetry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openrung/openrung/brokerapi"
)

func TestClientIDPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "openrung", "client-id")

	original := clientIDPath
	clientIDPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { clientIDPath = original })

	first, err := ClientID()
	if err != nil {
		t.Fatalf("first ClientID: %v", err)
	}
	if first == "" {
		t.Fatal("expected a non-empty client id")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("client-id file not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("client-id file perm = %o, want 600", perm)
	}

	second, err := ClientID()
	if err != nil {
		t.Fatalf("second ClientID: %v", err)
	}
	if second != first {
		t.Fatalf("client id changed across calls: %q != %q", first, second)
	}
}

func TestClientIDFallsBackWhenPathUnavailable(t *testing.T) {
	original := clientIDPath
	clientIDPath = func() (string, error) { return "", os.ErrNotExist }
	t.Cleanup(func() { clientIDPath = original })

	id, err := ClientID()
	if err != nil {
		t.Fatalf("ClientID fallback: %v", err)
	}
	if id == "" {
		t.Fatal("expected ephemeral client id on fallback")
	}
}

func TestClientIDDoesNotFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("sensitive\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "openrung", "client-id")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	origPath := clientIDPath
	clientIDPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { clientIDPath = origPath })

	id, err := ClientID()
	if err != nil {
		t.Fatalf("ClientID: %v", err)
	}
	if id == "" || id == "sensitive" {
		t.Fatalf("ClientID = %q, want an ephemeral ID unrelated to target", id)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "sensitive\n" {
		t.Fatalf("symlink target changed to %q", data)
	}
}

// withoutUserConfigDir gives the test a process environment in which
// os.UserConfigDir does not resolve, as in an application process that has no
// HOME. It skips where the directory resolves some other way.
func withoutUserConfigDir(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData", "home"} {
		t.Setenv(name, "")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		t.Skipf("the user configuration directory resolves without the environment: %s", dir)
	}
}

// A host that names the directory gets one identifier per directory however
// often it asks, where the default has no directory to keep one in and makes
// a new identifier each time.
func TestClientIDInHostDirectoryNeedsNoUserConfigDir(t *testing.T) {
	withoutUserConfigDir(t)

	ephemeral, err := ClientID()
	if err != nil {
		t.Fatal(err)
	}
	again, err := ClientID()
	if err != nil {
		t.Fatal(err)
	}
	if ephemeral == again {
		t.Fatalf("the default identifier %q survived with nowhere to keep it", ephemeral)
	}

	dir := filepath.Join(t.TempDir(), "state")
	first, err := ClientIDIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidInstallID(first) {
		t.Fatalf("identifier %q is not a UUID", first)
	}
	second, err := ClientIDIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("identifier changed between calls: %q, then %q", first, second)
	}
	data, err := os.ReadFile(filepath.Join(dir, "client-id"))
	if err != nil {
		t.Fatalf("the identifier is not in the host's directory: %v", err)
	}
	if string(data) != first+"\n" {
		t.Fatalf("file holds %q, want %q", data, first+"\n")
	}
	if info, err := os.Stat(filepath.Join(dir, "client-id")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v (%v), want 600", info.Mode().Perm(), err)
	}

	other, err := ClientIDIn(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Fatal("two directories share one identifier")
	}
}

// A directory that cannot hold the file costs the stable identifier, never
// the session.
func TestClientIDInFallsBackWhenDirectoryIsUnusable(t *testing.T) {
	notADirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADirectory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := ClientIDIn(notADirectory)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidInstallID(id) {
		t.Fatalf("fallback identifier %q is not a UUID", id)
	}
}

func TestNewWithClientIDUsesTheGivenIdentifier(t *testing.T) {
	withoutUserConfigDir(t)
	mgr, err := NewWithClientID("https://broker.test", "1.0.0", brokerapi.PlatformNone, "client-given", nil)
	if err != nil {
		t.Fatal(err)
	}
	if mgr.ClientID() != "client-given" {
		t.Fatalf("client ID %q", mgr.ClientID())
	}
	session, err := mgr.BeginSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.ClientID != "client-given" {
		t.Fatalf("session client ID %q", session.ClientID)
	}
	if _, err := NewWithClientID("https://broker.test", "1.0.0", brokerapi.PlatformNone, "", nil); err == nil {
		t.Fatal("an empty client ID was accepted")
	}
}
