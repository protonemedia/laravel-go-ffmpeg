package ffmpeg

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// bundle stages a streaming export. Generated children go to a fresh media-* directory
// beside the target, so an old manifest stays playable throughout a replacement. Only the
// entry manifest uses the caller's stable name.
type bundle struct {
	workspace *Workspace
	target    string
	assets    string
	engine    *Engine
	kept      bool
}

func newBundle(m *Media, target, extension string) (*bundle, error) {
	if filepath.Ext(target) != "."+extension {
		return nil, Invalidf("Streaming output requires a .%s extension", extension)
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, ioError(err)
	}
	work, err := NewWorkspace(m.Engine)
	if err != nil {
		return nil, err
	}
	assets, err := os.MkdirTemp(parent, "media-")
	if err != nil {
		work.Close()
		return nil, ioError(err)
	}
	return &bundle{workspace: work, target: target, assets: assets, engine: m.Engine}, nil
}

func (b *bundle) stage() string     { return b.workspace.Path() }
func (b *bundle) namespace() string { return filepath.Base(b.assets) }

// close removes the workspace, and the assets directory unless publication succeeded.
func (b *bundle) close() {
	b.workspace.Close()
	if !b.kept {
		os.RemoveAll(b.assets)
	}
}

func (b *bundle) publish(entry string, children []string) (*ExportResult, error) {
	if err := b.engine.reportPhase(PhasePublication); err != nil {
		return nil, err
	}
	files := []string{b.target}
	base := filepath.Dir(entry)
	for _, local := range children {
		name, err := filepath.Rel(base, local)
		if err != nil || !within(local, base) {
			return nil, Invalid("Unowned streaming artifact")
		}
		target := filepath.Join(b.assets, name)
		if err := b.workspace.Publish(local, target); err != nil {
			return nil, err
		}
		files = append(files, target)
	}
	if err := b.workspace.Publish(entry, b.target); err != nil {
		return nil, err
	}
	b.kept = true
	return &ExportResult{Files: files}, nil
}

func validateSegment(seconds float64) error {
	if !(seconds >= 0.1 && seconds <= 3600) {
		return Invalid("Segment duration must be between 0.1 and 3600 seconds")
	}
	return nil
}

func keyframes(args []string, key string, seconds float64) []string {
	return append(args, key, "expr:gte(t,n_forced*"+formatFloat(seconds)+")")
}

// streamingDuration estimates the encoded duration for progress, or returns zero.
func streamingDuration(m *Media, others []*Media, clip *[2]float64) (float64, error) {
	d, err := m.Engine.inputDurations(append([]*Media{m}, others...))
	if err != nil || d <= 0 {
		return 0, err
	}
	if clip != nil {
		d = min(max(d-clip[0], 0), clip[1])
	}
	return d, nil
}

// filesIn lists the nonempty regular files below directory, sorted.
func filesIn(directory string) ([]string, error) {
	var result []string
	err := filepath.WalkDir(directory, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return ioError(err)
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return ioError(err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return Invalid("Invalid or empty streaming artifact")
		}
		result = append(result, p)
		return nil
	})
	slices.Sort(result)
	return result, err
}

// encoderTrack merges explicit per-track settings with a rendition's default encoder and
// target bitrate. A nil codec leaves the track out.
func encoderTrack(codec *string, bitrate int, settings *Track, kind string, clip bool) (*Track, error) {
	if codec == nil {
		return nil, nil
	}
	t := settings.clone()
	if _, ok := t.params["c"]; !ok {
		t.params["c"] = *codec
	}
	_, crf := t.params["crf"]
	if _, b := t.params["b"]; t.params["c"] != "copy" && !crf && !b {
		t.params["b"] = strconv.Itoa(bitrate)
	}
	if err := t.validate(kind, clip); err != nil {
		return nil, err
	}
	return &t, nil
}
