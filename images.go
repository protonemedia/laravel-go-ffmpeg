package ffmpeg

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const squarePixels = "scale=w=-1:h=ih:reset_sar=1"

func imageCodec(dest string) (string, error) {
	ext, err := mediaExtension(dest)
	if err != nil {
		return "", err
	}
	switch ext {
	case "jpg", "jpeg":
		return "mjpeg", nil
	case "png":
		return "png", nil
	}
	return "", Invalid("Image output requires a .jpg, .jpeg or .png extension")
}

func imageArgs(codec string) []string {
	return []string{"-map_metadata", "-1", "-map_chapters", "-1", "-c:v", codec, "-threads", "1", "-f", "image2"}
}

func imageDimensions(m *Media, path, encoder string) (int, int, error) {
	probe, err := m.Engine.Open(path).Probe()
	if err != nil {
		return 0, 0, err
	}
	stream, ok := probe.Video()
	if !ok {
		return 0, 0, Invalid("The image has no video stream")
	}
	if codec, _ := stream.Codec(); codec != encoder {
		return 0, 0, Invalid("Encoded image has the wrong format")
	}
	w, okW := stream.Width()
	h, okH := stream.Height()
	if !okW || !okH {
		return 0, 0, Invalid("Encoded image has no dimensions")
	}
	return w, h, nil
}

// Frame extracts one frame of the first video stream as a JPEG or PNG image with square
// pixels. [Media.Frame] creates it.
type Frame struct {
	Geometry[*Frame]
	media   *Media
	at      float64
	quality int
	filters filterList
}

// Frame starts a [Frame] at seconds, which must be finite and nonnegative. RTSP sources
// accept only 0, which captures the current frame.
func (m *Media) Frame(at float64) *Frame {
	f := &Frame{media: m, at: at}
	f.Geometry = newGeometry(f, &f.filters)
	return f
}

// Quality sets the JPEG quality scale from 1 to 31. Lower numbers keep more detail. PNG is
// lossless and has no quality scale.
func (f *Frame) Quality(quality int) *Frame { f.quality = quality; return f }

// VideoFilter appends an FFmpeg video filter. Geometry methods add to the same chain in
// call order.
func (f *Frame) VideoFilter(expression string) *Frame { f.filters.push(expression); return f }

func (f *Frame) command(fs files, dest string) (TransformPass, error) {
	encoder, err := imageCodec(dest)
	if err != nil {
		return TransformPass{}, err
	}
	if !finite(f.at) || f.at < 0 {
		return TransformPass{}, Invalid("Frame time must be finite and nonnegative")
	}
	filters := []string{squarePixels}
	// Output seeking drops frames whose PTS precedes the requested time. Keep the final
	// frame available through its display interval on finite local inputs.
	if _, local := f.media.LocalPath(); f.at > 0 && local {
		filters = append(filters, "tpad=stop_mode=clone:stop=1")
	}
	extra, err := f.filters.checked()
	if err != nil {
		return TransformPass{}, err
	}
	filters = append(filters, extra...)
	if f.media.IsRTSP() && f.at != 0 {
		return TransformPass{}, Invalid("RTSP snapshots capture the current frame at time zero")
	}
	args, err := fs.input(f.media, 0)
	if err != nil {
		return TransformPass{}, err
	}
	args = append(args, "-map", "0:V:0", "-ss", formatFloat(f.at), "-vf", strings.Join(filters, ","),
		"-frames:v", "1", "-update", "1")
	if f.quality != 0 {
		if encoder != "mjpeg" {
			return TransformPass{}, Invalid("Frame quality is only supported for JPEG")
		}
		if f.quality < 1 || f.quality > 31 {
			return TransformPass{}, Invalid("JPEG frame quality must be between 1 and 31")
		}
		args = append(args, "-q:v", strconv.Itoa(f.quality))
	}
	args = append(args, imageArgs(encoder)...)
	out, err := fs.output(dest)
	if err != nil {
		return TransformPass{}, err
	}
	return TransformPass{PhaseEncoding, append(args, out)}, nil
}

