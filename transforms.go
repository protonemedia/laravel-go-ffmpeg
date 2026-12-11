package ffmpeg

import (
	"os"
	"path/filepath"
	"strings"
)

// filterList keeps geometry identical on general exports and the builders that own a
// sampling or mixing graph.
type filterList struct {
	entries []string
	invalid string
}

func (f *filterList) push(filter string) {
	if err := validateFilter(filter); err != nil && f.invalid == "" {
		f.invalid = err.Error()
	}
	f.entries = append(f.entries, filter)
}

func (f *filterList) geometry(edit func(*Output) *Output) {
	out := edit(NewOutput())
	if out.settings.invalid != "" {
		if f.invalid == "" {
			f.invalid = out.settings.invalid
		}
		return
	}
	for _, filter := range out.settings.video.filters {
		f.push(filter)
	}
}

func (f *filterList) checked() ([]string, error) {
	if f.invalid != "" {
		return nil, Invalid(f.invalid)
	}
	return f.entries, nil
}

// Geometry holds the geometry methods that every transform builder shares with
// [Output]. A builder embeds it, so its methods return the builder for chaining.
type Geometry[T any] struct {
	self    T
	filters *filterList
}

func newGeometry[T any](self T, filters *filterList) Geometry[T] {
	return Geometry[T]{self: self, filters: filters}
}

func (g Geometry[T]) apply(edit func(*Output) *Output) T {
	g.filters.geometry(edit)
	return g.self
}

// Width scales to this width in pixels and computes an even height that keeps the display
// aspect ratio. The width must be positive and even.
func (g Geometry[T]) Width(width int) T { return g.Resize(width, 0) }

// Height scales to this height in pixels and computes an even width that keeps the display
// aspect ratio. The height must be positive and even.
func (g Geometry[T]) Height(height int) T { return g.Resize(0, height) }

// Resize scales to the given size in pixels with square pixels. Zero for one side computes
// an even value that keeps the display aspect ratio; given sides must be positive and even.
func (g Geometry[T]) Resize(width, height int) T {
	return g.apply(func(o *Output) *Output { return o.Resize(width, height) })
}

// ScaleDown scales down to fit inside the positive even bounds without padding or enlarging.
func (g Geometry[T]) ScaleDown(width, height int) T {
	return g.apply(func(o *Output) *Output { return o.ScaleDown(width, height) })
}

// Contain fits the picture inside a width by height canvas, keeping its aspect ratio, and
// pads the centered result with the background color.
func (g Geometry[T]) Contain(width, height int, background string) T {
	return g.apply(func(o *Output) *Output { return o.Contain(width, height, background) })
}

// Cover fills a width by height canvas, keeping the aspect ratio, and crops the overflow
// around the center.
func (g Geometry[T]) Cover(width, height int) T {
	return g.apply(func(o *Output) *Output { return o.Cover(width, height) })
}

// Crop crops a width by height region at the x and y pixel offsets. A nil offset centers
// the region on that axis.
func (g Geometry[T]) Crop(width, height int, x, y *int) T {
	return g.apply(func(o *Output) *Output { return o.Crop(width, height, x, y) })
}

// Pad places the picture on a width by height canvas filled with color, at the x and y
// pixel offsets. A nil offset centers the picture on that axis.
func (g Geometry[T]) Pad(width, height int, x, y *int, color string) T {
	return g.apply(func(o *Output) *Output { return o.Pad(width, height, x, y, color) })
}

// Rotate rotates the picture clockwise by 90, 180 or 270 degrees; negative angles rotate
// counterclockwise. Any other angle fails when the builder runs.
func (g Geometry[T]) Rotate(degrees int) T {
	return g.apply(func(o *Output) *Output { return o.Rotate(degrees) })
}

// FrameRate converts to a constant frame rate, such as 30 or 30000/1001.
func (g Geometry[T]) FrameRate(rate string) T {
	return g.apply(func(o *Output) *Output { return o.FrameRate(rate) })
}

