package ffmpeg

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Track holds the encoder settings of one mapped output track. Start one with [NewTrack].
type Track struct {
	params  map[string]string
	filters []string
}

// NewTrack returns empty track settings.
func NewTrack() *Track { return &Track{params: map[string]string{}} }

func (t *Track) clone() Track {
	if t == nil {
		return Track{params: map[string]string{}}
	}
	params := maps.Clone(t.params)
	if params == nil {
		params = map[string]string{}
	}
	return Track{params: params, filters: slices.Clone(t.filters)}
}

func (t *Track) set(name, value string) *Track {
	if t.params == nil {
		t.params = map[string]string{}
	}
	t.params[name] = value
	return t
}

// Codec sets this track's codec, such as libx264 or aac, or copy to keep the input stream.
func (t *Track) Codec(codec string) *Track { return t.set("c", codec) }

// Bitrate sets the target bitrate in bits per second, or with a unit such as 800k. It can't
// be combined with a CRF, including one inherited from the shared settings.
func (t *Track) Bitrate(value string) *Track { return t.set("b", value) }

// CRF sets the constant rate factor of a video track, where lower values mean higher
// quality. It must be zero or more, and can't be combined with a bitrate.
func (t *Track) CRF(value float64) *Track { return t.set("crf", formatFloat(value)) }

// Preset sets the encoder preset of a video track, such as medium.
func (t *Track) Preset(value string) *Track { return t.set("preset", value) }

// SampleRate sets the audio sample rate in hertz, such as 48000 (-ar).
func (t *Track) SampleRate(hertz int) *Track { return t.set("ar", strconv.Itoa(hertz)) }

// Channels sets the number of audio channels, such as 2 for stereo (-ac).
func (t *Track) Channels(count int) *Track { return t.set("ac", strconv.Itoa(count)) }

// PixelFormat sets the pixel format of a video track (-pix_fmt), such as yuv420p10le. It
// replaces the yuv420p default of libx264.
func (t *Track) PixelFormat(format string) *Track { return t.set("pix_fmt", format) }

// KeyframeInterval places a keyframe every frames frames on a video track, with scene cut
// detection off (-g, -keyint_min and -sc_threshold 0). The interval must be positive.
// DASH representations reject it, since DASH aligns keyframes with its segments.
func (t *Track) KeyframeInterval(frames int) *Track {
	n := strconv.Itoa(frames)
	return t.set("g", n).set("keyint_min", n).set("sc_threshold", "0")
}

// Option sets an allowlisted encoder option for this track, such as pix_fmt or sample_fmt.
// A leading - is ignored, and the value is validated even when options are unrestricted.
func (t *Track) Option(name string, value any) *Track {
	return t.set(strings.TrimLeft(name, "-"), fmt.Sprint(value))
}

// Filter appends a filter expression that runs after the output's shared filters for this track.
func (t *Track) Filter(expression string) *Track {
	t.filters = append(t.filters, expression)
	return t
}

func (t *Track) keys() []string { return slices.Sorted(maps.Keys(t.params)) }

func (t *Track) copying() bool { return t.params["c"] == "copy" }

func (t *Track) defaultPixelFormat() bool {
	_, set := t.params["pix_fmt"]
	return t.params["c"] == "libx264" && !set
}

func (t *Track) appendParams(args []string, scope string, defaultPixelFormat bool) []string {
	for _, key := range t.keys() {
		args = append(args, "-"+key+":"+scope, t.params[key])
	}
	if defaultPixelFormat {
		args = append(args, "-pix_fmt:"+scope, "yuv420p")
	}
	return args
}

// appendEncoderOptions appends the validated scalar encoder options of a specialized operation.
func (t *Track) appendEncoderOptions(args []string, kind string) ([]string, error) {
	if (kind != "a" && kind != "v") || len(t.filters) > 0 {
		return nil, Invalid("Expected scalar audio or video encoder settings")
	}
	if err := t.validate(kind, false); err != nil {
		return nil, err
	}
	return t.appendParams(args, kind, t.defaultPixelFormat()), nil
}

