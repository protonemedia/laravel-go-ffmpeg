package ffmpeg

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

type streamMap struct {
	spec     string
	probed   *Stream
	input    *int
	optional bool
}

type metadataTag struct {
	selector   *string
	key, value string
}

type disposition struct{ selector, flags string }

type clipRange struct {
	start    float64
	duration *float64
	seek     Seek
}

type settings struct {
	video, audio             Track
	videoTracks, audioTracks map[int]*Track
	maps                     []streamMap
	omitVideo, omitAudio     bool
	requireVideo             bool
	clip                     *clipRange
	metadataFrom             *int
	explicitMetadata         bool
	chaptersSet              bool
	chaptersFrom             *int
	tags                     []metadataTag
	dispositions             []disposition
	options                  []string
	resources                []resource
	fastStart                bool
	invalid                  string
	configured               bool
}

func freshSettings() settings {
	return settings{
		video:        Track{params: map[string]string{}},
		audio:        Track{params: map[string]string{}},
		videoTracks:  map[int]*Track{},
		audioTracks:  map[int]*Track{},
		metadataFrom: new(0),
	}
}

func (s *settings) fail(message string) {
	if s.invalid == "" {
		s.invalid = message
	}
}

func sortedTracks(tracks map[int]*Track) []int { return slices.Sorted(maps.Keys(tracks)) }

type declaredOutput struct {
	path   string
	output *Output
}

type composition struct {
	inputs      []*Media
	outputs     []declaredOutput
	graph       []string
	watermarks  []watermarkInput
	cover       *int
	global      []string
	twoPass     bool
	resources   map[string]resource
	timeout     time.Duration
	idleTimeout time.Duration
	cancel      func() bool
}

type watermarkInput struct {
	index int
	mark  *Watermark
}

// Output holds the settings of one destination. [Media.Export] returns an Output with the
// media as input 0, which [Output.Save] encodes. [NewOutput] returns one without inputs,
// for [Output.WithOutput] and the queued plans.
type Output struct {
	settings settings
	state    *composition
}

// NewOutput returns the settings of one destination, without inputs.
func NewOutput() *Output { return &Output{settings: freshSettings()} }

// Export starts an export with this media as input 0.
func (m *Media) Export() *Output {
	return &Output{settings: freshSettings(), state: &composition{inputs: []*Media{m}, resources: map[string]resource{}}}
}

func (o *Output) change(act func(*settings)) *Output {
	o.settings.configured = true
	act(&o.settings)
	return o
}

// Video sets the video codec (-c:v), such as libx264, or copy to keep the input stream. A
// codec other than copy makes the source's video stream required.
func (o *Output) Video(codec string) *Output {
	return o.change(func(s *settings) { s.requireVideo = true; s.video.set("c", codec) })
}

// Audio sets the audio codec (-c:a), such as aac, or copy to keep the input stream.
func (o *Output) Audio(codec string) *Output {
	return o.change(func(s *settings) { s.audio.set("c", codec) })
}

// VideoBitrate sets the target video bitrate (-b:v) in bits per second, or with a unit such
// as 2500k. It can't be combined with [Output.CRF].
func (o *Output) VideoBitrate(value string) *Output {
	return o.change(func(s *settings) { s.requireVideo = true; s.video.set("b", value) })
}

// AudioBitrate sets the target audio bitrate (-b:a) in bits per second, or with a unit such as 128k.
func (o *Output) AudioBitrate(value string) *Output {
	return o.change(func(s *settings) { s.audio.set("b", value) })
}

// CRF sets the video constant rate factor (-crf:v), where lower values mean higher quality.
// It must be zero or more, and can't be combined with a target bitrate.
func (o *Output) CRF(value float64) *Output {
	return o.change(func(s *settings) { s.requireVideo = true; s.video.set("crf", formatFloat(value)) })
}

// Preset sets the video encoder preset (-preset:v), such as medium.
func (o *Output) Preset(value string) *Output {
	return o.change(func(s *settings) { s.requireVideo = true; s.video.set("preset", value) })
}

// VideoOption sets a video encoder option for every video track, such as pix_fmt or
// x264-params, passed as -name:v. A leading - is ignored. Only allowlisted options with
// valid values are accepted.
func (o *Output) VideoOption(name string, value any) *Output {
	return o.change(func(s *settings) {
		s.requireVideo = true
		s.video.set(strings.TrimLeft(name, "-"), fmt.Sprint(value))
	})
}