// Grayscale removes the color saturation (hue=s=0).
func (g Geometry[T]) Grayscale() T { return g.apply((*Output).Grayscale) }

// FlipHorizontally mirrors the picture left to right (hflip).
func (g Geometry[T]) FlipHorizontally() T { return g.apply((*Output).FlipHorizontally) }

// FlipVertically turns the picture upside down (vflip).
func (g Geometry[T]) FlipVertically() T { return g.apply((*Output).FlipVertically) }

// Deinterlace deinterlaces with bwdif. The mode is frame or field, parity is auto, tff or
// bff, and onlyInterlaced skips frames that aren't flagged as interlaced.
func (g Geometry[T]) Deinterlace(mode, parity string, onlyInterlaced bool) T {
	return g.apply(func(o *Output) *Output { return o.Deinterlace(mode, parity, onlyInterlaced) })
}

// TransformInspection lists the FFmpeg passes of a transform in execution order. Each
// argument is one argv token after the engine's common flags. Placeholders stand in for
// files and for values measured while the transform runs.
type TransformInspection struct {
	// Passes holds the FFmpeg passes in the order they run.
	Passes []TransformPass `json:"passes"`
}

// TransformPass is one FFmpeg invocation of a [TransformInspection].
type TransformPass struct {
	// Phase is the progress phase reported while this pass runs.
	Phase ProgressPhase `json:"phase"`
	// Args holds the FFmpeg arguments. Placeholders such as [input:0] and [output:0] stand
	// in for files, and URLs read [url] when credential redaction is on.
	Args []string `json:"args"`
}

func (p TransformPass) run(m *Media, duration float64, pass, total int) (*ProcessOutput, error) {
	return m.Engine.runPass(p.Args, p.Phase, duration, pass, total)
}

func describe(m *Media, passes []TransformPass) *TransformInspection {
	for i := range passes {
		passes[i].Args = m.Engine.RedactArgs(passes[i].Args)
	}
	return &TransformInspection{Passes: passes}
}

// files binds file arguments at construction, so user filters containing bracketed text
// are never rewritten when a plan runs. A nil workspace previews with placeholders.
type files struct{ work *Workspace }

func (f files) preview() bool { return f.work == nil }

func (f files) input(m *Media, index int) ([]string, error) {
	if f.preview() {
		return m.InspectInputArgs(index)
	}
	return m.InputArgs()
}

func (f files) artifact(name, placeholder string) string {
	if f.preview() {
		return placeholder
	}
	return filepath.Join(f.work.Path(), name)
}

func (f files) output(dest string) (string, error) {
	ext, err := mediaExtension(dest)
	if err != nil {
		return "", err
	}
	return f.artifact("output."+ext, "[output:0]"), nil
}

func stage(m *Media) (*Workspace, error) {
	if err := m.Engine.reportPhase(PhaseStaging); err != nil {
		return nil, err
	}
	return NewWorkspace(m.Engine)
}

func probeSource(m *Media) (*ProbeResult, error) {
	if err := m.Engine.reportPhase(PhaseProbing); err != nil {
		return nil, err
	}
	return m.Probe()
}

func sourceDuration(m *Media) (float64, error) {
	if _, ok := m.LocalPath(); !ok {
		return 0, nil
	}
	if err := m.Engine.reportPhase(PhaseProbing); err != nil {
		return 0, err
	}
	return m.Engine.inputDurations([]*Media{m})
}

// encoderArgs returns validated scalar encoder settings for a stream that may already have
// a filter graph.
func encoderArgs(t *Track, kind string, filtered bool) ([]string, error) {
	args, err := t.appendEncoderOptions(nil, kind)
	if err != nil {
		return nil, err
	}
	for i := 0; filtered && i+1 < len(args); i += 2 {
		if args[i] == "-c:"+kind && args[i+1] == "copy" {
			return nil, Invalid("Filtered streams must be encoded")
		}
	}
	return args, nil
}

func mediaExtension(path string) (string, error) {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" || !matches(`^[A-Za-z0-9]+$`, ext) {
		return "", Invalid("The output filename must have a media extension")
	}
	return strings.ToLower(ext), nil
}

