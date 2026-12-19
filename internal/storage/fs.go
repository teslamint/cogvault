package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/teslamint/cogvault/internal/adapter"
	"github.com/teslamint/cogvault/internal/config"
	cverr "github.com/teslamint/cogvault/internal/errors"
	"github.com/teslamint/cogvault/internal/terms"
	"golang.org/x/text/unicode/norm"
)

type FSStorage struct {
	root string
	cfg  *config.Config
	mu   sync.Mutex
	// nfdFallback enables the NFD retry in nfdAlias. It is off by default:
	// on a normalization-sensitive filesystem the NFC and NFD spellings can
	// be two different files, and the retry would read, overwrite, or delete
	// one the caller never named. Only ingest turns it on, and only on macOS
	// (EnableNFDFallback).
	nfdFallback bool
}

func NewFSStorage(root string, cfg *config.Config) *FSStorage {
	return &FSStorage{
		root: root,
		cfg:  cfg,
	}
}

// EnableNFDFallback turns on the NFD retry for this store when the process
// runs on macOS. Ingest calls it for the wiki it owns: there the macOS SMB
// client can stop resolving an NFC page name after a directory listing while
// the NFD name the server stores still resolves, and a missed lookup would
// make ingest re-digest and overwrite an existing page. The retry is not a
// general file-name policy, so MCP tools and other commands keep exact-path
// lookups.
func (fs *FSStorage) EnableNFDFallback() {
	fs.nfdFallback = runtime.GOOS == "darwin"
}

func (fs *FSStorage) Read(path string) ([]byte, error) {
	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	if fs.isExcludeRead(cleaned) {
		return nil, fmt.Errorf("storage.Read %s: %w", path, cverr.ErrPermission)
	}

	data, err := os.ReadFile(absPath)
	if errors.Is(err, os.ErrNotExist) {
		alt, altErr := fs.nfdAlias(cleaned)
		if altErr != nil {
			return nil, fmt.Errorf("storage.Read %s: %w", path, altErr)
		}
		if alt == "" {
			return nil, fmt.Errorf("storage.Read %s: %w", path, cverr.ErrNotFound)
		}
		data, err = os.ReadFile(alt)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("storage.Read %s: %w", path, cverr.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("storage.Read %s: %w", path, err)
	}
	return data, nil
}

func (fs *FSStorage) Write(path string, data []byte) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return err
	}

	if fs.isExcludeRead(cleaned) {
		return fmt.Errorf("storage.Write %s: %w", path, cverr.ErrPermission)
	}

	if isGitControlled(cleaned) {
		return fmt.Errorf("storage.Write %s: %w", path, cverr.ErrPermission)
	}

	if cleaned == filepath.Clean(fs.cfg.SchemaPath()) {
		return fmt.Errorf("storage.Write %s: %w", path, cverr.ErrPermission)
	}

	// Write to an existing NFD-named file instead of creating a second file
	// beside it that Read and Stat would then prefer.
	if _, statErr := os.Lstat(absPath); errors.Is(statErr, os.ErrNotExist) {
		alt, altErr := fs.nfdAlias(cleaned)
		if altErr != nil {
			return fmt.Errorf("storage.Write %s: %w", path, altErr)
		}
		if alt != "" {
			absPath = alt
		}
	}

	if strings.EqualFold(filepath.Ext(cleaned), ".md") {
		existing, readErr := os.ReadFile(absPath)
		if readErr == nil {
			if err := terms.CheckOverwrite(existing, data); err != nil {
				return fmt.Errorf("storage.Write %s: %w", path, err)
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return fmt.Errorf("storage.Write %s: read existing Markdown: %w", path, readErr)
		}
	}

	// TOCTOU: a race window exists between resolvePath (symlink check) and
	// MkdirAll/WriteFile. An external actor could replace a parent directory
	// with a symlink in between. Accepted for single-user local MVP.
	// See docs/decisions/0004-storage-toctou.md.
	parentDir := filepath.Dir(absPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil { // #nosec G301 -- wiki content is shared with the user's editor and other hosts (SMB); the umask still applies
		return fmt.Errorf("storage.Write %s: %w", path, err)
	}
	if err := os.WriteFile(absPath, data, 0o644); err != nil { // #nosec G306 -- wiki pages are user-readable documents; the umask still applies
		return fmt.Errorf("storage.Write %s: %w", path, err)
	}
	return nil
}

func (fs *FSStorage) Delete(path string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return err
	}

	if fs.isExcludeRead(cleaned) {
		return fmt.Errorf("storage.Delete %s: %w", path, cverr.ErrPermission)
	}

	if isGitControlled(cleaned) {
		return fmt.Errorf("storage.Delete %s: %w", path, cverr.ErrPermission)
	}

	if cleaned == filepath.Clean(fs.cfg.SchemaPath()) {
		return fmt.Errorf("storage.Delete %s: %w", path, cverr.ErrPermission)
	}

	absPath, err = fs.existingPath(absPath, cleaned)
	if err != nil {
		return fmt.Errorf("storage.Delete %s: %w", path, err)
	}
	if err := os.Remove(absPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("storage.Delete %s: %w", path, cverr.ErrNotFound)
		}
		return fmt.Errorf("storage.Delete %s: %w", path, err)
	}
	return nil
}

