package storage

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teslamint/cogvault/internal/adapter"
	"github.com/teslamint/cogvault/internal/config"
	cverr "github.com/teslamint/cogvault/internal/errors"
	"golang.org/x/text/unicode/norm"
)

func TestReadWriteAndExists(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		Exclude:     []string{".obsidian"},
		ExcludeRead: []string{"private"},
	})

	if err := store.Write("sources/test.md", []byte("hello")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	data, err := store.Read("sources/test.md")
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("Read() data = %q, want %q", string(data), "hello")
	}

	ok, err := store.Exists("sources/test.md")
	if err != nil {
		t.Fatalf("Exists() error = %v", err)
	}
	if !ok {
		t.Fatalf("Exists() = false, want true")
	}

	ok, err = store.Exists("sources/missing.md")
	if err != nil {
		t.Fatalf("Exists() missing error = %v", err)
	}
	if ok {
		t.Fatalf("Exists() missing = true, want false")
	}

	_, err = store.Read("sources/missing.md")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Read() missing error = %v, want ErrNotFound", err)
	}
}

func TestIsFile(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		ExcludeRead: []string{"private"},
	})
	mustWriteFile(t, filepath.Join(root, "sources", "paper.md"), "paper")
	mustMkdirAll(t, filepath.Join(root, "sources", "x.md"))
	mustWriteFile(t, filepath.Join(root, "private", "secret.md"), "secret")

	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: "sources/paper.md", want: true},
		{path: "sources/x.md", want: false},
		{path: "sources/missing.md", want: false},
		{path: "private/secret.md", want: false},
	} {
		got, err := store.IsFile(tc.path)
		if err != nil {
			t.Errorf("IsFile(%q) error = %v", tc.path, err)
		} else if got != tc.want {
			t.Errorf("IsFile(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}

	if _, err := store.IsFile("../x.md"); !errors.Is(err, cverr.ErrTraversal) {
		t.Fatalf("IsFile traversal error = %v, want ErrTraversal", err)
	}
}

func TestWriteOverwrite(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("test.md", []byte("first")); err != nil {
		t.Fatalf("Write() first error = %v", err)
	}
	if err := store.Write("test.md", []byte("second")); err != nil {
		t.Fatalf("Write() second error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, "test.md"))
	if err != nil {
		t.Fatalf("os.ReadFile() error = %v", err)
	}
	if string(data) != "second" {
		t.Fatalf("file data = %q, want %q", string(data), "second")
	}
}

func TestWriteAtRootLevelSucceeds(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("sources/page.md", []byte("ok")); err != nil {
		t.Fatalf("Write() root-relative error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, "sources", "page.md"))
	if err != nil {
		t.Fatalf("os.ReadFile() error = %v", err)
	}
	if string(data) != "ok" {
		t.Fatalf("file data = %q, want %q", string(data), "ok")
	}
}

func TestWriteNestedNewDirectoriesCreatesParents(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("a/b/c/deep.md", []byte("deep")); err != nil {
		t.Fatalf("Write() nested error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(root, "a", "b", "c", "deep.md"))
	if err != nil {
		t.Fatalf("os.ReadFile() error = %v", err)
	}
	if string(data) != "deep" {
		t.Fatalf("file data = %q, want %q", string(data), "deep")
	}
}

func TestWriteRejectsSchema(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	err := store.Write("_schema.md", []byte("x"))
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Write() schema error = %v, want ErrPermission", err)
	}
}

func TestStat(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		ExcludeRead: []string{"private"},
	})

	before := time.Now().Add(-time.Second)
	if err := store.Write("sources/page.md", []byte("hello world")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	after := time.Now().Add(time.Second)

	size, mtime, err := store.Stat("sources/page.md")
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if size != int64(len("hello world")) {
		t.Fatalf("Stat() size = %d, want %d", size, len("hello world"))
	}
	if mtime.Before(before) || mtime.After(after) {
		t.Fatalf("Stat() mtime = %v, want within [%v, %v]", mtime, before, after)
	}

	_, _, err = store.Stat("sources/missing.md")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Stat() missing error = %v, want ErrNotFound", err)
	}

	mustWriteFile(t, filepath.Join(root, "private", "secret.md"), "secret")
	_, _, err = store.Stat("private/secret.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Stat() exclude_read error = %v, want ErrPermission", err)
	}
}

// A page stored under its NFD name must still be found by the NFC path
// ingest records. On a case- and normalization-sensitive filesystem (Linux
// CI) the two names are distinct, which is how the macOS SMB client behaves
// after a directory listing; without the fallback, ingest treats the page as
// missing and re-digests its source.
func TestStatAndReadFallBackToNFDName(t *testing.T) {
	root := t.TempDir()
	store := newNFDTestStorage(t, root, &config.Config{})
	nfc := norm.NFC.String("sources/한글-페이지.md")
	mustWriteFile(t, filepath.Join(root, norm.NFD.String(nfc)), "nfd body")

	size, _, err := store.Stat(nfc)
	if err != nil {
		t.Fatalf("Stat(NFC) error = %v, want the NFD-named page", err)
	}
	if size != int64(len("nfd body")) {
		t.Fatalf("Stat(NFC) size = %d, want %d", size, len("nfd body"))
	}
	data, err := store.Read(nfc)
	if err != nil || string(data) != "nfd body" {
		t.Fatalf("Read(NFC) = %q, %v; want the NFD-named page", data, err)
	}

	if _, _, err := store.Stat(norm.NFC.String("sources/없는-페이지.md")); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Stat(missing) error = %v, want ErrNotFound", err)
	}
}

// Delete, Move, and SameFile must reach an NFD-named page by its NFC path,
// and Move must not replace an NFD-named destination it failed to see.
func TestMutatorsFallBackToNFDName(t *testing.T) {
	root := t.TempDir()
	store := newNFDTestStorage(t, root, &config.Config{})
	nfc := func(s string) string { return norm.NFC.String(s) }
	put := func(p, body string) { mustWriteFile(t, filepath.Join(root, norm.NFD.String(nfc(p))), body) }

	put("sources/지울-페이지.md", "x")
	if err := store.Delete(nfc("sources/지울-페이지.md")); err != nil {
		t.Fatalf("Delete(NFC) error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, norm.NFD.String(nfc("sources/지울-페이지.md")))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Delete left the NFD file: %v", err)
	}

	put("sources/옮길-페이지.md", "move")
	if err := store.Move(nfc("sources/옮길-페이지.md"), "archive/moved.md"); err != nil {
		t.Fatalf("Move(NFC src) error = %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "archive", "moved.md")); err != nil || string(b) != "move" {
		t.Fatalf("Move result = %q, %v", b, err)
	}

	put("sources/원본.md", "src")
	put("sources/있는-대상.md", "keep")
	if err := store.Move(nfc("sources/원본.md"), nfc("sources/있는-대상.md")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Move onto NFD-named destination error = %v, want ErrExist", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, norm.NFD.String(nfc("sources/있는-대상.md")))); string(b) != "keep" {
		t.Fatalf("destination overwritten: %q", b)
	}

	same, err := store.SameFile(nfc("sources/원본.md"), nfc("sources/원본.md"))
	if err != nil || !same {
		t.Fatalf("SameFile(NFC, NFC) = %v, %v; want true", same, err)
	}

	// Existence guards must agree with Write, which now reaches this file.
	if ok, err := store.Exists(nfc("sources/원본.md")); err != nil || !ok {
		t.Fatalf("Exists(NFC) = %v, %v; want true", ok, err)
	}
	if ok, err := store.IsFile(nfc("sources/원본.md")); err != nil || !ok {
		t.Fatalf("IsFile(NFC) = %v, %v; want true", ok, err)
	}
	if ok, err := store.Exists(nfc("sources/없음.md")); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v; want false", ok, err)
	}
}

// Write must update an existing NFD-named file in place, not create a second
// NFC-named file beside it.
func TestWriteUpdatesNFDNamedFile(t *testing.T) {
	root := t.TempDir()
	store := newNFDTestStorage(t, root, &config.Config{})
	nfc := norm.NFC.String("sources/갱신.txt")
	nfdAbs := filepath.Join(root, norm.NFD.String(nfc))
	mustWriteFile(t, nfdAbs, "old")

	if err := store.Write(nfc, []byte("new")); err != nil {
		t.Fatalf("Write(NFC) error = %v", err)
	}
	if b, _ := os.ReadFile(nfdAbs); string(b) != "new" {
		t.Fatalf("NFD file = %q, want updated in place", b)
	}
	ents, err := os.ReadDir(filepath.Join(root, "sources"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("sources/ has %d entries, want 1 (no second spelling)", len(ents))
	}
}

// A missing page whose NFD spelling exceeds the name-length limit is still
// reported as not found, not as an internal error.
func TestMissingPageWithOverlongNFDNameIsNotFound(t *testing.T) {
	root := t.TempDir()
	store := newNFDTestStorage(t, root, &config.Config{})
	// 80 precomposed syllables: 240 bytes in NFC, 560 in NFD (limit 255).
	name := "sources/" + strings.Repeat("한", 80) + ".md"
	// The folder must exist, or the lookup stops there before the name.
	if err := os.MkdirAll(filepath.Join(root, "sources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Stat(name); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Stat() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Read(name); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Read() error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(name); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Delete() error = %v, want ErrNotFound", err)
	}
}

// By default the fallback is off: an NFC request must not reach, overwrite,
// or delete a different NFD file. Off macOS, EnableNFDFallback keeps it off.
func TestNFDFallbackOffByDefaultAndOutsideDarwin(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})
	if store.nfdFallback {
		t.Fatal("NewFSStorage enabled the NFD fallback by default")
	}
	if runtime.GOOS == "darwin" {
		t.Skip("APFS gives both spellings one file, so the file check cannot see a difference")
	}
	store.EnableNFDFallback()
	nfc := norm.NFC.String("sources/다른-파일.md")
	nfdAbs := filepath.Join(root, norm.NFD.String(nfc))
	mustWriteFile(t, nfdAbs, "other page")

	if _, _, err := store.Stat(nfc); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Stat(NFC) error = %v, want ErrNotFound", err)
	}
	if err := store.Write(nfc, []byte("---\ntitle: new\n---\nnew\n")); err != nil {
		t.Fatalf("Write(NFC) error = %v", err)
	}
	if b, _ := os.ReadFile(nfdAbs); string(b) != "other page" {
		t.Fatalf("NFD file = %q, want untouched", b)
	}
	if err := store.Delete(nfc); err != nil {
		t.Fatalf("Delete(NFC) error = %v", err)
	}
	if _, err := os.Lstat(nfdAbs); err != nil {
		t.Fatalf("NFD file removed: %v", err)
	}
}

// An exclude_read entry spelled in NFD must still block a caller that passes
// the NFC spelling, whether the filesystem opens the NFC name directly (APFS)
// or only through the NFD fallback (Linux, the macOS SMB client).
func TestNFDFallbackHonorsExcludeRead(t *testing.T) {
	root := t.TempDir()
	private := norm.NFD.String("비공개")
	store := newNFDTestStorage(t, root, &config.Config{ExcludeRead: []string{private}})
	mustWriteFile(t, filepath.Join(root, private, "secret.md"), "secret")
	nfc := norm.NFC.String("비공개/secret.md")

	if _, _, err := store.Stat(nfc); !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Stat(NFC) error = %v, want ErrPermission", err)
	}
	if data, err := store.Read(nfc); !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Read(NFC) = %q, %v; want ErrPermission", data, err)
	}
}

func TestStatNFDFallbackRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	store := newNFDTestStorage(t, root, &config.Config{})
	outside := filepath.Join(t.TempDir(), "outside.md")
	mustWriteFile(t, outside, "outside")
	nfc := norm.NFC.String("sources/한글-링크.md")
	if err := os.MkdirAll(filepath.Join(root, "sources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, norm.NFD.String(nfc))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Stat(nfc); !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Stat(NFC) error = %v, want ErrSymlink", err)
	}
	if _, err := store.Read(nfc); !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Read(NFC) error = %v, want ErrSymlink", err)
	}
}

func TestStatDirectory(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	mustMkdirAll(t, filepath.Join(root, "sources"))

	size, mtime, err := store.Stat("sources")
	if err != nil {
		t.Fatalf("Stat() dir error = %v", err)
	}
	if mtime.IsZero() {
		t.Fatalf("Stat() dir mtime is zero")
	}
	if size < 0 {
		t.Fatalf("Stat() dir size = %d, want >= 0", size)
	}
}

func TestStatSymlinkRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	realDir := filepath.Join(root, "real")
	mustMkdirAll(t, realDir)
	mustWriteFile(t, filepath.Join(realDir, "page.md"), "content")

	if err := os.Symlink(filepath.Join(realDir, "page.md"), filepath.Join(root, "link.md")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	_, _, err := store.Stat("link.md")
	if !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Stat() symlink error = %v, want ErrSymlink", err)
	}
}