// Subtitle sets the subtitle codec (-c:s), such as copy, mov_text or webvtt. A later call
// replaces the codec.
func (o *Output) Subtitle(codec string) *Output {
	return o.change(func(s *settings) {
		tokens := []string{"-c:s", codec}
		if err := validateOptions(tokens, scopeOutput, true); err != nil {
			s.fail(err.Error())
		}
		s.options = append(dropOptions(s.options, func(flag, _ string) bool { return flag == "-c:s" }), tokens...)
	})
}

// PixelFormat sets the pixel format of every video track (-pix_fmt:v), such as yuv420p or
// yuv420p10le. It replaces the yuv420p default of libx264.
func (o *Output) PixelFormat(format string) *Output { return o.VideoOption("pix_fmt", format) }

// AudioChannels sets the number of channels of every audio track (-ac:a), such as 2 for
// stereo. [Track.Channels] overrides it for one track.
func (o *Output) AudioChannels(count int) *Output { return o.AudioOption("ac", count) }

// FastStart moves the MP4 index to the start of the file (-movflags +faststart), so
// playback can begin before the download completes. The destination must be an mp4, m4v,
// m4a, mov or 3gp file.
func (o *Output) FastStart() *Output {
	return o.change(func(s *settings) {
		s.fastStart = true
		s.options = append(dropOptions(s.options, func(flag, value string) bool {
			return flag == "-movflags" && value == "+faststart"
		}), "-movflags", "+faststart")
	})
}

// KeyframeInterval places a keyframe every frames frames on every video track, with scene
// cut detection off (-g, -keyint_min and -sc_threshold 0). The interval must be positive.
func (o *Output) KeyframeInterval(frames int) *Output {
	return o.VideoOption("g", frames).VideoOption("keyint_min", frames).VideoOption("sc_threshold", 0)
}

// AudioOption sets an audio encoder option for every audio track, such as ac or
// sample_fmt, passed as -name:a. A leading - is ignored.
func (o *Output) AudioOption(name string, value any) *Output {
	return o.change(func(s *settings) { s.audio.set(strings.TrimLeft(name, "-"), fmt.Sprint(value)) })
}

// Color tags the video with color primaries, transfer characteristics, matrix and range,
// such as bt709 and tv, without converting the pixels. A transfer other than PQ
// (smpte2084) or HLG (arib-std-b67) also removes HDR10 mastering-display and content-light
// metadata.
func (o *Output) Color(primaries, transfer, space, colorRange string) *Output {
	o.VideoOption("color_primaries", primaries).VideoOption("color_trc", transfer).
		VideoOption("colorspace", space).VideoOption("color_range", colorRange)
	tag := func(v string) string {
		if v == "unspecified" {
			return "unknown"
		}
		return v
	}
	trc := map[string]string{"gamma22": "bt470m", "gamma28": "bt470bg"}[transfer]
	trc = cmp.Or(trc, transfer)
	if space == "rgb" {
		space = "gbr"
	}
	r := map[string]string{"tv": "limited", "pc": "full"}[colorRange]
	r = cmp.Or(r, colorRange)
	o.VideoFilter(fmt.Sprintf("setparams=color_primaries=%s:color_trc=%s:colorspace=%s:range=%s",
		tag(primaries), tag(trc), tag(space), tag(r)))
	if transfer != "smpte2084" && transfer != "arib-std-b67" {
		o.VideoFilter("sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA,sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL")
	}
	return o
}

// VideoStream overrides the shared video settings for one output video track, counted from
// zero after mapping. Each track may be configured once.
func (o *Output) VideoStream(index int, track *Track) *Output {
	return o.change(func(s *settings) {
		s.requireVideo = true
		if _, ok := s.videoTracks[index]; ok || index < 0 {
			s.fail("Video track already configured")
		}
		c := track.clone()
		s.videoTracks[index] = &c
	})
}

// AudioStream overrides the shared audio settings for one output audio track, counted from
// zero after mapping. Each track may be configured once.
func (o *Output) AudioStream(index int, track *Track) *Output {
	return o.change(func(s *settings) {
		if _, ok := s.audioTracks[index]; ok || index < 0 {
			s.fail("Audio track already configured")
		}
		c := track.clone()
		s.audioTracks[index] = &c
	})
}