// WriteSchema writes data to the configured schema path for init bootstrap.
// Idempotent: returns nil if the file already exists.
// Reuses resolvePath for symlink/traversal security.
func (fs *FSStorage) WriteSchema(data []byte) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	absPath, _, err := fs.resolvePath(fs.cfg.SchemaPath())
	if err != nil {
		return err
	}

	if info, err := os.Stat(absPath); err == nil {
		if info.IsDir() {
			return fmt.Errorf("storage.WriteSchema: schema path is a directory")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage.WriteSchema: %w", err)
	}

	parentDir := filepath.Dir(absPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil { // #nosec G301 -- wiki content is shared with the user's editor and other hosts (SMB); the umask still applies
		return fmt.Errorf("storage.WriteSchema: %w", err)
	}
	if err := os.WriteFile(absPath, data, 0o644); err != nil { // #nosec G306 -- the schema is a user-readable wiki document; the umask still applies
		return fmt.Errorf("storage.WriteSchema: %w", err)
	}
	return nil
}

func (fs *FSStorage) Move(src, dst string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	absSrc, cleanedSrc, err := fs.resolvePath(src)
	if err != nil {
		return err
	}
	if fs.isExcludeRead(cleanedSrc) || cleanedSrc == filepath.Clean(fs.cfg.SchemaPath()) || isGitControlled(cleanedSrc) {
		return fmt.Errorf("storage.Move %s: %w", src, cverr.ErrPermission)
	}

	absDst, cleanedDst, err := fs.resolvePath(dst)
	if err != nil {
		return err
	}
	if fs.isExcludeRead(cleanedDst) || cleanedDst == filepath.Clean(fs.cfg.SchemaPath()) || isGitControlled(cleanedDst) {
		return fmt.Errorf("storage.Move %s: %w", dst, cverr.ErrPermission)
	}

	absSrc, err = fs.existingPath(absSrc, cleanedSrc)
	if err != nil {
		return fmt.Errorf("storage.Move %s: %w", src, err)
	}

	// The destination check also tries the NFD spelling: a missed lookup
	// would otherwise let the rename replace an existing page.
	if _, err := fs.existingPath(absDst, cleanedDst); err == nil {
		return fmt.Errorf("storage.Move %s: %w", dst, os.ErrExist)
	} else if !errors.Is(err, cverr.ErrNotFound) {
		return fmt.Errorf("storage.Move %s: %w", dst, err)
	}

	if err := os.MkdirAll(filepath.Dir(absDst), 0o755); err != nil { // #nosec G301 -- wiki content is shared with the user's editor and other hosts (SMB); the umask still applies
		return fmt.Errorf("storage.Move %s: %w", dst, err)
	}
	if err := os.Rename(absSrc, absDst); err != nil {
		return fmt.Errorf("storage.Move %s -> %s: %w", src, dst, err)
	}
	return nil
}

func (fs *FSStorage) List(prefix string) ([]ListEntry, error) {
	absPath, cleaned, err := fs.resolvePath(prefix)
	if err != nil {
		return nil, err
	}
	if fs.isExcludeRead(cleaned) {
		return nil, fmt.Errorf("storage.List %s: %w", prefix, cverr.ErrPermission)
	}

	info, err := os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("storage.List %s: %w", prefix, cverr.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("storage.List %s: %w", prefix, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("storage.List %s: %w", prefix, cverr.ErrNotFound)
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return nil, fmt.Errorf("storage.List %s: %w", prefix, err)
	}

	result := make([]ListEntry, 0, len(entries))
	for _, entry := range entries {
		childPath := filepath.Join(cleaned, entry.Name())
		if fs.isAllExcluded(childPath) {
			continue
		}

		pathField := childPath
		if entry.IsDir() {
			pathField += string(os.PathSeparator)
		}
		result = append(result, ListEntry{
			Path:  pathField,
			Name:  entry.Name(),
			IsDir: entry.IsDir(),
		})
	}
	return result, nil
}

func (fs *FSStorage) Exists(path string) (bool, error) {
	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return false, err
	}
	if fs.isExcludeRead(cleaned) {
		return false, nil
	}

	absPath, err = fs.existingPath(absPath, cleaned)
	if errors.Is(err, cverr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage.Exists %s: %w", path, err)
	}
	_, err = os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage.Exists %s: %w", path, err)
	}
	return true, nil
}