// Inspect describes the FFmpeg pass for a JPEG without touching files or running processes.
func (f *Frame) Inspect() (*TransformInspection, error) { return f.InspectFor("frame.jpg") }

// InspectFor describes the FFmpeg pass for saving to dest. The extension of dest selects
// JPEG or PNG encoding.
func (f *Frame) InspectFor(dest string) (*TransformInspection, error) {
	pass, err := f.command(files{}, dest)
	if err != nil {
		return nil, err
	}
	return describe(f.media, []TransformPass{pass}), nil
}

func (f *Frame) render(work *Workspace, dest string) (string, error) {
	pass, err := f.command(files{work}, dest)
	if err != nil {
		return "", err
	}
	if _, local := f.media.LocalPath(); f.at > 0 && local {
		probe, err := probeSource(f.media)
		if err != nil {
			return "", err
		}
		if d, ok := probe.Duration(); ok && f.at >= d {
			return "", Invalid("Frame time must be earlier than the media duration")
		}
	}
	path, err := outputPath(work, dest)
	if err != nil {
		return "", err
	}
	if _, err := pass.run(f.media, 0, 1, 1); err != nil {
		return "", err
	}
	if err := f.media.Engine.reportPhase(PhaseValidation); err != nil {
		return "", err
	}
	encoder, _ := imageCodec(dest)
	if _, _, err := imageDimensions(f.media, path, encoder); err != nil {
		return "", err
	}
	return path, nil
}