// WithoutVideo leaves the video stream out of the default stream selection. It can't be
// combined with explicit maps.
func (o *Output) WithoutVideo() *Output { return o.change(func(s *settings) { s.omitVideo = true }) }

// WithoutAudio leaves the audio stream out of the default stream selection. It can't be
// combined with explicit maps.
func (o *Output) WithoutAudio() *Output { return o.change(func(s *settings) { s.omitAudio = true }) }

// Map adds an FFmpeg stream map (-map), such as 0:a:1 or a graph label like [full],
// replacing the default selection. A trailing ? makes the map optional, and a leading -
// removes streams selected by earlier maps.
func (o *Output) Map(spec string) *Output {
	return o.change(func(s *settings) { s.maps = append(s.maps, streamMap{spec: spec}) })
}

// MapStream maps a stream returned by probing one of the export's inputs. Pass input to
// choose between inputs opened from the same source, or nil, since the stream must identify
// exactly one input.
func (o *Output) MapStream(stream Stream, input *int, optional bool) *Output {
	return o.change(func(s *settings) {
		s.maps = append(s.maps, streamMap{probed: &stream, input: input, optional: optional})
	})
}

func optionalSuffix(optional bool) string {
	if optional {
		return "?"
	}
	return ""
}

// MapAudio maps audio track number track of input number input, both counted from zero.
// An optional map is skipped when the track doesn't exist.
func (o *Output) MapAudio(input, track int, optional bool) *Output {
	return o.Map(fmt.Sprintf("%d:a:%d%s", input, track, optionalSuffix(optional)))
}

// MapVideo maps video track number track of input number input, both counted from zero.
// An optional map is skipped when the track doesn't exist.
func (o *Output) MapVideo(input, track int, optional bool) *Output {
	return o.Map(fmt.Sprintf("%d:v:%d%s", input, track, optionalSuffix(optional)))
}

// MapLanguage maps every audio track of input number input whose language tag matches
// language, such as eng. An optional map is skipped when no track matches.
func (o *Output) MapLanguage(input int, language string, optional bool) *Output {
	if !matches(`^[a-zA-Z][a-zA-Z0-9_-]*$`, language) {
		return o.change(func(s *settings) { s.fail("Invalid language selector") })
	}
	return o.Map(fmt.Sprintf("%d:a:m:language:%s%s", input, language, optionalSuffix(optional)))
}

// Clip keeps duration seconds starting at start seconds, with accurate seeking. A nil
// duration keeps the rest of the input. A clipped output leaves out chapters unless
// [Output.ChaptersFrom] selects them.
func (o *Output) Clip(start float64, duration *float64) *Output {
	return o.ClipWithSeek(start, duration, SeekAccurate)
}

// ClipTo keeps the range from start to end seconds, with accurate seeking.
func (o *Output) ClipTo(start, end float64) *Output { return o.Clip(start, new(end-start)) }

// ClipWithSeek clips like [Output.Clip] with the given seek mode. [SeekKeyframe] needs a
// single input and output and no complex filter graph.
func (o *Output) ClipWithSeek(start float64, duration *float64, seek Seek) *Output {
	return o.change(func(s *settings) {
		if !validClip(start, duration) || (seek != SeekAccurate && seek != SeekKeyframe) {
			s.fail("Invalid clip range")
		}
		s.clip = &clipRange{start, duration, seek}
	})
}

func validClip(start float64, duration *float64) bool {
	return finite(start) && start >= 0 && (duration == nil || (finite(*duration) && *duration > 0))
}

// VideoFilter appends a trusted FFmpeg filter expression, such as hqdn3d, to the video
// chain (-filter:v). Filters run in the order added and make the video stream required.
func (o *Output) VideoFilter(expression string) *Output {
	return o.change(func(s *settings) {
		s.requireVideo = true
		s.video.filters = append(s.video.filters, expression)
	})
}

// AudioFilter appends a trusted FFmpeg filter expression, such as highpass=f=200, to the
// audio chain (-filter:a). Filters run in the order added.
func (o *Output) AudioFilter(expression string) *Output {
	return o.change(func(s *settings) { s.audio.filters = append(s.audio.filters, expression) })
}