func (fs *FSStorage) SameFile(a, b string) (bool, error) {
	infoA, err := fs.statForSameFile(a)
	if err != nil {
		return false, err
	}
	infoB, err := fs.statForSameFile(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(infoA, infoB), nil
}

func (fs *FSStorage) statForSameFile(path string) (os.FileInfo, error) {
	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return nil, err
	}
	if fs.isExcludeRead(cleaned) {
		return nil, fmt.Errorf("storage.SameFile %s: %w", path, cverr.ErrPermission)
	}
	absPath, err = fs.existingPath(absPath, cleaned)
	if err != nil {
		return nil, fmt.Errorf("storage.SameFile %s: %w", path, err)
	}
	info, err := os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("storage.SameFile %s: %w", path, cverr.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("storage.SameFile %s: %w", path, err)
	}
	return info, nil
}

func (fs *FSStorage) IsFile(path string) (bool, error) {
	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return false, err
	}
	if fs.isExcludeRead(cleaned) {
		return false, nil
	}

	absPath, err = fs.existingPath(absPath, cleaned)
	if errors.Is(err, cverr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage.IsFile %s: %w", path, err)
	}
	info, err := os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage.IsFile %s: %w", path, err)
	}
	return info.Mode().IsRegular(), nil
}

func (fs *FSStorage) Stat(path string) (int64, time.Time, error) {
	absPath, cleaned, err := fs.resolvePath(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	if fs.isExcludeRead(cleaned) {
		return 0, time.Time{}, fmt.Errorf("storage.Stat %s: %w", path, cverr.ErrPermission)
	}

	info, err := os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		alt, altErr := fs.nfdAlias(cleaned)
		if altErr != nil {
			return 0, time.Time{}, fmt.Errorf("storage.Stat %s: %w", path, altErr)
		}
		if alt == "" {
			return 0, time.Time{}, fmt.Errorf("storage.Stat %s: %w", path, cverr.ErrNotFound)
		}
		info, err = os.Stat(alt)
	}
	if errors.Is(err, os.ErrNotExist) {
		return 0, time.Time{}, fmt.Errorf("storage.Stat %s: %w", path, cverr.ErrNotFound)
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("storage.Stat %s: %w", path, err)
	}
	return info.Size(), info.ModTime(), nil
}

// existingPath returns absPath when it exists, else the NFD alias of cleaned
// when that exists. A miss in both spellings returns cverr.ErrNotFound.
func (fs *FSStorage) existingPath(absPath, cleaned string) (string, error) {
	_, err := os.Lstat(absPath)
	if err == nil {
		return absPath, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	alt, err := fs.nfdAlias(cleaned)
	if err != nil {
		return "", err
	}
	if alt == "" {
		return "", cverr.ErrNotFound
	}
	return alt, nil
}

// nfdAlias returns the absolute path of the NFD spelling of cleaned when that
// spelling differs and exists, or "" when it does not. Ingest stores page
// paths in NFC, but the NAS SMB client on macOS can stop resolving an NFC
// name after a directory listing while still resolving the NFD name the
// server stores, so a lookup that misses retries the NFD spelling. The
// alias goes through resolvePath, so a symlink on it is rejected the same
// way as on the original path; isExcludeRead already compared the original
// path in NFC, which covers the alias.
func (fs *FSStorage) nfdAlias(cleaned string) (string, error) {
	if !fs.nfdFallback {
		return "", nil
	}
	nfd := norm.NFD.String(cleaned)
	if nfd == cleaned {
		return "", nil
	}
	absPath, _, err := fs.resolvePath(nfd)
	if errors.Is(err, syscall.ENAMETOOLONG) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(absPath)
	// NFD can be longer than NFC; a name the filesystem cannot hold in NFD
	// has no NFD file, so the original lookup's miss stands.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", cverr.ErrSymlink
	}
	return absPath, nil
}