func TestListBehavior(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		Exclude:     []string{".obsidian"},
		ExcludeRead: []string{"private"},
	})

	mustWriteFile(t, filepath.Join(root, "note.md"), "note")
	mustMkdirAll(t, filepath.Join(root, "subdir"))
	mustWriteFile(t, filepath.Join(root, ".obsidian", "ignore.md"), "ignore")
	mustWriteFile(t, filepath.Join(root, "private", "secret.md"), "secret")

	entries, err := store.List(".")
	if err != nil {
		t.Fatalf("List(.) error = %v", err)
	}
	assertListEntry(t, entries, "note.md", "note.md", false)
	assertListEntry(t, entries, "subdir/", "subdir", true)
	if hasEntry(entries, ".obsidian") || hasEntry(entries, ".obsidian/") {
		t.Fatalf("List(.) included excluded entry: %#v", entries)
	}
	if hasEntry(entries, "private") || hasEntry(entries, "private/") {
		t.Fatalf("List(.) included exclude_read entry: %#v", entries)
	}

	entries, err = store.List("subdir")
	if err != nil {
		t.Fatalf("List(subdir) error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("List(subdir) len = %d, want 0", len(entries))
	}

	_, err = store.List("note.md")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("List(file) error = %v, want ErrNotFound", err)
	}
}