func even(w, h int) bool { return w > 0 && h > 0 && w%2 == 0 && h%2 == 0 }

// Width scales to this width and computes an even height that keeps the display aspect ratio.
func (o *Output) Width(width int) *Output { return o.Resize(width, 0) }

// Height scales to this height and computes an even width that keeps the display aspect ratio.
func (o *Output) Height(height int) *Output { return o.Resize(0, height) }

// Resize scales to width by height pixels with square pixels. With one dimension zero, it
// is computed to keep the display aspect ratio; with both, the picture is stretched.
// Dimensions must be positive and even.
func (o *Output) Resize(width, height int) *Output {
	if (width == 0 && height == 0) || !even(cmp.Or(width, 2), cmp.Or(height, 2)) {
		return o.change(func(s *settings) { s.fail("Resize needs positive even dimensions") })
	}
	return o.VideoFilter(fmt.Sprintf("scale=w=%d:h=%d:reset_sar=1", auto(width, -2), auto(height, -2)))
}

// ScaleDown scales down to fit within the given positive even bounds. It keeps the display
// aspect ratio with square pixels, without padding or enlarging smaller pictures.
func (o *Output) ScaleDown(width, height int) *Output {
	if !even(width, height) {
		return o.change(func(s *settings) { s.fail("Scale-down bounds must be positive even dimensions") })
	}
	return o.VideoFilter(fmt.Sprintf("scale=w='min(iw*sar,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2:reset_sar=1", width, height))
}

// Contain fits the whole picture inside width by height pixels and fills the remaining
// space with color, such as black or #RRGGBB. Dimensions must be positive and even.
func (o *Output) Contain(width, height int, color string) *Output {
	return o.canvas(width, height, &color)
}

// Cover fills width by height pixels by scaling the picture and cropping the centered
// overflow. Dimensions must be positive and even.
func (o *Output) Cover(width, height int) *Output { return o.canvas(width, height, nil) }

func (o *Output) canvas(w, h int, color *string) *Output {
	if !even(w, h) || (color != nil && !validColor(*color)) {
		return o.change(func(s *settings) { s.fail("Invalid canvas size or color") })
	}
	mode, finish := "increase", fmt.Sprintf("crop=w=%d:h=%d:x=(iw-ow)/2:y=(ih-oh)/2", w, h)
	if color != nil {
		mode, finish = "decrease", fmt.Sprintf("pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=%s", w, h, *color)
	}
	return o.VideoFilter(fmt.Sprintf("scale=w=%d:h=%d:force_original_aspect_ratio=%s:force_divisible_by=2:reset_sar=1,%s", w, h, mode, finish))
}

func offset(n *int, fallback string) string {
	if n == nil {
		return fallback
	}
	return strconv.Itoa(*n)
}

// Crop crops to width by height pixels at offset x, y, centering on an axis whose offset
// is nil. Dimensions must be positive and even.
func (o *Output) Crop(width, height int, x, y *int) *Output {
	if !even(width, height) || (x != nil && *x < 0) || (y != nil && *y < 0) {
		return o.change(func(s *settings) { s.fail("Crop needs positive even dimensions") })
	}
	return o.VideoFilter(fmt.Sprintf("crop=w=%d:h=%d:x=%s:y=%s:exact=1", width, height,
		offset(x, "(iw-ow)/2"), offset(y, "(ih-oh)/2")))
}

// Pad places the picture on a width by height canvas filled with color, at offset x, y or
// centered on an axis whose offset is nil. Dimensions must be positive and even.
func (o *Output) Pad(width, height int, x, y *int, color string) *Output {
	if !even(width, height) || !validColor(color) || (x != nil && *x < 0) || (y != nil && *y < 0) {
		return o.change(func(s *settings) { s.fail("Invalid padding size or color") })
	}
	return o.VideoFilter(fmt.Sprintf("pad=w=%d:h=%d:x=%s:y=%s:color=%s", width, height,
		offset(x, "(ow-iw)/2"), offset(y, "(oh-ih)/2"), color))
}

