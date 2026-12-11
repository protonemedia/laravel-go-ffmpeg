package ffmpeg

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func boolDigit(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func enabled(values []bool) bool { return len(values) == 0 || values[0] }

// Gif encodes the first video stream as an animated GIF with a generated palette and no
// audio. [Media.Gif] creates it.
type Gif struct {
	Geometry[*Gif]
	media      *Media
	width      int
	fps        float64
	loopCount  int
	processing processing
}

// Gif starts a [Gif] that scales the video to width pixels with an even height and samples
// it at frameRate frames per second. The GIF loops forever unless [Gif.Loops] changes it.
func (m *Media) Gif(width int, frameRate float64) *Gif {
	g := &Gif{media: m, width: width, fps: frameRate}
	g.Geometry = newGeometry(g, &g.processing.filters)
	return g
}

// Loops sets -1 to play once, 0 to loop forever, or a positive repetition count.
func (g *Gif) Loops(count int) *Gif { g.loopCount = count; return g }

// Clip encodes only duration seconds from start seconds; nil continues to the end. On a
// local source, saving fails when start is at or beyond the media duration.
func (g *Gif) Clip(start float64, duration *float64) *Gif {
	g.processing.clip = &clip{start, duration}
	return g
}

// VideoFilter appends an FFmpeg video filter that runs after the clip, the width scaling and
// the frame rate conversion. Geometry methods add to the same chain in call order.
func (g *Gif) VideoFilter(expression string) *Gif { g.processing.filters.push(expression); return g }

// Inspect describes the frame spool, palette and GIF encoding passes without accessing
// files or running processes.
func (g *Gif) Inspect() (*TransformInspection, error) { return g.InspectFor("inspection.gif") }

// InspectFor is [Gif.Inspect]. The destination is unused because the output is always a GIF.
func (g *Gif) InspectFor(string) (*TransformInspection, error) {
	passes, err := g.commands(files{})
	if err != nil {
		return nil, err
	}
	return describe(g.media, passes), nil
}

func (g *Gif) commands(fs files) ([]TransformPass, error) {
	if g.width < 1 || g.width > 65535 || !finite(g.fps) || g.fps <= 0 || g.loopCount < -1 || g.loopCount > 65535 {
		return nil, Invalid("Invalid GIF width, frame rate or loop count")
	}
	chain := []string{"setpts=PTS-STARTPTS"}
	if c := g.processing.clip; c != nil {
		filter, err := c.filter(false)
		if err != nil {
			return nil, err
		}
		chain = append(chain, filter)
	}
	chain = append(chain, fmt.Sprintf("scale=w=%d:h=-2:reset_sar=1", g.width), "fps="+formatFloat(g.fps))
	extra, err := g.processing.filters.checked()
	if err != nil {
		return nil, err
	}
	chain = append(chain, extra...)
	spool := fs.artifact("frames.nut", "[gif-frames]")
	palette := fs.artifact("palette.png", "[palette]")
	staged := fs.artifact("output.gif", "[output:0]")
	args, err := fs.input(g.media, 0)
	if err != nil {
		return nil, err
	}
	args = append(args, "-map", "0:V:0", "-vf", strings.Join(chain, ","), "-c:v", "ffv1", "-level", "3",
		"-pix_fmt", "bgr0", "-fps_mode:v", "passthrough", "-threads", "1", "-f", "nut", spool)
	generate := []string{"-i", spool, "-vf", "palettegen", "-frames:v", "1", "-threads", "1", "-update", "1", palette}
	encode := []string{"-i", spool, "-i", palette, "-filter_complex", "[0:v:0][1:v:0]paletteuse[out]",
		"-map", "[out]", "-f", "gif", "-loop", strconv.Itoa(g.loopCount), staged}
	return []TransformPass{{PhaseAnalysis, args}, {PhaseAnalysis, generate}, {PhaseEncoding, encode}}, nil
}

// Save encodes the GIF and publishes it at destination after checking that it contains
// video and no audio.
func (g *Gif) Save(destination string) (*ExportResult, error) {
	work, err := stage(g.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	passes, err := g.commands(files{work})
	if err != nil {
		return nil, err
	}
	var duration float64
	if _, local := g.media.LocalPath(); g.processing.clip != nil && local {
		probe, err := probeSource(g.media)
		if err != nil {
			return nil, err
		}
		if d, ok := probe.Duration(); ok {
			if duration, err = g.processing.clippedDuration(d); err != nil {
				return nil, err
			}
		}
	} else if len(g.processing.filters.entries) == 0 {
		d, err := sourceDuration(g.media)
		if err != nil {
			return nil, err
		}
		duration = g.processing.estimate(d)
	}
	if err := runPasses(g.media, passes, func(i int, _ TransformPass) float64 {
		if i == 1 {
			return 0
		}
		return duration
	}); err != nil {
		return nil, err
	}
	return publishMedia(g.media, work, filepath.Join(work.Path(), "output.gif"), destination, true, false)
}

// runPasses runs passes in order and checks that every pass but the last left its
// artifact, the last argument, behind.
func runPasses(m *Media, passes []TransformPass, duration func(int, TransformPass) float64) error {
	for i, pass := range passes {
		if _, err := pass.run(m, duration(i, pass), i+1, len(passes)); err != nil {
			return err
		}
		if i+1 < len(passes) {
			if err := validateOutput(pass.Args[len(pass.Args)-1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Still turns a single PNG or JPEG image into a video of a fixed duration with no audio.
// [Media.Still] creates it.
type Still struct {
	Geometry[*Still]
	media    *Media
	duration float64
	fps      int
	encoder  Track
	filters  filterList
}

// Still starts a [Still] video of duration seconds at frameRate frames per second, from 1
// to 240, encoded with libx264 by default.
func (m *Media) Still(duration float64, frameRate int) *Still {
	s := &Still{media: m, duration: duration, fps: frameRate}
	s.encoder.Codec("libx264")
	s.Geometry = newGeometry(s, &s.filters)
	return s
}

// VideoCodec sets the video encoder; stream copy is rejected. Defaults to libx264, which
// also selects the yuv420p pixel format unless the settings choose another.
func (s *Still) VideoCodec(codec string) *Still { s.encoder.Codec(codec); return s }

// VideoSettings replaces the video encoder settings, including the default libx264 codec.
func (s *Still) VideoSettings(settings *Track) *Still { s.encoder = settings.clone(); return s }

// VideoFilter appends an FFmpeg video filter. Geometry methods add to the same chain in
// call order.
func (s *Still) VideoFilter(expression string) *Still { s.filters.push(expression); return s }

// Inspect describes the encoding pass for an MP4 without running FFmpeg.
func (s *Still) Inspect() (*TransformInspection, error) { return s.InspectFor("inspection.mp4") }

// InspectFor describes the encoding pass for dest without running FFmpeg. It fails unless
// the source is a local or downloaded file without input options.
func (s *Still) InspectFor(dest string) (*TransformInspection, error) {
	pass, err := s.command(files{}, dest)
	if err != nil {
		return nil, err
	}
	return describe(s.media, []TransformPass{pass}), nil
}

func (s *Still) command(fs files, dest string) (TransformPass, error) {
	if !finite(s.duration) || s.duration <= 0 || s.fps < 1 || s.fps > 240 {
		return TransformPass{}, Invalid("A still needs positive finite seconds and 1 to 240 fps")
	}
	filters, err := s.filters.checked()
	if err != nil {
		return TransformPass{}, err
	}
	if _, local := s.media.LocalPath(); !local {
		return TransformPass{}, Invalid("Still video requires a local or downloaded image")
	}
	if s.media.HasInputOptions() {
		return TransformPass{}, Invalid("Still video requires a single image without input options")
	}
	input, err := fs.input(s.media, 0)
	if err != nil {
		return TransformPass{}, err
	}
	args := append([]string{"-loop", "1", "-framerate", strconv.Itoa(s.fps)}, input...)
	args = append(args, "-map", "0:V:0", "-t", formatFloat(s.duration))
	encoder, err := encoderArgs(&s.encoder, "v", true)
	if err != nil {
		return TransformPass{}, err
	}
	args = append(args, encoder...)
	if len(filters) > 0 {
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	out, err := fs.output(dest)
	if err != nil {
		return TransformPass{}, err
	}
	return TransformPass{PhaseEncoding, append(args, out)}, nil
}

// Save encodes the video and publishes it at destination. It fails unless the source is a
// local or downloaded PNG or JPEG image with a single stream.
func (s *Still) Save(destination string) (*ExportResult, error) {
	work, err := stage(s.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	pass, err := s.command(files{work}, destination)
	if err != nil {
		return nil, err
	}
	image, err := probeSource(s.media)
	if err != nil {
		return nil, err
	}
	stream, _ := image.Video()
	codec, _ := stream.Codec()
	format, _ := image.Get("format.format_name")
	name, _ := format.(string)
	if len(image.Streams()) != 1 || (codec != "png" && codec != "mjpeg") || !listed("image2 png_pipe jpeg_pipe", name) {
		return nil, Invalid("Still video requires a PNG or JPEG image")
	}
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	if _, err := pass.run(s.media, s.duration, 1, 1); err != nil {
		return nil, err
	}
	return publishMedia(s.media, work, staged, destination, true, false)
}

func compositionAudioOnly(dest string) (bool, error) {
	ext, err := mediaExtension(dest)
	if err != nil {
		return false, err
	}
	return listed("mp3 aac m4a m4b caf oga wav flac ogg opus mka aiff aif ac3 eac3", ext), nil
}

func fieldNumber(value any, ok bool) (float64, bool) {
	if !ok {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return v, finite(v)
	case string:
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil && finite(f)
	}
	return 0, false
}

func streamOrigin(s Stream) (float64, bool) { return fieldNumber(s.Get("start_time")) }

func checkOrigin(p *ProbeResult, allowAudioOrigin bool) error {
	if !allowAudioOrigin || p.HasVideo() {
		if v, ok := fieldNumber(p.Get("format.start_time")); !ok || math.Abs(v) > 1e-6 {
			return Invalid("A zero presentation origin is required")
		}
	}
	for _, s := range p.VideoStreams() {
		if v, ok := streamOrigin(s); !ok || math.Abs(v) > 1e-6 {
			return Invalid("Every video stream requires a zero timestamp origin")
		}
	}
	return nil
}

func nonnegativeOrigin(s Stream) bool {
	v, ok := streamOrigin(s)
	return ok && v >= 0
}

func protectCompositionInput(fs files, m *Media, dest string) error {
	input, ok := m.LocalPath()
	if !ok {
		return nil
	}
	same := input == dest
	if !same && !fs.preview() {
		if _, err := os.Stat(dest); err == nil {
			a, errA := filepath.EvalSymlinks(input)
			b, errB := filepath.EvalSymlinks(dest)
			if errA != nil {
				return ioError(errA)
			}
			if errB != nil {
				return ioError(errB)
			}
			same = a == b
		}
	}
	if same {
		return Invalid("Composition outputs cannot overwrite their inputs")
	}
	return nil
}

type encoders struct {
	video, audio Track
	twoPass      bool
}

func (e *encoders) passes(fs files, args []string, dest string, video, audio bool) ([]TransformPass, error) {
	var passes []TransformPass
	if video {
		videoArgs, err := encoderArgs(&e.video, "v", true)
		if err != nil {
			return nil, err
		}
		if e.twoPass && !slices.Contains(videoArgs, "-b:v") {
			return nil, Invalid("Two-pass encoding requires a video bitrate")
		}
		if e.twoPass && !slices.Contains(videoArgs, "-c:v") {
			args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p")
		}
		args = append(args, videoArgs...)
	}
	if audio {
		audioArgs, err := encoderArgs(&e.audio, "a", true)
		if err != nil {
			return nil, err
		}
		args = append(args, audioArgs...)
	}
	if e.twoPass {
		if !video {
			return nil, Invalid("Two-pass encoding requires selected video and a video bitrate")
		}
		args = append(args, "-passlogfile", fs.artifact("pass", "[passlog]"))
		first := append(append([]string{}, args...), "-pass", "1", "-f", "null", "-")
		passes = append(passes, TransformPass{PhaseEncoding, first})
		args = append(args, "-pass", "2")
	}
	out, err := fs.output(dest)
	if err != nil {
		return nil, err
	}
	return append(passes, TransformPass{PhaseEncoding, append(args, out)}), nil
}

type selectedTrack struct {
	audio bool
	index int
}

// Speed changes playback speed, retiming video with setpts and audio with atempo so the
// pitch is kept. [Media.Speed] creates it.
type Speed struct {
	Geometry[*Speed]
	media        *Media
	factor       float64
	selection    []selectedTrack
	omitVideo    bool
	omitAudio    bool
	codecs       encoders
	videoFilters filterList
	audioFilters []string
}

// Speed starts a [Speed] change by a finite positive factor: 2 plays twice as fast and 0.5
// at half speed. By default it selects the first video and first audio track when present.
func (m *Media) Speed(factor float64) *Speed {
	s := &Speed{media: m, factor: factor}
	s.Geometry = newGeometry(s, &s.videoFilters)
	return s
}

// MapVideo selects a motion video by ordinal. Explicit maps preserve call order.
func (s *Speed) MapVideo(track int) *Speed {
	s.selection = append(s.selection, selectedTrack{false, track})
	return s
}

// MapAudio selects an audio track by ordinal. This replaces the automatic first-track
// selection.
func (s *Speed) MapAudio(track int) *Speed {
	s.selection = append(s.selection, selectedTrack{true, track})
	return s
}

// WithoutVideo leaves video out of the automatic stream selection. Explicit maps can't be
// combined with this method.
func (s *Speed) WithoutVideo() *Speed { s.omitVideo = true; return s }

// WithoutAudio leaves audio out of the automatic stream selection. Explicit maps can't be
// combined with this method.
func (s *Speed) WithoutAudio() *Speed { s.omitAudio = true; return s }

// AudioFilter appends an FFmpeg audio filter that runs before the audio is retimed.
func (s *Speed) AudioFilter(expression string) *Speed {
	s.audioFilters = append(s.audioFilters, expression)
	return s
}

// VideoFilter appends an FFmpeg video filter that runs before the video is retimed.
// Geometry methods add to the same chain in call order.
func (s *Speed) VideoFilter(expression string) *Speed { s.videoFilters.push(expression); return s }

// VideoCodec sets the video encoder, such as libx264. Stream copy is rejected.
func (s *Speed) VideoCodec(codec string) *Speed { s.codecs.video.Codec(codec); return s }

// AudioCodec sets the audio encoder, such as aac. Stream copy is rejected.
func (s *Speed) AudioCodec(codec string) *Speed { s.codecs.audio.Codec(codec); return s }

// VideoSettings replaces the video encoder settings. Called after [Speed.TwoPass], it also
// replaces the two-pass bitrate.
func (s *Speed) VideoSettings(settings *Track) *Speed { s.codecs.video = settings.clone(); return s }

// AudioSettings replaces the audio encoder settings.
func (s *Speed) AudioSettings(settings *Track) *Speed { s.codecs.audio = settings.clone(); return s }

// TwoPass encodes video in two passes at the given bitrate, such as 2M. It uses libx264 with
// yuv420p unless a video codec is set, and fails when the output has no video.
func (s *Speed) TwoPass(bitrate string) *Speed {
	s.codecs.twoPass = true
	s.codecs.video.Bitrate(bitrate)
	return s
}

func (s *Speed) validateSettings() error {
	if !finite(s.factor) || s.factor <= 0 {
		return Invalid("Speed factor must be finite and positive")
	}
	if _, err := s.videoFilters.checked(); err != nil {
		return err
	}
	for _, f := range s.audioFilters {
		if err := validateFilter(f); err != nil {
			return err
		}
	}
	if s.media.HasInputOptions() {
		return Invalid("Speed requires a source without input options")
	}
	return nil
}

// Inspect describes the passes for an MP4 without probing the source.
func (s *Speed) Inspect() (*TransformInspection, error) { return s.InspectFor("inspection.mp4") }

// InspectFor describes the passes for dest. Automatic maps describe the candidate streams;
// use [Speed.AnalyzeFor] to resolve availability.
func (s *Speed) InspectFor(dest string) (*TransformInspection, error) { return s.inspect(dest, false) }

// AnalyzeFor probes the source and resolves automatic maps while keeping output paths symbolic.
func (s *Speed) AnalyzeFor(dest string) (*TransformInspection, error) { return s.inspect(dest, true) }

func (s *Speed) inspect(dest string, analyze bool) (*TransformInspection, error) {
	if err := s.validateSettings(); err != nil {
		return nil, err
	}
	var p *ProbeResult
	if analyze {
		var err error
		if p, err = probeSource(s.media); err != nil {
			return nil, err
		}
	}
	passes, _, _, err := s.commands(files{}, dest, p)
	if err != nil {
		return nil, err
	}
	return describe(s.media, passes), nil
}

func (s *Speed) commands(fs files, dest string, p *ProbeResult) ([]TransformPass, bool, bool, error) {
	fail := func(err error) ([]TransformPass, bool, bool, error) { return nil, false, false, err }
	if p != nil {
		if err := checkOrigin(p, true); err != nil {
			return fail(err)
		}
		for _, stream := range p.AudioStreams() {
			if !nonnegativeOrigin(stream) {
				return fail(Invalid("Speed requires a known nonnegative origin on every audio stream"))
			}
		}
	}
	args, err := fs.input(s.media, 0)
	if err != nil {
		return fail(err)
	}
	selected := s.selection
	if len(selected) == 0 {
		audioOnly, err := compositionAudioOnly(dest)
		if err != nil {
			return fail(err)
		}
		if (p == nil || p.HasVideo()) && !s.omitVideo && !audioOnly {
			selected = append(selected, selectedTrack{false, 0})
		}
		if (p == nil || p.HasAudio()) && !s.omitAudio {
			selected = append(selected, selectedTrack{true, 0})
		}
	} else if s.omitVideo || s.omitAudio {
		return fail(Invalid("Use explicit maps alone to omit streams"))
	}
	video, audio := false, false
	for _, track := range selected {
		var spec string
		switch {
		case !track.audio && track.index >= 0 && (p == nil || track.index < len(p.VideoStreams())):
			video, spec = true, fmt.Sprintf("0:V:%d", track.index)
		case track.audio && track.index >= 0 && (p == nil || track.index < len(p.AudioStreams())):
			audio, spec = true, fmt.Sprintf("0:a:%d", track.index)
		default:
			return fail(Invalid("A retimed source track does not exist"))
		}
		if len(s.selection) == 0 && p == nil {
			spec += "?"
		}
		args = append(args, "-map", spec)
	}
	if !audio && !video {
		return fail(Invalid("Speed requires at least one selected stream"))
	}
	factor := formatFloat(s.factor)
	if video {
		filters := append(append([]string{}, s.videoFilters.entries...), "settb=AVTB,setpts=PTS/"+factor)
		args = append(args, "-vf", strings.Join(filters, ","), "-enc_time_base:v", "filter", "-fps_mode:v", "passthrough")
	}
	if audio {
		filters := append(append([]string{}, s.audioFilters...), "asetpts=PTS-STARTPTS+STARTPTS/"+factor)
		rem := s.factor
		for ; rem > 2; rem /= 2 {
			filters = append(filters, "atempo=2")
		}
		for ; rem < 0.5; rem *= 2 {
			filters = append(filters, "atempo=0.5")
		}
		filters = append(filters, "atempo="+formatFloat(rem))
		args = append(args, "-af", strings.Join(filters, ","))
	}
	args = append(args, "-map_chapters", "-1")
	passes, err := s.codecs.passes(fs, args, dest, video, audio)
	if err != nil {
		return fail(err)
	}
	return passes, video, audio, nil
}

// Save probes the source, retimes the selected streams and publishes the result at
// destination after checking that it contains exactly the selected kinds of stream.
func (s *Speed) Save(destination string) (*ExportResult, error) {
	work, err := stage(s.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	if err := s.validateSettings(); err != nil {
		return nil, err
	}
	p, err := probeSource(s.media)
	if err != nil {
		return nil, err
	}
	passes, video, audio, err := s.commands(files{work}, destination, p)
	if err != nil {
		return nil, err
	}
	streams := 0
	if video {
		streams++
	}
	if audio {
		streams++
	}
	simple := len(s.selection) == 0 && !s.omitVideo && !s.omitAudio && len(s.videoFilters.entries) == 0 &&
		len(s.audioFilters) == 0 && len(p.Streams()) == streams
	var duration float64
	if d, ok := p.Duration(); ok && simple {
		duration = d / s.factor
	}
	for i, pass := range passes {
		if _, err := pass.run(s.media, duration, i+1, len(passes)); err != nil {
			return nil, err
		}
	}
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	return publishMedia(s.media, work, staged, destination, video, audio)
}

// AudioMix mixes the first audio stream of a second input into the primary media as 48 kHz
// stereo. The primary source sets the output duration. [Media.MixAudio] and
// [Media.BackgroundMusic] create it.
type AudioMix struct {
	Geometry[*AudioMix]
	media        *Media
	added        *Media
	volume       float64
	original     float64
	normalize    bool
	offset       float64
	loopAudio    bool
	omitVideo    bool
	audioEncoder Track
	videoEncoder Track
	videoFilters filterList
	filters      filterList
}

type mixSources struct {
	duration, addedDuration float64
	video, audio            bool
}

// MixAudio starts an [AudioMix] that plays the added track once from the start, with a gain
// of 1 on both tracks and no normalization.
func (m *Media) MixAudio(added *Media) *AudioMix {
	a := &AudioMix{media: m, added: added, volume: 1, original: 1}
	a.Geometry = newGeometry(a, &a.videoFilters)
	return a
}

// BackgroundMusic starts an [AudioMix] that repeats music at a gain of 0.2 under the
// original audio until the primary source ends.
func (m *Media) BackgroundMusic(music *Media) *AudioMix {
	return m.MixAudio(music).AddedVolume(0.2).Repeat()
}

// AddedVolume sets the gain applied to the added track before mixing.
func (a *AudioMix) AddedVolume(volume float64) *AudioMix { a.volume = volume; return a }

// Volume applies a gain to the mixed result, in filter registration order.
func (a *AudioMix) Volume(volume float64) *AudioMix {
	if (!finite(volume) || volume < 0) && a.filters.invalid == "" {
		a.filters.invalid = "Volume must be nonnegative and finite"
	}
	return a.AudioFilter("volume=" + formatFloat(volume))
}

// OriginalVolume sets the nonnegative amplitude multiplier applied to the primary audio
// before mixing. Defaults to 1.
func (a *AudioMix) OriginalVolume(volume float64) *AudioMix { a.original = volume; return a }

// Normalize sets the normalize option of FFmpeg's amix filter, which halves each
// contribution while the primary audio is present. Off by default, so the signals are added
// and may clip.
func (a *AudioMix) Normalize(enable ...bool) *AudioMix { a.normalize = enabled(enable); return a }

// At delays the added track by offset seconds, rounded to the nearest 48 kHz sample. A
// repeated track is delayed only once, and a delay beyond the primary duration adds no
// sound. Defaults to 0.
func (a *AudioMix) At(offset float64) *AudioMix { a.offset = offset; return a }

// Repeat repeats the added track until the primary source ends instead of following it
// with silence. Off for [Media.MixAudio] and on for [Media.BackgroundMusic]; a repeated
// track must be a local or downloaded file.
func (a *AudioMix) Repeat(enable ...bool) *AudioMix { a.loopAudio = enabled(enable); return a }

// WithoutVideo leaves the primary video out of the output, producing audio only.
func (a *AudioMix) WithoutVideo() *AudioMix { a.omitVideo = true; return a }

// AudioCodec sets the audio encoder, such as aac. Stream copy is rejected because the mix is
// always encoded.
func (a *AudioMix) AudioCodec(codec string) *AudioMix { a.audioEncoder.Codec(codec); return a }

// VideoCodec sets the video encoder. copy keeps the primary video unchanged as long as no
// video filter or geometry method is used.
func (a *AudioMix) VideoCodec(codec string) *AudioMix { a.videoEncoder.Codec(codec); return a }

// VideoSettings replaces the video encoder settings.
func (a *AudioMix) VideoSettings(settings *Track) *AudioMix {
	a.videoEncoder = settings.clone()
	return a
}

// AudioSettings replaces the audio encoder settings.
func (a *AudioMix) AudioSettings(settings *Track) *AudioMix {
	a.audioEncoder = settings.clone()
	return a
}

// VideoFilter appends an FFmpeg video filter for the primary video. Geometry methods add to
// the same chain in call order, and any video filter requires video encoding.
func (a *AudioMix) VideoFilter(expression string) *AudioMix {
	a.videoFilters.push(expression)
	return a
}

// AudioFilter appends an FFmpeg audio filter, such as a fade, that processes the mixed signal.
func (a *AudioMix) AudioFilter(expression string) *AudioMix { a.filters.push(expression); return a }

func (a *AudioMix) validateSettings(fs files, dest string) error {
	if err := protectCompositionInput(fs, a.media, dest); err != nil {
		return err
	}
	if err := protectCompositionInput(fs, a.added, dest); err != nil {
		return err
	}
	for _, v := range []float64{a.offset, a.volume, a.original} {
		if !finite(v) || v < 0 {
			return Invalid("Audio mixing requires finite nonnegative offsets and gains and an audio encoder")
		}
	}
	if _, err := a.filters.checked(); err != nil {
		return err
	}
	if _, err := a.videoFilters.checked(); err != nil {
		return err
	}
	if _, local := a.added.LocalPath(); a.loopAudio && !local {
		return Invalid("Looped audio must be local or downloaded first")
	}
	return nil
}

// Inspect describes the passes for an MP4 without probing the sources.
func (a *AudioMix) Inspect() (*TransformInspection, error) { return a.InspectFor("inspection.mp4") }

// InspectFor describes the passes for dest. The proposed graph includes primary audio;
// [AudioMix.AnalyzeFor] resolves absent tracks and clamps the delay.
func (a *AudioMix) InspectFor(dest string) (*TransformInspection, error) {
	return a.inspect(dest, false)
}

// AnalyzeFor probes both sources to resolve the durations, the absent primary tracks and
// the clamped delay, then describes the passes while keeping file paths symbolic.
func (a *AudioMix) AnalyzeFor(dest string) (*TransformInspection, error) {
	return a.inspect(dest, true)
}

func (a *AudioMix) inspect(dest string, analyze bool) (*TransformInspection, error) {
	if err := a.validateSettings(files{}, dest); err != nil {
		return nil, err
	}
	var sources *mixSources
	if analyze {
		var err error
		if sources, err = a.sources(); err != nil {
			return nil, err
		}
	}
	passes, _, err := a.commands(files{}, dest, sources)
	if err != nil {
		return nil, err
	}
	return describe(a.media, passes), nil
}

func (a *AudioMix) commands(fs files, dest string, sources *mixSources) ([]TransformPass, bool, error) {
	var passes []TransformPass
	duration, addedDuration := "[source-duration]", "[added-duration]"
	if sources != nil {
		duration, addedDuration = formatFloat(sources.duration), formatFloat(sources.addedDuration)
	}
	args, err := fs.input(a.media, 0)
	if err != nil {
		return nil, false, err
	}
	addedArgs, err := fs.input(a.added, 1)
	if err != nil {
		return nil, false, err
	}
	if a.loopAudio {
		prepared := fs.artifact("loop.wav", "[loop-audio]")
		addedArgs = append(addedArgs, "-map", "0:a:0", "-af", "atrim=duration="+addedDuration+",asetpts=PTS-STARTPTS",
			"-c:a", "pcm_f64le", "-f", "wav", "-rf64", "auto", prepared)
		passes = append(passes, TransformPass{PhaseAnalysis, addedArgs})
		args = append(args, "-stream_loop", "-1", "-i", prepared)
	} else {
		args = append(args, addedArgs...)
	}
	const format = "aresample=48000:async=1:first_pts=0,aformat=sample_rates=48000:channel_layouts=stereo"
	offset := a.offset
	if sources != nil {
		offset = min(offset, sources.duration)
	}
	delay := uint64(math.Round(offset * 48000))
	graph := fmt.Sprintf("[1:a:0]asetpts=PTS-STARTPTS,%s,volume=%s,adelay=%dS:all=1,apad[added]", format, formatFloat(a.volume), delay)
	if sources == nil || sources.audio {
		graph += fmt.Sprintf(";[0:a:0]%s,volume=%s,apad[primary];[primary][added]amix=inputs=2:duration=first:dropout_transition=0:normalize=%s[mix]",
			format, formatFloat(a.original), boolDigit(a.normalize))
	} else {
		graph += ";[added]anull[mix]"
	}
	filters := "anull"
	if len(a.filters.entries) > 0 {
		filters = strings.Join(a.filters.entries, ",")
	}
	graph += ";[mix]" + filters + "[out]"
	args = append(args, "-filter_complex", graph)
	audioOnly, err := compositionAudioOnly(dest)
	if err != nil {
		return nil, false, err
	}
	video := (sources == nil || sources.video) && !a.omitVideo && !audioOnly
	if video {
		args = append(args, "-map", "0:V:0?")
		videoArgs, err := encoderArgs(&a.videoEncoder, "v", len(a.videoFilters.entries) > 0)
		if err != nil {
			return nil, false, err
		}
		args = append(args, videoArgs...)
		if len(a.videoFilters.entries) > 0 {
			args = append(args, "-vf", strings.Join(a.videoFilters.entries, ","))
		}
	}
	args = append(args, "-map", "[out]", "-map_metadata", "0", "-map_chapters", "0", "-t", duration)
	audioArgs, err := encoderArgs(&a.audioEncoder, "a", true)
	if err != nil {
		return nil, false, err
	}
	args = append(args, audioArgs...)
	out, err := fs.output(dest)
	if err != nil {
		return nil, false, err
	}
	return append(passes, TransformPass{PhaseEncoding, append(args, out)}), video, nil
}

func (a *AudioMix) sources() (*mixSources, error) {
	primary, err := probeSource(a.media)
	if err != nil {
		return nil, err
	}
	if err := checkOrigin(primary, true); err != nil {
		return nil, err
	}
	if stream, ok := primary.Audio(); ok && primary.HasVideo() && !nonnegativeOrigin(stream) {
		return nil, Invalid("Original audio requires a known nonnegative timestamp relative to video")
	}
	duration, ok := primary.Duration()
	if !ok || !finite(duration) || duration <= 0 {
		return nil, Invalid("Mixing requires a finite primary presentation")
	}
	source, err := a.added.Probe()
	if err != nil {
		return nil, err
	}
	if !source.HasAudio() {
		return nil, Invalid("The added media has no audio stream")
	}
	added, ok := source.Duration()
	if !ok || !finite(added) || added <= 0 {
		return nil, Invalid("The added media requires a finite duration")
	}
	return &mixSources{duration, added, primary.HasVideo(), primary.HasAudio()}, nil
}

// Save probes both sources, mixes the audio and publishes the result at destination. It
// fails when the added media has no audio or either source lacks a finite positive duration.
func (a *AudioMix) Save(destination string) (*ExportResult, error) {
	work, err := stage(a.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	if err := a.validateSettings(files{work}, destination); err != nil {
		return nil, err
	}
	sources, err := a.sources()
	if err != nil {
		return nil, err
	}
	passes, video, err := a.commands(files{work}, destination, sources)
	if err != nil {
		return nil, err
	}
	if err := runPasses(a.media, passes, func(_ int, pass TransformPass) float64 {
		switch {
		case pass.Phase == PhaseAnalysis:
			return sources.addedDuration
		case len(a.filters.entries) == 0:
			return sources.duration
		}
		return 0
	}); err != nil {
		return nil, err
	}
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	return publishMedia(a.media, work, staged, destination, video, true)
}

// Fit is how [ConcatTranscoded.ConformVideo] fits each clip into the target frame size.
type Fit string

const (
	// FitContain scales the clip to fit inside the frame, keeping its aspect ratio, and pads
	// the rest with black.
	FitContain Fit = "contain"
	// FitCover scales the clip to fill the frame, keeping its aspect ratio, and crops the
	// overflow around the center.
	FitCover Fit = "cover"
	// FitStretch scales the clip to exactly the frame size, distorting it when the aspect
	// ratios differ.
	FitStretch Fit = "stretch"
)

type conformVideo struct {
	width, height int
	rate          string
	fit           Fit
}

type conformAudio struct {
	rate, channels int
	channel        *int
}

// ConcatTranscoded joins clips with different formats by encoding each one's first video
// and audio streams to a common frame size, frame rate and audio layout with FFmpeg's concat
// filter. [Media.ConcatTranscoded] creates it.
type ConcatTranscoded struct {
	media     *Media
	following []*Media
	video     *conformVideo
	audio     *conformAudio
	omitAudio bool
	codecs    encoders
}

// ConcatTranscoded starts a [ConcatTranscoded] that plays this media followed by each of
// following in order. Call [ConcatTranscoded.ConformVideo] and either
// [ConcatTranscoded.ConformAudio] or [ConcatTranscoded.WithoutAudio] before saving.
func (m *Media) ConcatTranscoded(following ...*Media) *ConcatTranscoded {
	return &ConcatTranscoded{media: m, following: following}
}

// ConformVideo sets the common frame size in pixels, frame rate and fit for every clip.
// Required; the size must be positive and even, and the frame rate is a positive number or
// a rational such as 30000/1001.
func (c *ConcatTranscoded) ConformVideo(width, height int, frameRate string, fit Fit) *ConcatTranscoded {
	c.video = &conformVideo{width, height, frameRate, fit}
	return c
}

// ConformAudio resamples every clip's first audio track to rate hertz with 1 (mono) or 2
// (stereo) channels. A non-nil sourceChannel takes only that zero-based input channel. Use
// either this method or [ConcatTranscoded.WithoutAudio].
func (c *ConcatTranscoded) ConformAudio(rate, channels int, sourceChannel *int) *ConcatTranscoded {
	c.audio = &conformAudio{rate, channels, sourceChannel}
	return c
}

// WithoutAudio produces video-only output. Use either this method or
// [ConcatTranscoded.ConformAudio].
func (c *ConcatTranscoded) WithoutAudio() *ConcatTranscoded { c.omitAudio = true; return c }

// VideoCodec sets the video encoder, such as libx264. Stream copy is rejected.
func (c *ConcatTranscoded) VideoCodec(codec string) *ConcatTranscoded {
	c.codecs.video.Codec(codec)
	return c
}

// AudioCodec sets the audio encoder, such as aac. Stream copy is rejected.
func (c *ConcatTranscoded) AudioCodec(codec string) *ConcatTranscoded {
	c.codecs.audio.Codec(codec)
	return c
}

// VideoSettings replaces the video encoder settings. Called after
// [ConcatTranscoded.TwoPass], it also replaces the two-pass bitrate.
func (c *ConcatTranscoded) VideoSettings(settings *Track) *ConcatTranscoded {
	c.codecs.video = settings.clone()
	return c
}

// AudioSettings replaces the audio encoder settings.
func (c *ConcatTranscoded) AudioSettings(settings *Track) *ConcatTranscoded {
	c.codecs.audio = settings.clone()
	return c
}

// TwoPass encodes video in two passes at the given bitrate, such as 2M. It uses libx264
// with yuv420p unless a video codec is set.
func (c *ConcatTranscoded) TwoPass(bitrate string) *ConcatTranscoded {
	c.codecs.twoPass = true
	c.codecs.video.Bitrate(bitrate)
	return c
}

// Inspect describes the encoding passes for an MP4 without probing the inputs.
func (c *ConcatTranscoded) Inspect() (*TransformInspection, error) {
	return c.InspectFor("inspection.mp4")
}

// InspectFor describes the encoding passes for destination without probing the inputs or
// running FFmpeg.
func (c *ConcatTranscoded) InspectFor(destination string) (*TransformInspection, error) {
	passes, err := c.commands(files{}, destination)
	if err != nil {
		return nil, err
	}
	return describe(c.media, passes), nil
}

func (c *ConcatTranscoded) inputs() []*Media { return append([]*Media{c.media}, c.following...) }

func (c *ConcatTranscoded) commands(fs files, destination string) ([]TransformPass, error) {
	if len(c.following) == 0 {
		return nil, Invalid("Concat requires at least two inputs")
	}
	v := c.video
	if v == nil {
		return nil, Invalid("Call ConformVideo before saving a transcoded concat")
	}
	var chain filterList
	chain.geometry(func(o *Output) *Output {
		switch v.fit {
		case FitContain:
			o = o.Contain(v.width, v.height, "black")
		case FitCover:
			o = o.Cover(v.width, v.height)
		case FitStretch:
			o = o.Resize(v.width, v.height)
		default:
			o.settings.fail("Unknown concat fit")
		}
		return o.FrameRate(v.rate)
	})
	scaleFilters, err := chain.checked()
	if err != nil {
		return nil, err
	}
	scale := strings.Join(scaleFilters, ",")
	if c.omitAudio == (c.audio != nil) {
		return nil, Invalid("Choose either ConformAudio or WithoutAudio")
	}
	if a := c.audio; a != nil && (a.rate <= 0 || (a.channels != 1 && a.channels != 2) || (a.channel != nil && *a.channel < 0)) {
		return nil, Invalid("Audio conformance requires a positive rate and one or two channels")
	}
	var args, branches []string
	var pads strings.Builder
	for i, media := range c.inputs() {
		if media.HasInputOptions() {
			return nil, Invalid("Transcoded concat requires inputs without timing overrides")
		}
		if err := protectCompositionInput(fs, media, destination); err != nil {
			return nil, err
		}
		input, err := fs.input(media, i)
		if err != nil {
			return nil, err
		}
		args = append(args, input...)
		branches = append(branches, fmt.Sprintf("[%d:V:0]%s,setsar=1,setpts=PTS-STARTPTS[v%d]", i, scale, i))
		fmt.Fprintf(&pads, "[v%d]", i)
		if a := c.audio; a != nil {
			pan := ""
			if a.channel != nil {
				pan = fmt.Sprintf("pan=mono|c0=c%d,", *a.channel)
			}
			layout := "stereo"
			if a.channels == 1 {
				layout = "mono"
			}
			branches = append(branches, fmt.Sprintf("[%d:a:0]%saresample=%d:async=1:first_pts=0,aformat=sample_rates=%d:channel_layouts=%s[a%d]",
				i, pan, a.rate, a.rate, layout, i))
			fmt.Fprintf(&pads, "[a%d]", i)
		}
	}
	audio := c.audio != nil
	outputs := "[video]"
	if audio {
		outputs = "[video][audio]"
	}
	branches = append(branches, fmt.Sprintf("%sconcat=n=%d:v=1:a=%s%s", pads.String(), len(c.following)+1, boolDigit(audio), outputs))
	args = append(args, "-filter_complex", strings.Join(branches, ";"), "-map", "[video]",
		"-map_metadata", "-1", "-map_chapters", "-1")
	if audio {
		args = append(args, "-map", "[audio]")
	}
	return c.codecs.passes(fs, args, destination, true, audio)
}

// Save probes every input, encodes the joined clips and publishes the result at
// destination. Every input needs video with zero container and video origins and a finite
// positive duration, plus an audio track when audio is conformed.
func (c *ConcatTranscoded) Save(destination string) (*ExportResult, error) {
	work, err := stage(c.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	passes, err := c.commands(files{work}, destination)
	if err != nil {
		return nil, err
	}
	if err := c.media.Engine.reportPhase(PhaseProbing); err != nil {
		return nil, err
	}
	var duration float64
	for _, media := range c.inputs() {
		p, err := media.Probe()
		if err != nil {
			return nil, err
		}
		if err := checkOrigin(p, false); err != nil {
			return nil, err
		}
		d, ok := p.Duration()
		if !ok || d <= 0 || !p.HasVideo() {
			return nil, Invalid("Every concat source needs video and a finite positive duration")
		}
		duration += d
		if a := c.audio; a != nil {
			stream, ok := p.Audio()
			if !ok {
				return nil, Invalid("Every concat input requires audio")
			}
			if !nonnegativeOrigin(stream) {
				return nil, Invalid("Every concat audio track requires a known nonnegative origin")
			}
			if a.channel != nil {
				if n, ok := stream.Channels(); !ok || *a.channel >= n {
					return nil, Invalid("A concat input is missing the selected channel")
				}
			}
		}
	}
	for i, pass := range passes {
		if _, err := pass.run(c.media, duration, i+1, len(passes)); err != nil {
			return nil, err
		}
	}
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	return publishMedia(c.media, work, staged, destination, true, c.audio != nil)
}