// Get returns the frame as JPEG bytes without publishing a file. On a local source, it
// fails when the time is at or beyond the media duration.
func (f *Frame) Get() ([]byte, error) {
	work, err := stage(f.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	path, err := f.render(work, "frame.jpg")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	return data, ioError(err)
}

// Save extracts the frame and publishes it at destination, which needs a .jpg, .jpeg or
// .png extension.
func (f *Frame) Save(destination string) (*ExportResult, error) {
	work, err := stage(f.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	staged, err := f.render(work, destination)
	if err != nil {
		return nil, err
	}
	return publish(f.media, work, staged, destination)
}

// FrameSampling is a sampling interval in seconds, or an exact number of evenly spaced
// frames. Create one with [EverySeconds] or [FrameCount].
type FrameSampling struct {
	every float64
	count int
}

// EverySeconds samples one frame per interval of this many seconds, at least one microsecond.
func EverySeconds(seconds float64) FrameSampling { return FrameSampling{every: seconds} }

// FrameCount samples exactly this many frames spread evenly over the clipped duration, which
// needs a known positive media duration.
func FrameCount(count int) FrameSampling { return FrameSampling{count: max(count, -1), every: -1} }

func (s FrameSampling) isCount() bool { return s.every < 0 }

type numberPattern struct {
	dir, before, after string
	width              int
}

func parseNumberPattern(path string) (numberPattern, error) {
	name := filepath.Base(path)
	before, tail, ok := strings.Cut(name, "%")
	if !ok {
		return numberPattern{}, Invalid("A numbered image pattern requires %d or %01d to %09d")
	}
	spec, after, ok := strings.Cut(tail, "d")
	if !ok {
		return numberPattern{}, Invalid("Invalid image number placeholder")
	}
	width := 0
	switch {
	case spec == "":
	case len(spec) == 2 && spec[0] == '0' && spec[1] >= '1' && spec[1] <= '9':
		width = int(spec[1] - '0')
	default:
		return numberPattern{}, Invalid("Invalid image number placeholder")
	}
	if strings.Contains(after, "%") {
		return numberPattern{}, Invalid("A filename requires exactly one image number placeholder")
	}
	return numberPattern{filepath.Dir(path), before, after, width}, nil
}

func (p numberPattern) numbered(n int) string {
	return filepath.Join(p.dir, fmt.Sprintf("%s%0*d%s", p.before, p.width, n, p.after))
}

type board struct {
	columns, rows   int
	margin, padding int
	cues            string
	sheetURL        func(path string, number int) (string, error)
}

// Frames extracts a numbered image sequence from the first video stream at a fixed interval
// or as a fixed number of frames. [Media.Frames] creates it.
type Frames struct {
	Geometry[*Frames]
	media      *Media
	sampling   FrameSampling
	processing processing
	board      *board
	quality    int
}

// Frames starts a [Frames] sequence.
func (m *Media) Frames(sampling FrameSampling) *Frames {
	f := &Frames{media: m, sampling: sampling}
	f.Geometry = newGeometry(f, &f.processing.filters)
	return f
}

// Clip samples only duration seconds from start seconds; nil continues to the end.
func (f *Frames) Clip(start float64, duration *float64) *Frames {
	f.processing.clip = &clip{start, duration}
	return f
}

// VideoFilter appends an FFmpeg video filter that runs on each frame before sampling.
func (f *Frames) VideoFilter(expression string) *Frames {
	f.processing.filters.push(expression)
	return f
}

// Quality sets FFmpeg's -q:v encoder quality for the images. For JPEG, lower values mean
// higher quality.
func (f *Frames) Quality(quality int) *Frames { f.quality = quality; return f }

// Inspect describes the FFmpeg pass for frame-%d.jpg without touching files or running processes.
func (f *Frames) Inspect() (*TransformInspection, error) { return f.InspectFor("frame-%d.jpg") }

// InspectFor describes the FFmpeg pass for the numbered dest pattern. With [FrameCount] the
// duration appears as [duration].
func (f *Frames) InspectFor(dest string) (*TransformInspection, error) {
	cmd, err := f.command(files{}, dest, 0)
	if err != nil {
		return nil, err
	}
	return describe(f.media, []TransformPass{cmd.pass}), nil
}

// AnalyzeFor resolves count-based sampling or sheet counts from the clipped source
// duration, then describes the pass. No frames are generated.
func (f *Frames) AnalyzeFor(dest string) (*TransformInspection, error) {
	duration, err := f.requiredDuration()
	if err != nil {
		return nil, err
	}
	cmd, err := f.command(files{}, dest, duration)
	if err != nil {
		return nil, err
	}
	return describe(f.media, []TransformPass{cmd.pass}), nil
}

func (f *Frames) requiredDuration() (float64, error) {
	if f.board == nil && !f.sampling.isCount() {
		return 0, nil
	}
	probe, err := probeSource(f.media)
	if err != nil {
		return 0, err
	}
	d, ok := probe.Duration()
	if !ok || d <= 0 {
		return 0, Invalid("This operation requires a known positive media duration")
	}
	return f.processing.clippedDuration(d)
}

type sequenceCommand struct {
	pass     TransformPass
	expected int
	cues     *[3]uint64
}

func (f *Frames) command(fs files, dest string, duration float64) (sequenceCommand, error) {
	encoder, err := imageCodec(dest)
	if err != nil {
		return sequenceCommand{}, err
	}
	if _, err := parseNumberPattern(dest); err != nil {
		return sequenceCommand{}, err
	}
	extra, err := f.processing.filters.checked()
	if err != nil {
		return sequenceCommand{}, err
	}
	filters := append([]string{squarePixels}, extra...)
	start := 0.0
	if c := f.processing.clip; c != nil {
		if f.board != nil {
			filter, err := c.filter(false)
			if err != nil {
				return sequenceCommand{}, err
			}
			filters = append(filters, filter)
		} else {
			if err := c.validate(); err != nil {
				return sequenceCommand{}, err
			}
			start = c.start
		}
	}
	expected := 0
	var cues *[3]uint64
	var rate string
	switch {
	case !f.sampling.isCount() && finite(f.sampling.every) && f.sampling.every >= 0.000001:
		rate = "1/" + formatFloat(f.sampling.every)
	case f.sampling.isCount() && f.sampling.count > 0:
		d := "[duration]"
		if duration > 0 {
			d = formatFloat(duration)
		}
		expected = f.sampling.count
		rate = fmt.Sprintf("%d/%s", f.sampling.count, d)
	default:
		return sequenceCommand{}, Invalid("Frames need a positive count or an interval of at least one microsecond")
	}
	filters = append(filters, fmt.Sprintf("fps=fps=%s:start_time=%s:round=near:eof_action=pass", rate, formatFloat(start)))
	if expected > 0 {
		filters = append(filters, fmt.Sprintf("tpad=stop_mode=clone:stop=%d", expected))
	}
	if b := f.board; b != nil {
		ms := f.sampling.every * 1000
		if ms < 1 || ms > math.MaxUint64/1000 || math.Abs(ms-math.Round(ms)) > 0.000001 {
			return sequenceCommand{}, Invalid("Storyboard intervals must be a positive whole number of milliseconds")
		}
		cells := b.columns * b.rows
		if b.columns <= 0 || b.rows <= 0 || cells > math.MaxUint32 {
			return sequenceCommand{}, Invalid("The storyboard grid needs a positive representable number of cells")
		}
		if duration > 0 {
			if duration > math.MaxUint64/1e6 {
				return sequenceCommand{}, Invalid("Storyboard duration exceeds the supported range")
			}
			endMS := ceilDiv(uint64(math.Round(duration*1e6)), 1000)
			interval := uint64(math.Round(ms))
			thumbnails := ceilDiv(endMS, interval)
			expected = int(ceilDiv(thumbnails, uint64(cells)))
			cues = &[3]uint64{interval, endMS, thumbnails}
		}
		filters = append(filters, fmt.Sprintf("tile=layout=%dx%d:nb_frames=%d:margin=%d:padding=%d:color=black",
			b.columns, b.rows, cells, b.margin, b.padding))
		if b.cues != "" {
			if ext, err := mediaExtension(b.cues); err != nil || ext != "vtt" {
				if err != nil {
					return sequenceCommand{}, err
				}
				return sequenceCommand{}, Invalid("Storyboard cues require a .vtt extension")
			}
		}
	}
	args, err := fs.input(f.media, 0)
	if err != nil {
		return sequenceCommand{}, err
	}
	args = append(args, "-map", "0:V:0", "-vf", strings.Join(filters, ","), "-start_number", "1")
	if f.board == nil && f.processing.clip != nil {
		if args, err = f.processing.clip.outputArgs(args); err != nil {
			return sequenceCommand{}, err
		}
	}
	args = append(args, imageArgs(encoder)...)
	if expected > 0 {
		args = append(args, "-frames:v", strconv.Itoa(expected))
	} else if f.board != nil {
		args = append(args, "-frames:v", "[sheets]")
	}
	if f.quality != 0 {
		args = append(args, "-q:v", strconv.Itoa(f.quality))
	}
	ext, _ := mediaExtension(dest)
	args = append(args, fs.artifact("pictures/frame-%08d."+ext, "[output:0]"))
	return sequenceCommand{TransformPass{PhaseEncoding, args}, expected, cues}, nil
}

func ceilDiv(a, b uint64) uint64 { return (a + b - 1) / b }

// Save extracts the images and publishes them as numbered files following destination, a
// pattern such as frame-%05d.jpg with one %d or %01d to %09d placeholder. Numbers start at
// 1, and the result lists every published file. If publication stops partway, the
// ErrPublication error lists the files already written.
func (f *Frames) Save(destination string) (*ExportResult, error) {
	encoder, err := imageCodec(destination)
	if err != nil {
		return nil, err
	}
	pattern, err := parseNumberPattern(destination)
	if err != nil {
		return nil, err
	}
	ext, _ := mediaExtension(destination)
	work, err := stage(f.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	duration, err := f.requiredDuration()
	if err != nil {
		return nil, err
	}
	estimate := duration
	if estimate == 0 {
		d, err := sourceDuration(f.media)
		if err != nil {
			return nil, err
		}
		estimate = f.processing.estimate(d)
	}
	cmd, err := f.command(files{work}, destination, duration)
	if err != nil {
		return nil, err
	}
	pictures := filepath.Join(work.Path(), "pictures")
	if err := os.Mkdir(pictures, 0o700); err != nil {
		return nil, ioError(err)
	}
	if _, err := cmd.pass.run(f.media, estimate, 1, 1); err != nil {
		return nil, err
	}
	if err := f.media.Engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(pictures)
	if err != nil {
		return nil, ioError(err)
	}
	count := len(entries)
	if count == 0 || (cmd.expected > 0 && cmd.expected != count) {
		return nil, Invalid("FFmpeg returned an incomplete image sequence")
	}
	var staged, dests []string
	var size [2]int
	for i := 1; i <= count; i++ {
		path := filepath.Join(pictures, fmt.Sprintf("frame-%08d.%s", i, ext))
		w, h, err := imageDimensions(f.media, path, encoder)
		if err != nil {
			return nil, err
		}
		if f.board != nil && i > 1 && size != [2]int{w, h} {
			return nil, Invalid("Storyboard sheets have inconsistent dimensions")
		}
		size = [2]int{w, h}
		staged = append(staged, path)
		dests = append(dests, pattern.numbered(i))
	}
	if cmd.cues != nil && f.board != nil && f.board.cues != "" {
		cuePath := filepath.Join(work.Path(), "cues.vtt")
		if err := f.board.writeCues(f.board.cues, cuePath, dests, size, *cmd.cues); err != nil {
			return nil, err
		}
		staged = append(staged, cuePath)
		dests = append(dests, f.board.cues)
	}
	return publishAll(f.media, work, staged, dests)
}

// relativeURI returns the URL of to, relative to the directory of from.
func relativeURI(from, to string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", ioError(err)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(cwd, p)
	}
	source := strings.Split(strings.Trim(filepath.ToSlash(abs(filepath.Dir(from))), "/"), "/")
	target := strings.Split(strings.Trim(filepath.ToSlash(abs(to)), "/"), "/")
	i := 0
	for i < len(source) && i < len(target) && source[i] == target[i] {
		i++
	}
	parts := slices.Repeat([]string{".."}, len(source)-i)
	for _, segment := range target[i:] {
		var b strings.Builder
		for _, c := range []byte(segment) {
			if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') || strings.IndexByte("-_.~", c) >= 0 {
				b.WriteByte(c)
			} else {
				fmt.Fprintf(&b, "%%%02X", c)
			}
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, "/"), nil
}

func vttTimestamp(ms uint64) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
}

func (b *board) writeCues(dest, staged string, sheets []string, size [2]int, cue [3]uint64) error {
	interval, end, count := cue[0], cue[1], cue[2]
	tile := func(length, cells int) (uint64, error) {
		usable := length - 2*b.margin - (cells-1)*b.padding
		if usable <= 0 || usable%cells != 0 {
			return 0, Invalid("Invalid storyboard sheet dimensions")
		}
		return uint64(usable / cells), nil
	}
	w, err := tile(size[0], b.columns)
	if err != nil {
		return err
	}
	h, err := tile(size[1], b.rows)
	if err != nil {
		return err
	}
	file, err := os.Create(staged)
	if err != nil {
		return ioError(err)
	}
	defer file.Close()
	out := bufio.NewWriter(file)
	out.WriteString("WEBVTT\n\n")
	cells := uint64(b.columns * b.rows)
	cols, pad, margin := uint64(b.columns), uint64(b.padding), uint64(b.margin)
	for i, sheet := range sheets {
		var link string
		if b.sheetURL != nil {
			link, err = b.sheetURL(sheet, i+1)
		} else {
			link, err = relativeURI(dest, sheet)
		}
		if err != nil {
			return err
		}
		valid := link != ""
		for _, c := range []byte(link) {
			valid = valid && c > 32 && c != 127 && c != '#'
		}
		if !valid {
			return Invalid("Storyboard image URLs cannot contain whitespace or fragments")
		}
		first := uint64(i) * cells
		for index := first; index < min(first+cells, count); index++ {
			start := index * interval
			x := margin + index%cells%cols*(w+pad)
			y := margin + index%cells/cols*(h+pad)
			fmt.Fprintf(out, "%s --> %s\n%s#xywh=%d,%d,%d,%d\n\n", vttTimestamp(start), vttTimestamp(min(start+interval, end)), link, x, y, w, h)
		}
	}
	if err := out.Flush(); err != nil {
		return ioError(err)
	}
	return ioError(file.Close())
}

// Storyboard packs thumbnails sampled at a fixed interval into grid sheets with FFmpeg's
// tile filter and can write WebVTT cues that point at each thumbnail. [Media.Storyboard]
// creates it.
type Storyboard struct {
	Geometry[*Storyboard]
	frames *Frames
}

// Storyboard starts a [Storyboard] with one thumbnail every seconds, which must be a
// positive whole number of milliseconds, on 5 by 5 sheets without margin or padding.
func (m *Media) Storyboard(every float64) *Storyboard {
	f := m.Frames(EverySeconds(every))
	f.board = &board{columns: 5, rows: 5}
	s := &Storyboard{frames: f}
	s.Geometry = newGeometry(s, &f.processing.filters)
	return s
}

// Grid sets the number of thumbnail columns and rows on each sheet. It defaults to 5 by 5.
func (s *Storyboard) Grid(columns, rows int) *Storyboard {
	s.frames.board.columns, s.frames.board.rows = columns, rows
	return s
}

// Spacing sets the outer border and the gap between thumbnails in pixels, as the margin and
// padding options of FFmpeg's tile filter. Both default to 0.
func (s *Storyboard) Spacing(margin, padding int) *Storyboard {
	s.frames.board.margin, s.frames.board.padding = max(margin, 0), max(padding, 0)
	return s
}

// VTT writes WebVTT cues to dest, which needs a .vtt extension. Each cue covers one interval
// and points at its thumbnail with a #xywh= fragment; sheet URLs are relative to the cue
// file unless [Storyboard.SheetURL] builds them.
func (s *Storyboard) VTT(dest string) *Storyboard { s.frames.board.cues = dest; return s }

// SheetURL builds the sheet URL of the WebVTT cues from each sheet's destination path and
// its 1-based number. URLs must be nonempty and can't contain whitespace, control
// characters or #.
func (s *Storyboard) SheetURL(build func(path string, number int) (string, error)) *Storyboard {
	s.frames.board.sheetURL = build
	return s
}

// Clip covers only duration seconds from start seconds; nil continues to the end. Cue
// times start at zero at the clip start.
func (s *Storyboard) Clip(start float64, duration *float64) *Storyboard {
	s.frames.Clip(start, duration)
	return s
}

// Quality sets FFmpeg's -q:v encoder quality for the sheets.
func (s *Storyboard) Quality(quality int) *Storyboard { s.frames.Quality(quality); return s }

// VideoFilter appends an FFmpeg video filter that runs on each frame before sampling and tiling.
func (s *Storyboard) VideoFilter(expression string) *Storyboard {
	s.frames.VideoFilter(expression)
	return s
}

// Inspect describes the FFmpeg pass for sheet-%d.jpg without probing the source.
func (s *Storyboard) Inspect() (*TransformInspection, error) { return s.InspectFor("sheet-%d.jpg") }

// InspectFor describes the FFmpeg pass for the sheet pattern without probing the source.
// The sheet count appears as the [sheets] placeholder.
func (s *Storyboard) InspectFor(pattern string) (*TransformInspection, error) {
	return s.frames.InspectFor(pattern)
}

// AnalyzeFor probes the clipped source duration to resolve the sheet count, then describes
// the FFmpeg pass. No sheets or cues are written.
func (s *Storyboard) AnalyzeFor(pattern string) (*TransformInspection, error) {
	return s.frames.AnalyzeFor(pattern)
}

// Save renders the sheets as numbered images following pattern, such as sheet-%03d.jpg,
// writes the cues when [Storyboard.VTT] is set, and publishes the sheets before the cue
// file. It needs a known positive media duration.
func (s *Storyboard) Save(pattern string) (*ExportResult, error) { return s.frames.Save(pattern) }