// Rotate rotates the video clockwise by 90, 180 or 270 degrees, or by the negative
// equivalents. Other angles are rejected.
func (o *Output) Rotate(degrees int) *Output {
	switch degrees {
	case 90, -270:
		return o.VideoFilter("transpose=clock")
	case 180, -180:
		return o.VideoFilter("hflip,vflip")
	case 270, -90:
		return o.VideoFilter("transpose=cclock")
	}
	return o.change(func(s *settings) { s.fail("Rotation must be a quarter, half or three-quarter turn") })
}

// FlipHorizontally mirrors the video left to right (hflip).
func (o *Output) FlipHorizontally() *Output { return o.VideoFilter("hflip") }

// FlipVertically flips the video upside down (vflip).
func (o *Output) FlipVertically() *Output { return o.VideoFilter("vflip") }

// Grayscale removes the color from the video (hue=s=0).
func (o *Output) Grayscale() *Output { return o.VideoFilter("hue=s=0") }

// Deinterlace deinterlaces with bwdif. The mode is frame for one frame per frame or field
// for one frame per field, parity is auto, tff or bff, and onlyInterlaced limits
// processing to frames marked as interlaced.
func (o *Output) Deinterlace(mode, parity string, onlyInterlaced bool) *Output {
	if (mode != "frame" && mode != "field") || !listed("auto tff bff", parity) {
		return o.change(func(s *settings) { s.fail("Unsupported deinterlace mode or parity") })
	}
	deint := "all"
	if onlyInterlaced {
		deint = "interlaced"
	}
	return o.VideoFilter(fmt.Sprintf("bwdif=mode=send_%s:parity=%s:deint=%s", mode, parity, deint))
}

// FrameRate converts to a constant frame rate, such as 30 or 30000/1001, by dropping or
// duplicating frames (fps). Playback speed is kept.
func (o *Output) FrameRate(rate string) *Output {
	parts := strings.Split(rate, "/")
	ok := len(parts) <= 2
	for _, p := range parts {
		ok = ok && positiveFloat(p)
	}
	if !ok {
		return o.change(func(s *settings) { s.fail("Frame rate must be a positive number or rational") })
	}
	return o.VideoFilter("fps=fps=" + rate)
}

// Volume multiplies the audio volume by a linear factor, where 0 mutes and 1 keeps the
// level. Negative values are rejected.
func (o *Output) Volume(multiplier float64) *Output {
	if !finite(multiplier) || multiplier < 0 {
		return o.change(func(s *settings) { s.fail("Volume must be nonnegative") })
	}
	return o.AudioFilter("volume=" + formatFloat(multiplier))
}

// DelayAudio delays every audio channel by seconds, inserting silence at the start (adelay).
func (o *Output) DelayAudio(seconds float64) *Output {
	ms := seconds * 1000
	if !finite(ms) || ms < 0 {
		return o.change(func(s *settings) { s.fail("Invalid audio delay") })
	}
	return o.AudioFilter("adelay=delays=" + formatFloat(ms) + ":all=1")
}

// FadeIn fades in over duration seconds starting at start seconds. The video and audio
// flags select the streams to fade; at least one must be set.
func (o *Output) FadeIn(duration, start float64, video, audio bool) *Output {
	return o.fade("in", duration, start, video, audio)
}

// FadeOut fades out over duration seconds starting at start seconds. The video and audio
// flags select the streams to fade; at least one must be set.
func (o *Output) FadeOut(duration, start float64, video, audio bool) *Output {
	return o.fade("out", duration, start, video, audio)
}

func (o *Output) fade(direction string, duration, start float64, video, audio bool) *Output {
	return o.change(func(s *settings) {
		if !finite(duration) || duration <= 0 || !finite(start) || start < 0 || (!video && !audio) {
			s.fail("Invalid fade")
			return
		}
		timing := fmt.Sprintf("t=%s:st=%s:d=%s", direction, formatFloat(start), formatFloat(duration))
		if video {
			s.video.filters = append(s.video.filters, "fade="+timing)
		}
		if audio {
			s.audio.filters = append(s.audio.filters, "afade="+timing)
		}
	})
}

// OutputOptions adds output options, such as -movflags +faststart or -c:s copy. With
// Config.RestrictOptions, only allowlisted options are accepted; package-controlled flags
// such as -map are always rejected.
func (o *Output) OutputOptions(tokens ...string) *Output {
	return o.change(func(s *settings) { s.options = append(s.options, tokens...) })
}