func (t *Track) validate(kind string, accurateClip bool) error {
	_, b := t.params["b"]
	_, crf := t.params["crf"]
	if b && crf {
		return Invalid("Choose either CRF or a target bitrate")
	}
	if t.copying() && (len(t.filters) > 0 || len(t.params) > 1 || accurateClip) {
		return Invalid("Stream copy cannot apply filters, encoder settings, or accurate clipping")
	}
	for _, f := range t.filters {
		if err := validateFilter(f); err != nil {
			return err
		}
	}
	for _, name := range t.keys() {
		value := t.params[name]
		var ok bool
		switch name {
		case "c":
			ok = matches(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`, value)
		case "b":
			ok = bitrate(value)
		case "crf":
			f, err := strconv.ParseFloat(value, 64)
			ok = kind == "v" && err == nil && finite(f) && f >= 0
		default:
			ok = encoderOption(name, kind) && validateOptions([]string{"-" + name + ":" + kind, value}, scopeOutput, true) == nil
		}
		if !ok {
			return Invalidf("Invalid %s encoder setting '%s'", kind, name)
		}
	}
	return nil
}

func (t *Track) merged(other *Track) *Track {
	c := t.clone()
	maps.Copy(c.params, other.params)
	c.filters = append(c.filters, other.filters...)
	return &c
}

func validateFilter(expression string) error {
	if strings.TrimSpace(expression) == "" || strings.Contains(expression, "\x00") || strings.Contains(expression, "://") {
		return Invalid("Invalid filter expression")
	}
	return nil
}

func validColor(value string) bool {
	return matches(`^(?:[A-Za-z]+|(?:#|0x)[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?)$`, value)
}

// formatFloat writes a number the way Laravel Rust's Display does: 23 for 23.0, 0.5 for 0.5.
func formatFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func timestamp(v float64) string {
	s := strings.TrimRight(strconv.FormatFloat(v, 'f', 6, 64), "0")
	return strings.TrimSuffix(s, ".")
}

// Timecode parses a timecode such as 01:02:03.125, with up to microsecond precision, into seconds.
func Timecode(s string) (float64, error) {
	if !matches(`^[0-9]{2,}:[0-5][0-9]:[0-5][0-9](?:\.[0-9]{1,6})?$`, s) {
		return 0, Invalid("Expected HH:MM:SS[.ffffff]")
	}
	parts := strings.Split(s, ":")
	var n [3]float64
	for i, p := range parts {
		n[i], _ = strconv.ParseFloat(p, 64)
	}
	seconds := n[0]*3600 + n[1]*60 + n[2]
	if !finite(seconds) {
		return 0, Invalid("Timecode is too large")
	}
	return seconds, nil
}

// Seek says how a clip finds its start point.
type Seek string

const (
	// SeekAccurate starts exactly at the requested time by decoding and discarding the
	// earlier frames (output -ss). The clipped streams must be encoded, not copied.
	SeekAccurate Seek = "accurate"
	// SeekKeyframe seeks the input before opening it (input -ss), which allows stream
	// copying. A copied stream may start at an earlier keyframe.
	SeekKeyframe Seek = "keyframe"
)

// Watermark holds the placement and image edits of an overlay added with
// [Output.Watermark]. [NewWatermark] places the image at its original size in the
// bottom-right corner. Position methods replace the earlier value on their axis, and image
// edits run in the order added.
type Watermark struct {
	x, y    string
	filters []string
	looping bool
	invalid bool
}

// NewWatermark returns a watermark in the bottom-right corner at its original size.
func NewWatermark() *Watermark {
	return &Watermark{x: "main_w-overlay_w", y: "main_h-overlay_h"}
}

// Left places the image margin pixels from the video's left edge.
func (w *Watermark) Left(margin int) *Watermark {
	w.invalid = w.invalid || margin < 0
	w.x = strconv.Itoa(margin)
	return w
}

// Right places the image margin pixels from the video's right edge.
func (w *Watermark) Right(margin int) *Watermark {
	w.invalid = w.invalid || margin < 0
	w.x = "main_w-overlay_w-" + strconv.Itoa(margin)
	return w
}

// Top places the image margin pixels from the video's top edge.
func (w *Watermark) Top(margin int) *Watermark {
	w.invalid = w.invalid || margin < 0
	w.y = strconv.Itoa(margin)
	return w
}

// Bottom places the image margin pixels from the video's bottom edge.
func (w *Watermark) Bottom(margin int) *Watermark {
	w.invalid = w.invalid || margin < 0
	w.y = "main_h-overlay_h-" + strconv.Itoa(margin)
	return w
}

// Center centers the image on both axes. A later edge method overrides the center on its
// own axis.
func (w *Watermark) Center() *Watermark {
	w.x, w.y = "(main_w-overlay_w)/2", "(main_h-overlay_h)/2"
	return w
}

// Size scales the image to width by height pixels. A zero dimension keeps the image's
// aspect ratio; at least one must be positive.
func (w *Watermark) Size(width, height int) *Watermark {
	w.invalid = w.invalid || (width <= 0 && height <= 0) || width < 0 || height < 0
	w.filters = append(w.filters, fmt.Sprintf("scale=%d:%d", auto(width, -1), auto(height, -1)))
	return w
}

func auto(n, fallback int) int {
	if n == 0 {
		return fallback
	}
	return n
}

// Opacity sets the image's opacity from 0, fully transparent, to 1, fully opaque.
func (w *Watermark) Opacity(value float64) *Watermark {
	w.invalid = w.invalid || !(value >= 0 && value <= 1)
	w.filters = append(w.filters, "format=rgba,colorchannelmixer=aa="+formatFloat(value))
	return w
}

// Looping loops an animated GIF for the length of the video. A looping watermark must be a GIF.
func (w *Watermark) Looping(enabled ...bool) *Watermark {
	w.looping = len(enabled) == 0 || enabled[0]
	return w
}

// Grayscale removes the color from the image (hue=s=0).
func (w *Watermark) Grayscale() *Watermark { w.filters = append(w.filters, "hue=s=0"); return w }

// FlipHorizontally mirrors the image left to right (hflip).
func (w *Watermark) FlipHorizontally() *Watermark { w.filters = append(w.filters, "hflip"); return w }

// FlipVertically flips the image upside down (vflip).
func (w *Watermark) FlipVertically() *Watermark { w.filters = append(w.filters, "vflip"); return w }

// Blur applies a Gaussian blur with this sigma in pixels (gblur).
func (w *Watermark) Blur(radius int) *Watermark {
	w.invalid = w.invalid || radius < 0
	w.filters = append(w.filters, "gblur=sigma="+strconv.Itoa(radius))
	return w
}

// Sharpen sharpens the image with a 5x5 unsharp luma matrix of this strength. Negative
// values blur instead.
func (w *Watermark) Sharpen(amount float64) *Watermark {
	w.invalid = w.invalid || !finite(amount)
	w.filters = append(w.filters, "unsharp=5:5:"+formatFloat(amount))
	return w
}

// Crop crops the image to width by height pixels starting at offset x, y from its top-left corner.
func (w *Watermark) Crop(width, height, x, y int) *Watermark {
	w.invalid = w.invalid || width <= 0 || height <= 0 || x < 0 || y < 0
	w.filters = append(w.filters, fmt.Sprintf("crop=%d:%d:%d:%d", width, height, x, y))
	return w
}

// Rotate rotates the image clockwise by degrees, enlarging its canvas to fit and leaving
// the corners transparent.
func (w *Watermark) Rotate(degrees float64) *Watermark {
	w.invalid = w.invalid || !finite(degrees)
	w.filters = append(w.filters, "format=rgba,rotate="+formatFloat(degrees)+"*PI/180:ow=rotw(iw):oh=roth(ih):c=none")
	return w
}