func TestExcludeAndExcludeReadSemantics(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		Exclude:     []string{".obsidian"},
		ExcludeRead: []string{"private"},
	})

	mustWriteFile(t, filepath.Join(root, ".obsidian", "visible.md"), "visible")
	mustWriteFile(t, filepath.Join(root, "private", "secret.md"), "secret")
	mustWriteFile(t, filepath.Join(root, "private2", "allowed.md"), "allowed")

	data, err := store.Read(".obsidian/visible.md")
	if err != nil {
		t.Fatalf("Read(exclude) error = %v", err)
	}
	if string(data) != "visible" {
		t.Fatalf("Read(exclude) data = %q, want %q", string(data), "visible")
	}

	ok, err := store.Exists(".obsidian/visible.md")
	if err != nil {
		t.Fatalf("Exists(exclude) error = %v", err)
	}
	if !ok {
		t.Fatalf("Exists(exclude) = false, want true")
	}

	_, err = store.Read("private/secret.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Read(exclude_read) error = %v, want ErrPermission", err)
	}

	ok, err = store.Exists("private/secret.md")
	if err != nil {
		t.Fatalf("Exists(exclude_read) error = %v", err)
	}
	if ok {
		t.Fatalf("Exists(exclude_read) = true, want false")
	}

	_, err = store.List("private")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("List(exclude_read dir) error = %v, want ErrPermission", err)
	}

	data, err = store.Read("private2/allowed.md")
	if err != nil {
		t.Fatalf("Read(prefix collision) error = %v", err)
	}
	if string(data) != "allowed" {
		t.Fatalf("Read(prefix collision) data = %q, want %q", string(data), "allowed")
	}
}

func TestTraversalAndAbsolutePathRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	for _, path := range []string{"../etc/passwd", "sources/../../secret.md", "/tmp/x", "/etc/passwd"} {
		_, err := store.Read(path)
		if !errors.Is(err, cverr.ErrTraversal) {
			t.Fatalf("Read(%q) error = %v, want ErrTraversal", path, err)
		}
		err = store.Write(path, []byte("x"))
		if !errors.Is(err, cverr.ErrTraversal) {
			t.Fatalf("Write(%q) error = %v, want ErrTraversal", path, err)
		}
		_, err = store.List(path)
		if !errors.Is(err, cverr.ErrTraversal) {
			t.Fatalf("List(%q) error = %v, want ErrTraversal", path, err)
		}
		_, err = store.Exists(path)
		if !errors.Is(err, cverr.ErrTraversal) {
			t.Fatalf("Exists(%q) error = %v, want ErrTraversal", path, err)
		}
		_, _, err = store.Stat(path)
		if !errors.Is(err, cverr.ErrTraversal) {
			t.Fatalf("Stat(%q) error = %v, want ErrTraversal", path, err)
		}
	}
}

func TestSymlinkRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	outside := filepath.Join(root, "outside")
	mustMkdirAll(t, outside)
	mustMkdirAll(t, filepath.Join(root, "sub"))
	if err := os.Symlink(outside, filepath.Join(root, "sub", "out")); err != nil {
		t.Fatalf("os.Symlink() ancestor error = %v", err)
	}

	err := store.Write("sub/out/file.md", []byte("x"))
	if !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Write() ancestor symlink error = %v, want ErrSymlink", err)
	}

	if err := os.Remove(filepath.Join(root, "sub", "out")); err != nil {
		t.Fatalf("os.Remove() error = %v", err)
	}
	mustWriteFile(t, filepath.Join(root, "sub", "target.md"), "x")
	if err := os.Symlink(filepath.Join(root, "sub", "target.md"), filepath.Join(root, "sub", "link.md")); err != nil {
		t.Fatalf("os.Symlink() leaf error = %v", err)
	}

	_, err = store.Read("sub/link.md")
	if !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Read() leaf symlink error = %v, want ErrSymlink", err)
	}
}

func TestResolvePathPropagatesNonENOENTLstatError(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	mustMkdirAll(t, filepath.Join(root, "sub"))
	mustWriteFile(t, filepath.Join(root, "sub", "file.md"), "x")

	_, err := store.Read("sub/file.md/child")
	if err == nil {
		t.Fatalf("Read() error = nil, want non-nil")
	}
	if errors.Is(err, cverr.ErrNotFound) || errors.Is(err, cverr.ErrTraversal) || errors.Is(err, cverr.ErrPermission) || errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Read() error = %v, want raw fs error", err)
	}
}

func TestEmptyPathRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	_, err := store.Read("")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Read(\"\") error = %v, want ErrNotFound", err)
	}
	err = store.Write("", []byte("x"))
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Write(\"\") error = %v, want ErrNotFound", err)
	}
	_, err = store.List("")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("List(\"\") error = %v, want ErrNotFound", err)
	}
	_, err = store.Exists("")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Exists(\"\") error = %v, want ErrNotFound", err)
	}
	_, _, err = store.Stat("")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Stat(\"\") error = %v, want ErrNotFound", err)
	}
}

func TestContainsDotDotDelegatesToAdapter(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: "a/../b", want: true},
		{path: "..", want: true},
		{path: "a/b", want: false},
		{path: "...", want: false},
		{path: "a..b", want: false},
		{path: "a/..hidden", want: false},
	}

	for _, tt := range tests {
		if got := adapter.ContainsDotDot(tt.path); got != tt.want {
			t.Fatalf("adapter.ContainsDotDot(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestConcurrentWritesSamePath(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	var wg sync.WaitGroup
	values := []string{"first", "second", "third", "fourth"}
	for _, value := range values {
		wg.Add(1)
		go func(v string) {
			defer wg.Done()
			if err := store.Write("race.md", []byte(v)); err != nil {
				t.Errorf("Write() error = %v", err)
			}
		}(value)
	}
	wg.Wait()

	data, err := os.ReadFile(filepath.Join(root, "race.md"))
	if err != nil {
		t.Fatalf("os.ReadFile() error = %v", err)
	}

	got := string(data)
	if got == "" {
		t.Fatalf("race file empty, want one of %v", values)
	}
	if !containsString(values, got) {
		t.Fatalf("race file = %q, want one of %v", got, values)
	}
}

func TestSameFile(t *testing.T) {
	root := t.TempDir()
	fs := newTestStorage(t, root, &config.Config{})
	mustWriteFile(t, filepath.Join(root, "a.md"), "same")
	mustWriteFile(t, filepath.Join(root, "b.md"), "same")
	if err := os.Link(filepath.Join(root, "a.md"), filepath.Join(root, "link.md")); err != nil {
		t.Fatalf("os.Link: %v", err)
	}

	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"same path", "a.md", "a.md", true},
		{"hard link", "a.md", "link.md", true},
		{"distinct files with equal bytes", "a.md", "b.md", false},
	} {
		got, err := fs.SameFile(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("%s: SameFile(%q, %q) = %v, %v; want %v", tc.name, tc.a, tc.b, got, err, tc.want)
		}
	}
	if _, err := fs.SameFile("missing.md", "a.md"); !errors.Is(err, cverr.ErrNotFound) {
		t.Errorf("SameFile(missing) error = %v, want ErrNotFound", err)
	}
}

