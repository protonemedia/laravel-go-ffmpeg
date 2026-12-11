package ffmpeg

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Workspace is a private staging directory. [Workspace.Close] removes it, and so does the
// garbage collector once nothing refers to the workspace any more.
type Workspace struct {
	path   string
	engine *Engine
	once   sync.Once
}

// NewWorkspace creates a laravel-ffmpeg- directory under Config.TemporaryFilesRoot, readable
// only by its owner on Unix. It fails with ErrCancelled or ErrTimeout when the engine has
// already been stopped.
func NewWorkspace(engine *Engine) (*Workspace, error) {
	if err := engine.check(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(engine.Config.TemporaryFilesRoot, "laravel-ffmpeg-")
	if err != nil {
		return nil, ioError(err)
	}
	w := &Workspace{path: dir, engine: engine}
	runtime.AddCleanup(w, func(dir string) { _ = os.RemoveAll(dir) }, dir)
	return w, nil
}

// Path returns the workspace directory.
func (w *Workspace) Path() string { return w.path }

// Close removes the workspace directory and everything in it.
func (w *Workspace) Close() error {
	var err error
	w.once.Do(func() { err = os.RemoveAll(w.path) })
	return err
}

// Publish copies staged, a non-empty file inside the workspace, onto the destination's
// filesystem first, so the destination appears in one rename.
func (w *Workspace) Publish(staged, destination string) error {
	if err := w.engine.check(); err != nil {
		return err
	}
	info, err := os.Lstat(staged)
	if err != nil {
		return ioError(err)
	}
	real, err := filepath.EvalSymlinks(staged)
	if err != nil {
		return ioError(err)
	}
	root, err := filepath.EvalSymlinks(w.path)
	if err != nil {
		return ioError(err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || !within(real, root) {
		return Invalid("Expected a non-empty artifact in the export workspace")
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return ioError(err)
	}
	temp, err := os.CreateTemp(parent, ".tmp")
	if err != nil {
		return ioError(err)
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	source, err := os.Open(staged)
	if err != nil {
		return ioError(err)
	}
	defer source.Close()
	if _, err := io.Copy(temp, source); err != nil {
		return ioError(err)
	}
	if err := temp.Sync(); err != nil {
		return ioError(err)
	}
	if err := temp.Close(); err != nil {
		return ioError(err)
	}
	if err := w.engine.check(); err != nil {
		return err
	}
	return ioError(os.Rename(temp.Name(), destination))
}

func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ExportResult lists the local files an export published.
type ExportResult struct {
	// Files holds the paths of the published files. A multi-output export lists them in
	// output order, and a streaming export lists its entry manifest first.
	Files []string
	// Artifacts holds the typed file metadata that HLS exports record.
	Artifacts ArtifactInventory[string]
}

// File returns the first published file, such as the single output or a streaming entry
// manifest.
func (r *ExportResult) File() (string, bool) {
	if len(r.Files) == 0 {
		return "", false
	}
	return r.Files[0], true
}

// Delete removes the published files, ignoring those already removed. When the artifact
// inventory isn't empty, it removes only its owned artifacts instead.
func (r *ExportResult) Delete() error {
	if !r.Artifacts.IsEmpty() {
		return DeleteOwned(r.Artifacts)
	}
	for _, file := range r.Files {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ioError(err)
		}
	}
	return nil
}