func outputPath(work *Workspace, dest string) (string, error) {
	ext, err := mediaExtension(dest)
	if err != nil {
		return "", err
	}
	return filepath.Join(work.Path(), "output."+ext), nil
}

func validateOutput(path string) error {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return Invalid("FFmpeg did not produce the expected nonempty artifact")
	}
	return nil
}

func publish(m *Media, work *Workspace, staged, dest string) (*ExportResult, error) {
	if err := validateOutput(staged); err != nil {
		return nil, err
	}
	if err := m.Engine.reportPhase(PhasePublication); err != nil {
		return nil, err
	}
	if err := work.Publish(staged, dest); err != nil {
		return nil, err
	}
	return &ExportResult{Files: []string{dest}}, nil
}

func publishMedia(m *Media, work *Workspace, staged, dest string, video, audio bool) (*ExportResult, error) {
	if err := m.Engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	out, err := m.Engine.Open(staged).Probe()
	if err != nil {
		return nil, err
	}
	if out.HasVideo() != video || out.HasAudio() != audio {
		return nil, Invalid("The encoded artifact is missing or has unexpected media streams")
	}
	return publish(m, work, staged, dest)
}

// publishAll publishes staged files in order and reports the files already written when a
// later one fails.
func publishAll(m *Media, work *Workspace, staged, dests []string) (*ExportResult, error) {
	if err := m.Engine.reportPhase(PhasePublication); err != nil {
		return nil, err
	}
	var published []string
	for i := range staged {
		err := m.Engine.check()
		if err == nil {
			err = work.Publish(staged[i], dests[i])
		}
		if err != nil {
			if len(published) == 0 {
				return nil, err
			}
			return nil, &Error{Kind: ErrPublication, Published: published, Err: err}
		}
		published = append(published, dests[i])
	}
	return &ExportResult{Files: published}, nil
}

type clip struct {
	start    float64
	duration *float64
}

func (c clip) validate() error {
	if !validClip(c.start, c.duration) {
		return Invalid("A clip requires a nonnegative start and a positive finite duration")
	}
	return nil
}

func (c clip) outputArgs(args []string) ([]string, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	args = append(args, "-ss", formatFloat(c.start))
	if c.duration != nil {
		args = append(args, "-t", formatFloat(*c.duration))
	}
	return args, nil
}

func (c clip) filter(audio bool) (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	trim, pts := "trim", "setpts"
	if audio {
		trim, pts = "atrim", "asetpts"
	}
	duration := ""
	if c.duration != nil {
		duration = ":duration=" + formatFloat(*c.duration)
	}
	return trim + "=start=" + formatFloat(c.start) + duration + "," + pts + "=PTS-STARTPTS", nil
}

type processing struct {
	clip    *clip
	filters filterList
}

func (p *processing) chain(audio bool) ([]string, error) {
	var chain []string
	if p.clip != nil {
		f, err := p.clip.filter(audio)
		if err != nil {
			return nil, err
		}
		chain = append(chain, f)
	}
	filters, err := p.filters.checked()
	if err != nil {
		return nil, err
	}
	return append(chain, filters...), nil
}

func (p *processing) clippedDuration(duration float64) (float64, error) {
	if p.clip == nil {
		return duration, nil
	}
	if err := p.clip.validate(); err != nil {
		return 0, err
	}
	if p.clip.start >= duration {
		return 0, Invalid("Clip starts at or beyond the media duration")
	}
	if p.clip.duration != nil {
		return min(*p.clip.duration, duration-p.clip.start), nil
	}
	return duration - p.clip.start, nil
}

// estimate returns the expected duration of a pass, or zero when it is unknown.
func (p *processing) estimate(duration float64) float64 {
	if duration > 0 {
		d, err := p.clippedDuration(duration)
		if err != nil {
			return 0
		}
		return d
	}
	if p.clip != nil && p.clip.duration != nil {
		return *p.clip.duration
	}
	return 0
}