func newTestStorage(t *testing.T, root string, cfg *config.Config) *FSStorage {
	t.Helper()
	if cfg.Exclude == nil {
		cfg.Exclude = []string{}
	}
	if cfg.ExcludeRead == nil {
		cfg.ExcludeRead = []string{}
	}
	return NewFSStorage(root, cfg)
}

// newNFDTestStorage forces the NFD fallback on, so its logic is exercised
// on Linux, where the two spellings are distinct files a test can create.
func newNFDTestStorage(t *testing.T, root string, cfg *config.Config) *FSStorage {
	t.Helper()
	fs := newTestStorage(t, root, cfg)
	fs.nfdFallback = true
	return fs
}

func mustWriteFile(t *testing.T, path, data string) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("os.WriteFile(%q) error = %v", path, err)
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q) error = %v", path, err)
	}
}

func assertListEntry(t *testing.T, entries []ListEntry, path, name string, isDir bool) {
	t.Helper()
	for _, entry := range entries {
		if entry.Path == path {
			if entry.Name != name {
				t.Fatalf("entry %q name = %q, want %q", path, entry.Name, name)
			}
			if entry.IsDir != isDir {
				t.Fatalf("entry %q isDir = %v, want %v", path, entry.IsDir, isDir)
			}
			if isDir && !strings.HasSuffix(entry.Path, string(os.PathSeparator)) {
				t.Fatalf("dir entry %q missing trailing separator", entry.Path)
			}
			if !isDir && strings.HasSuffix(entry.Path, string(os.PathSeparator)) {
				t.Fatalf("file entry %q has trailing separator", entry.Path)
			}
			return
		}
	}
	t.Fatalf("entry %q not found in %#v", path, entries)
}

func hasEntry(entries []ListEntry, path string) bool {
	for _, entry := range entries {
		if entry.Path == path {
			return true
		}
	}
	return false
}

func TestWriteExcludeReadBlocked(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{
		Exclude:     []string{},
		ExcludeRead: []string{"private"},
	})

	err := store.Write("private/secret.md", []byte("should fail"))
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Write to exclude_read dir: expected ErrPermission, got %v", err)
	}

	// Verify non-excluded write still works
	err = store.Write("notes/ok.md", []byte("should succeed"))
	if err != nil {
		t.Fatalf("Write to non-excluded dir: %v", err)
	}
}

func TestMoveHappyPath(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("sources/a.md", []byte("content")); err != nil {
		t.Fatal(err)
	}

	if err := store.Move("sources/a.md", "sources/_archived/a-abcd1234.md"); err != nil {
		t.Fatalf("Move() error = %v", err)
	}

	if _, err := store.Read("sources/a.md"); !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("src should be gone, got err = %v", err)
	}

	data, err := store.Read("sources/_archived/a-abcd1234.md")
	if err != nil {
		t.Fatalf("dst Read() error = %v", err)
	}
	if string(data) != "content" {
		t.Fatalf("dst content = %q, want %q", string(data), "content")
	}
}