// WithoutMetadata drops the source's global metadata (-map_metadata -1). Pass true to drop
// the chapters as well.
func (o *Output) WithoutMetadata(chapters bool) *Output {
	return o.change(func(s *settings) {
		s.explicitMetadata, s.metadataFrom = true, nil
		if chapters {
			s.chaptersSet, s.chaptersFrom = true, nil
		}
	})
}

// MetadataFrom copies global metadata from input number input, or none with nil
// (-map_metadata). It defaults to input 0.
func (o *Output) MetadataFrom(input *int) *Output {
	return o.change(func(s *settings) { s.explicitMetadata, s.metadataFrom = true, input })
}

// ChaptersFrom copies chapters from input number input, or none with nil (-map_chapters).
// By default, chapters come from input 0 unless the output is clipped.
func (o *Output) ChaptersFrom(input *int) *Output {
	return o.change(func(s *settings) { s.chaptersSet, s.chaptersFrom = true, input })
}

// Metadata sets a global metadata tag, such as title (-metadata key=value).
func (o *Output) Metadata(key, value string) *Output {
	return o.change(func(s *settings) { s.tags = append(s.tags, metadataTag{nil, key, value}) })
}

// StreamMetadata sets a metadata tag on the output streams matching selector, such as a:0
// (-metadata:s:a:0). Selectors address the output stream order.
func (o *Output) StreamMetadata(selector, key, value string) *Output {
	return o.change(func(s *settings) { s.tags = append(s.tags, metadataTag{&selector, key, value}) })
}

// Disposition sets the disposition of the output streams matching selector, such as a:0.
// Join flags with +, as in default+comment; an empty string or 0 clears them.
func (o *Output) Disposition(selector, flags string) *Output {
	return o.change(func(s *settings) { s.dispositions = append(s.dispositions, disposition{selector, flags}) })
}

func (o *Output) composition() *composition {
	if o.state == nil {
		o.settings.fail("Start an export with Media.Export to add inputs or run it")
		o.state = &composition{resources: map[string]resource{}}
	}
	return o.state
}

// Timeout limits the complete operation, including probes, both passes and publication.
func (o *Output) Timeout(duration time.Duration) *Output {
	if duration <= 0 {
		o.settings.fail("The operation timeout must be positive")
	}
	o.composition().timeout = duration
	return o
}

// IdleTimeout stops a process after this much time without output.
func (o *Output) IdleTimeout(duration time.Duration) *Output {
	if duration <= 0 {
		o.settings.fail("The idle timeout must be positive")
	}
	o.composition().idleTimeout = duration
	return o
}

// OnProgress calls observer with the phase changes and FFmpeg progress of this export,
// including both passes of two-pass encoding. It replaces an observer set on the source's
// engine.
func (o *Output) OnProgress(observer func(Progress)) *Output {
	c := o.composition()
	if len(c.inputs) > 0 {
		media := c.inputs[0].clone()
		media.Engine = media.Engine.OnProgress(observer)
		c.inputs[0] = media
	}
	return o
}

// CancelWhen stops the export with ErrCancelled once check returns true. It replaces an
// earlier check set on this export; checks registered on the engine still apply.
func (o *Output) CancelWhen(check func() bool) *Output {
	o.composition().cancel = check
	return o
}

// Input adds another input. Inputs are numbered from zero in the order added, with the
// source media as input 0.
func (o *Output) Input(media *Media) *Output {
	c := o.composition()
	c.inputs = append(c.inputs, media)
	return o
}

// AddInput adds another input and returns its index for stream maps and graph labels.
func (o *Output) AddInput(media *Media) int {
	c := o.composition()
	c.inputs = append(c.inputs, media)
	return len(c.inputs) - 1
}

// FilterComplex appends a chain to the -filter_complex graph; repeated calls are joined
// with ;. Outputs must then map their streams explicitly, and each graph label needs one
// producer and one consumer.
func (o *Output) FilterComplex(expression string) *Output {
	c := o.composition()
	c.graph = append(c.graph, expression)
	return o
}

// GlobalOptions adds global FFmpeg options placed before the inputs, such as
// -filter_threads or -init_hw_device. With Config.RestrictOptions, only allowlisted global
// options are accepted.
func (o *Output) GlobalOptions(tokens ...string) *Output {
	c := o.composition()
	c.global = append(c.global, tokens...)
	return o
}

