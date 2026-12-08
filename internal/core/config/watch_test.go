package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testDebounce = 50 * time.Millisecond

func nextUpdate(t *testing.T, ch <-chan Update) Update {
	t.Helper()
	select {
	case u, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("no update")
	}
	return Update{}
}

func noUpdate(t *testing.T, ch <-chan Update) {
	t.Helper()
	select {
	case u := <-ch:
		t.Fatalf("unexpected update %+v", u)
	case <-time.After(4 * testDebounce):
	}
}

// saveByRename writes like most editors: temp file, then rename over.
func saveByRename(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp~"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestWatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vigie") // created by Watch
	path := filepath.Join(dir, "config.yaml")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch, err := watch(ctx, path, testDebounce)
	if err != nil {
		t.Fatal(err)
	}

	// Several quick writes are debounced into one update.
	for _, n := range []string{"1", "2", "3"} {
		if err := os.WriteFile(path, []byte("logs:\n  bufferLines: 10"+n+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Debounced into one update when the writes land within the debounce
	// window; a loaded runner may split them, but every update is valid
	// and the last one holds the final content.
	u := nextUpdate(t, ch)
	for i := 0; u.Err == nil && u.Config.Logs.BufferLines != 103 && i < 2; i++ {
		u = nextUpdate(t, ch)
	}
	if u.Err != nil || u.Config.Logs.BufferLines != 103 {
		t.Fatalf("got %+v", u)
	}
	noUpdate(t, ch)

	// Editor-style save (rename).
	saveByRename(t, path, "ui:\n  wide: true\n")
	u = nextUpdate(t, ch)
	if u.Err != nil || !u.Config.UI.Wide {
		t.Fatalf("got %+v", u)
	}

	// Invalid file: error, previous config is the caller's to keep.
	saveByRename(t, path, "ui:\n  wid: true\n")
	u = nextUpdate(t, ch)
	if u.Err == nil || u.Config != nil {
		t.Fatalf("expected an error, got %+v", u)
	}

	// Restoring the last good content is reported again (it clears the error).
	saveByRename(t, path, "ui:\n  wide: true\n")
	u = nextUpdate(t, ch)
	if u.Err != nil || !u.Config.UI.Wide {
		t.Fatalf("got %+v", u)
	}

	// Touching without changing the content: nothing.
	saveByRename(t, path, "ui:\n  wide: true\n")
	noUpdate(t, ch)

	// Unrelated files in the directory are ignored.
	if err := os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	noUpdate(t, ch)

	// Removing the file means defaults.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	u = nextUpdate(t, ch)
	if u.Err != nil || u.Config.UI.Wide {
		t.Fatalf("got %+v", u)
	}

	cancel()
	select {
	case _, ok := <-ch:
		for ok {
			_, ok = <-ch
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed after cancel")
	}
}

func TestWatchBaselineSuppressesUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "config.yaml", "ui:\n  wide: true\n")
	ch, err := watch(t.Context(), path, testDebounce)
	if err != nil {
		t.Fatal(err)
	}
	saveByRename(t, path, "ui:\n  wide: true\n")
	noUpdate(t, ch)
}

func TestWatchSymlink(t *testing.T) {
	cfgDir, realDir := t.TempDir(), t.TempDir()
	target := writeFile(t, realDir, "real.yaml", "ui:\n  wide: false\n")
	link := filepath.Join(cfgDir, "config.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ch, err := watch(t.Context(), link, testDebounce)
	if err != nil {
		t.Fatal(err)
	}
	saveByRename(t, target, "ui:\n  wide: true\n")
	u := nextUpdate(t, ch)
	if u.Err != nil || !u.Config.UI.Wide {
		t.Fatalf("got %+v", u)
	}
}

func TestWatchKeepsOnlyLatestWhenReceiverIsSlow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	ch, err := watch(t.Context(), path, testDebounce)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 2, 3} {
		if err := os.WriteFile(path, []byte("logs:\n  bufferLines: "+string(rune('0'+n))+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * testDebounce)
	}
	u := nextUpdate(t, ch)
	if u.Err != nil || u.Config.Logs.BufferLines != 3 {
		t.Fatalf("got %+v", u)
	}
}