func TestMoveMissingSrc(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	err := store.Move("sources/nope.md", "sources/_archived/nope.md")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Move missing src: expected ErrNotFound, got %v", err)
	}
}

func TestMoveTraversalRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("sources/a.md", []byte("content")); err != nil {
		t.Fatal(err)
	}

	err := store.Move("../escape", "sources/b.md")
	if !errors.Is(err, cverr.ErrTraversal) {
		t.Fatalf("Move traversal src: expected ErrTraversal, got %v", err)
	}

	err = store.Move("sources/a.md", "../escape")
	if !errors.Is(err, cverr.ErrTraversal) {
		t.Fatalf("Move traversal dst: expected ErrTraversal, got %v", err)
	}
}

func TestMoveSymlinkRejected(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	real := filepath.Join(root, "real.md")
	if err := os.WriteFile(real, []byte("real"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link.md")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	err := store.Move("link.md", "dst.md")
	if !errors.Is(err, cverr.ErrSymlink) {
		t.Fatalf("Move symlink src: expected ErrSymlink, got %v", err)
	}
}

func TestMoveAutoMkdir(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("a.md", []byte("content")); err != nil {
		t.Fatal(err)
	}

	if err := store.Move("a.md", "deep/nested/dir/a.md"); err != nil {
		t.Fatalf("Move auto-mkdir error = %v", err)
	}

	data, err := store.Read("deep/nested/dir/a.md")
	if err != nil {
		t.Fatalf("Read after move error = %v", err)
	}
	if string(data) != "content" {
		t.Fatalf("content = %q, want %q", string(data), "content")
	}
}

func TestMoveRejectsSchema(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("a.md", []byte("content")); err != nil {
		t.Fatal(err)
	}

	err := store.Move("a.md", "_schema.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Move to schema: expected ErrPermission, got %v", err)
	}
}

func TestMoveRejectsExcludeReadSource(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{ExcludeRead: []string{"private"}})

	mustWriteFile(t, filepath.Join(root, "private", "secret.md"), "secret")

	err := store.Move("private/secret.md", "archive/secret.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Move exclude_read src: expected ErrPermission, got %v", err)
	}
}

func TestMoveRejectsExcludeReadDestination(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{ExcludeRead: []string{"private"}})

	if err := store.Write("notes/secret.md", []byte("secret")); err != nil {
		t.Fatal(err)
	}

	err := store.Move("notes/secret.md", "private/secret.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Move exclude_read dst: expected ErrPermission, got %v", err)
	}
}

func TestMoveMissingProtectedSourceReturnsPermission(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{ExcludeRead: []string{"private"}})

	err := store.Move("private/missing.md", "archive/missing.md")
	if !errors.Is(err, cverr.ErrPermission) {
		t.Fatalf("Move missing protected src: expected ErrPermission, got %v", err)
	}
}

func TestMovePreservesOccupiedDestination(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("sources/a.md", []byte("source")); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("archive/a.md", []byte("existing")); err != nil {
		t.Fatal(err)
	}

	err := store.Move("sources/a.md", "archive/a.md")
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("Move occupied dst: expected os.ErrExist, got %v", err)
	}

	srcData, err := store.Read("sources/a.md")
	if err != nil {
		t.Fatalf("Read src after failed move error = %v", err)
	}
	if string(srcData) != "source" {
		t.Fatalf("src content after failed move = %q, want %q", string(srcData), "source")
	}

	dstData, err := store.Read("archive/a.md")
	if err != nil {
		t.Fatalf("Read dst after failed move error = %v", err)
	}
	if string(dstData) != "existing" {
		t.Fatalf("dst content after failed move = %q, want %q", string(dstData), "existing")
	}
}

func TestMoveMissingSourceWinsOverOccupiedDestination(t *testing.T) {
	root := t.TempDir()
	store := newTestStorage(t, root, &config.Config{})

	if err := store.Write("archive/a.md", []byte("existing")); err != nil {
		t.Fatal(err)
	}

	err := store.Move("sources/missing.md", "archive/a.md")
	if !errors.Is(err, cverr.ErrNotFound) {
		t.Fatalf("Move missing src with occupied dst: expected ErrNotFound, got %v", err)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