func (fs *FSStorage) resolvePath(path string) (string, string, error) {
	if path == "" {
		return "", "", fmt.Errorf("storage: %q: %w", path, cverr.ErrNotFound)
	}
	if filepath.IsAbs(path) {
		return "", "", fmt.Errorf("storage: %s: %w", path, cverr.ErrTraversal)
	}
	if adapter.ContainsDotDot(path) {
		return "", "", fmt.Errorf("storage: %s: %w", path, cverr.ErrTraversal)
	}

	cleaned := filepath.Clean(path)
	absPath := filepath.Join(fs.root, cleaned)
	parts := strings.Split(cleaned, string(os.PathSeparator))
	current := fs.root

	for _, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", "", fmt.Errorf("storage: %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("storage: %s: %w", path, cverr.ErrSymlink)
		}
	}

	return absPath, cleaned, nil
}

// isExcludeRead compares in NFC so an entry and a path that differ only in
// Unicode normalization match: APFS and the SMB client resolve either
// spelling to the same file.
func (fs *FSStorage) isExcludeRead(path string) bool {
	cleanedPath := norm.NFC.String(filepath.Clean(path))
	for _, entry := range fs.cfg.ExcludeRead {
		if adapter.HasPathPrefix(cleanedPath, norm.NFC.String(filepath.Clean(entry))) {
			return true
		}
	}
	return false
}

func (fs *FSStorage) isAllExcluded(path string) bool {
	cleanedPath := filepath.Clean(path)
	for _, entry := range fs.cfg.AllExcluded() {
		if adapter.HasPathPrefix(cleanedPath, filepath.Clean(entry)) {
			return true
		}
	}
	return false
}

// isGitControlled reports whether path targets git's own control directory
// or a file git reads as configuration when it walks the working tree.
//
// This is a hard, non-configurable boundary rather than a default entry in
// cfg.Exclude, because it is load-bearing against remote code execution
// rather than for tidiness: the wiki auto-commit safety net (0024) runs
// `git add` over operator-owned content, and `git add` executes the clean
// filter named by a `.gitattributes` entry, with the filter's command line
// defined in `.git/config`. Letting a caller write both files turns "an
// attacker with a valid credential can overwrite wiki pages" — 0024's
// documented threat ceiling — into arbitrary command execution as the
// cogvault server process, triggered by the *next* ordinary write from
// anyone. Making it configurable would let an operator re-open that hole by
// editing a list that otherwise only controls which pages show up in search.
//
// Matching is per path component, at any depth: `.gitattributes` applies to
// the directory it sits in, so a nested one is as exploitable as one at the
// wiki root. `.gitignore` is deliberately not matched — it selects paths,
// it never names a command to run.
//
// Comparison is case-insensitive because the guard's job is to protect the
// files git will actually open, and on a case-insensitive filesystem (APFS
// by default on macOS, this project's primary platform; NTFS likewise) a
// write to `.GIT/config` or `.GitAttributes` lands in the real `.git/config`
// and `.gitattributes`. A case-sensitive comparison here is a complete
// bypass of the boundary, verified end-to-end before this was fixed.
// Rejecting `.GIT` on a case-sensitive filesystem too is intentional and
// free: no legitimate wiki page is named that, and the guard must not
// depend on the filesystem semantics of the host it happens to run on.
//
// The check covers every mutating entry point, not only the ones that
// currently auto-commit: the post-ingest `git add -A -- .` snapshot stages
// whatever is on disk regardless of which call put it there.
func isGitControlled(path string) bool {
	for _, part := range strings.Split(filepath.Clean(path), string(os.PathSeparator)) {
		for _, reserved := range [...]string{".git", ".gitattributes", ".gitmodules"} {
			if strings.EqualFold(part, reserved) {
				return true
			}
		}
	}
	return false
}
