package scp

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/ssh"
)

// fileSystemHandler is a Handler implementation for a given root path.
type fileSystemHandler struct{ root string }

var _ Handler = &fileSystemHandler{}

// NewFileSystemHandler return a Handler based on the given dir.
func NewFileSystemHandler(root string) Handler {
	return &fileSystemHandler{
		root: filepath.Clean(root),
	}
}

func (h *fileSystemHandler) chtimes(path string, mtime, atime int64) error {
	if mtime == 0 || atime == 0 {
		return nil
	}
	r, name, err := h.inRoot(path)
	if err != nil {
		return err
	}
	defer r.Close() //nolint:errcheck
	if err := r.Chtimes(
		name,
		time.Unix(atime, 0),
		time.Unix(mtime, 0),
	); err != nil {
		return fmt.Errorf("failed to chtimes: %q: %w", path, err)
	}
	return nil
}

func (h *fileSystemHandler) prefixed(path string) (string, error) {
	clean := filepath.Clean(path)
	joined := clean
	if !isWithinRoot(h.root, clean) {
		safe := filepath.Clean("/" + path)
		joined = filepath.Join(h.root, safe)
		if !isWithinRoot(h.root, joined) {
			return "", fmt.Errorf("path traversal detected: %q resolves outside root", path)
		}
	}
	if err := h.confined(joined); err != nil {
		return "", err
	}
	return joined, nil
}

// isWithinRoot compares native filesystem paths by whole components.
// Unlike isWithin, it does not expect slash-normalized entry paths.
func isWithinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// inRoot validates path and returns an os.Root for h.root along with path
// relative to it. Writes go through the Root so the kernel refuses to follow a
// symlink out of root at open time, which covers dangling symlinks and links
// swapped in after the check above.
func (h *fileSystemHandler) inRoot(path string) (*os.Root, string, error) {
	p, err := h.prefixed(path)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(h.root, p)
	if err != nil {
		return nil, "", err //nolint:wrapcheck
	}
	r, err := os.OpenRoot(h.root)
	if err != nil {
		return nil, "", fmt.Errorf("failed to open root %q: %w", h.root, err)
	}
	return r, rel, nil
}

// confined reports whether path, with symlinks resolved, is still inside root.
//
// The checks above operate on the string, and a symlink sitting inside root
// points wherever its target says. Both sinks, os.Open and os.OpenFile, follow
// symlinks, so a lexical decision does not describe the file that gets touched.
//
// The path being written to usually does not exist yet, which is why this walks
// up to the nearest resolvable ancestor instead of resolving path itself. Once
// that ancestor is known to be inside root, the components below it cannot
// leave: they have already been cleaned of "..". A dangling symlink also fails
// to resolve, so writes additionally go through inRoot.
func (h *fileSystemHandler) confined(path string) error {
	// The root can itself sit behind a symlink, /var on macOS being the common
	// case, so compare resolved against resolved or everything looks like an
	// escape.
	// Absolute paths also keep relative roots and absolute symlink targets
	// comparable.
	root, err := filepath.Abs(h.root)
	if err != nil {
		return fmt.Errorf("failed to resolve root %q: %w", h.root, err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("failed to resolve root %q: %w", h.root, err)
	}

	cur, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("failed to resolve %q: %w", path, err)
	}
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if !isWithinRoot(root, resolved) {
				return fmt.Errorf("path traversal detected: %q resolves outside root", path)
			}
			return nil
		}
		// A component we are not allowed to look at could be a symlink, so
		// there is nothing to conclude. Every other failure means the name
		// names no file, missing or ENOTDIR or syntax the platform rejects
		// outright, as Windows does for a glob metacharacter, so keep walking.
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("failed to resolve %q: %w", path, err)
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			// Walked to the filesystem root without resolving anything, so
			// nothing ties this path to root.
			return fmt.Errorf("path traversal detected: %q resolves outside root", path)
		}
		cur = parent
	}
}

func (h *fileSystemHandler) Glob(_ ssh.Session, s string) ([]string, error) {
	p, err := h.prefixed(s)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(p)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}

	var safe []string
	for _, match := range matches {
		if !isWithinRoot(h.root, match) {
			continue
		}
		rel, err := filepath.Rel(h.root, match)
		if err != nil {
			return nil, err //nolint:wrapcheck
		}
		safe = append(safe, rel)
	}
	return safe, nil
}

func (h *fileSystemHandler) WalkDir(_ ssh.Session, path string, fn fs.WalkDirFunc) error {
	p, err := h.prefixed(path)
	if err != nil {
		return err
	}
	return filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error { //nolint:wrapcheck
		// if h.root is ./foo/bar, we don't want to server `bar` as the root,
		// but instead its contents.
		if path == h.root {
			return err
		}
		return fn(path, d, err)
	})
}

func (h *fileSystemHandler) NewDirEntry(_ ssh.Session, name string) (*DirEntry, error) {
	path, err := h.prefixed(name)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open dir: %q: %w", path, err)
	}
	return &DirEntry{
		Children: []Entry{},
		Name:     info.Name(),
		Filepath: path,
		Mode:     info.Mode(),
		Mtime:    info.ModTime().Unix(),
		Atime:    info.ModTime().Unix(),
	}, nil
}

func (h *fileSystemHandler) NewFileEntry(_ ssh.Session, name string) (*FileEntry, func() error, error) {
	path, err := h.prefixed(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to stat %q: %w", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open %q: %w", path, err)
	}
	return &FileEntry{
		Name:     info.Name(),
		Filepath: path,
		Mode:     info.Mode(),
		Size:     info.Size(),
		Mtime:    info.ModTime().Unix(),
		Atime:    info.ModTime().Unix(),
		Reader:   f,
	}, f.Close, nil
}

func (h *fileSystemHandler) Mkdir(_ ssh.Session, entry *DirEntry) error {
	r, name, err := h.inRoot(entry.Filepath)
	if err != nil {
		return err
	}
	defer r.Close() //nolint:errcheck
	if err := r.Mkdir(name, entry.Mode); err != nil {
		return fmt.Errorf("failed to create dir: %q: %w", entry.Filepath, err)
	}
	return h.chtimes(entry.Filepath, entry.Mtime, entry.Atime)
}

func (h *fileSystemHandler) Write(_ ssh.Session, entry *FileEntry) (int64, error) {
	r, name, err := h.inRoot(entry.Filepath)
	if err != nil {
		return 0, err
	}
	defer r.Close() //nolint:errcheck
	f, err := r.OpenFile(name, os.O_TRUNC|os.O_RDWR|os.O_CREATE, entry.Mode)
	if err != nil {
		return 0, fmt.Errorf("failed to open file: %q: %w", entry.Filepath, err)
	}
	defer f.Close() //nolint:errcheck
	written, err := io.Copy(f, entry.Reader)
	if err != nil {
		return 0, fmt.Errorf("failed to write file: %q: %w", entry.Filepath, err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("failed to close file: %q: %w", entry.Filepath, err)
	}
	return written, h.chtimes(entry.Filepath, entry.Mtime, entry.Atime)
}