// HardwareDevice declares a hardware device for decoders, encoders and filters
// (-init_hw_device), and with [HardwareDevice.ForFilters] makes it the device of the
// filter graph (-filter_hw_device). Declare a device before the devices derived from it.
// Declaring a name again replaces its earlier declaration, and a later filter device
// replaces the earlier one.
func (o *Output) HardwareDevice(device *HardwareDevice) *Output {
	c := o.composition()
	if device == nil {
		o.settings.fail("Expected a hardware device")
		return o
	}
	value := device.kind + "=" + device.name
	if device.path != nil {
		value += ":" + *device.path
	}
	if device.from != nil {
		value += "@" + *device.from
	}
	global := slices.Clone(c.global)
	replaced := false
	for i := 0; i+1 < len(global); i++ {
		if global[i] == "-init_hw_device" && hardwareDeviceName(global[i+1]) == device.name {
			global[i+1], replaced = value, true
		}
	}
	if !replaced {
		global = append(global, "-init_hw_device", value)
	}
	if device.filters {
		global = append(dropOptions(global, func(flag, _ string) bool { return flag == "-filter_hw_device" }),
			"-filter_hw_device", device.name)
	}
	var declared []string
	for i := 0; i+1 < len(global); i++ {
		if global[i] == "-init_hw_device" || global[i] == "-filter_hw_device" {
			declared = append(declared, global[i], global[i+1])
		}
	}
	if device.path != nil && device.from != nil {
		o.settings.fail("A hardware device has either a path or a parent device")
	} else if err := validateOptions(declared, scopeGlobal, true); err != nil {
		o.settings.fail(err.Error())
	}
	c.global = global
	return o
}

func hardwareDeviceName(value string) string {
	_, device, _ := strings.Cut(value, "=")
	if i := strings.IndexAny(device, "@:"); i >= 0 {
		return device[:i]
	}
	return device
}

// HardwareDevice holds a hardware device declaration for [Output.HardwareDevice]. Start one
// with [NewHardwareDevice].
type HardwareDevice struct {
	kind, name string
	path, from *string
	filters    bool
}

// NewHardwareDevice returns a declaration of a device of type kind, such as vaapi, cuda or
// qsv, named name.
func NewHardwareDevice(kind, name string) *HardwareDevice {
	return &HardwareDevice{kind: kind, name: name}
}

// Path opens the device at path, such as /dev/dri/renderD128 or a device number like 0. It
// can't be combined with [HardwareDevice.DerivedFrom].
func (d *HardwareDevice) Path(path string) *HardwareDevice { d.path = &path; return d }

// DerivedFrom derives the device from the earlier declared device named parent. It can't be
// combined with [HardwareDevice.Path].
func (d *HardwareDevice) DerivedFrom(parent string) *HardwareDevice { d.from = &parent; return d }

// ForFilters makes this the device of the filter graph (-filter_hw_device).
func (d *HardwareDevice) ForFilters() *HardwareDevice { d.filters = true; return d }

// WithOutput declares a local output at path with settings from [NewOutput]. Run the
// declared outputs together with [Output.SaveOutputs].
func (o *Output) WithOutput(path string, output *Output) *Output {
	c := o.composition()
	c.outputs = append(c.outputs, declaredOutput{path, output})
	return o
}

// Watermark adds image, a PNG, JPEG or GIF, as an input and overlays it on the video of
// each output after the output's video filters. The video must be encoded, not copied.
func (o *Output) Watermark(image *Media, mark *Watermark) *Output {
	index := o.AddInput(image)
	c := o.composition()
	c.watermarks = append(c.watermarks, watermarkInput{index, mark})
	return o
}

// CoverArt attaches a PNG or JPEG as cover art to a single MP4, M4A or MP3 output while
// copying the source's streams unchanged. Only one cover image may be attached.
func (o *Output) CoverArt(image *Media) *Output {
	index := o.AddInput(image)
	c := o.composition()
	if c.cover != nil {
		o.settings.fail("Only one cover image can be attached")
	}
	c.cover = &index
	return o
}

// TwoPass encodes each output in two passes with private encoder statistics. Each output
// needs a video encoder and a target bitrate, without per-track video overrides.
func (o *Output) TwoPass() *Output {
	o.composition().twoPass = true
	return o
}
