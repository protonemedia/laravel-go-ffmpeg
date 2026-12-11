package ffmpeg

import (
	"bufio"
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	json "encoding/json/v2"
)

// PlaylistType is the type written to each media playlist of a finite HLS export. Every
// type publishes complete playlists that end with EXT-X-ENDLIST.
type PlaylistType string

// The HLS playlist types. The values match Laravel Rust's queued payloads.
const (
	// PlaylistVOD writes EXT-X-PLAYLIST-TYPE:VOD. The default, and required for merging and
	// parallel composition.
	PlaylistVOD PlaylistType = "Vod"
	// PlaylistEvent writes EXT-X-PLAYLIST-TYPE:EVENT.
	PlaylistEvent PlaylistType = "Event"
	// PlaylistLive omits the EXT-X-PLAYLIST-TYPE tag.
	PlaylistLive PlaylistType = "Live"
)

// Encryption is the AES-128 key policy of an encrypted MPEG-TS HLS export. Every segment
// gets its own random IV. Create one with [RandomKey], [FixedKey] or [RotateKeysEvery].
type Encryption struct {
	fixed *[16]byte
	every int
}

// RandomKey generates one random 16-byte key per save, shared by every variant and audio
// rendition.
func RandomKey() Encryption { return Encryption{} }

// FixedKey uses these 16 raw bytes as the only key.
func FixedKey(key [16]byte) Encryption { return Encryption{fixed: &key} }

// RotateKeysEvery generates a new random key every given number of segments in each
// playlist. Segments at the same position in different playlists share a key. Zero and
// negative counts are rejected.
func RotateKeysEvery(segments int) Encryption { return Encryption{every: max(segments, -1)} }

// String describes the policy without revealing a fixed key.
func (e Encryption) String() string {
	switch {
	case e.fixed != nil:
		return "Fixed([redacted])"
	case e.every != 0:
		return fmt.Sprintf("RotateEvery(%d)", e.every)
	}
	return "Random"
}

// HLSPaths sets custom paths for one variant's or rendition's files, relative to the
// generation directory beside the master. Empty paths keep the generated names. Each path
// must be a plain relative path without . or .. components, keeping the generated file's
// extension.
type HLSPaths struct {
	// Playlist is the path of the media playlist, such as lists/720p/index.m3u8.
	Playlist string `json:"playlist,omitempty"`
	// Segments is the segment path pattern, such as segments/720p/part-%03d.ts, with one %d
	// or %01d to %09d in the basename.
	Segments string `json:"segments,omitempty"`
	// Init is the path of the fMP4 initialization file, such as video/720p/start.mp4. Used
	// only with [HLSExport.FMP4].
	Init string `json:"init,omitempty"`
}

// HLSVariant is one entry in the master playlist: a video quality with optional in-band
// audio, or an audio-only stream. Create one with [NewHLSVariant].
type HLSVariant struct {
	videoSettings, audioSettings Track
	paths                        HLSPaths
	name                         string
	videoCodec, audioCodec       *string
	videoBitrate, audioBitrate   int
	width, height                *int
	videoMap, audioMap           string
	audioGroup, subtitleGroup    *string
	videoFilters, audioFilters   []string
	invalid                      string
}

// NewHLSVariant starts a variant named name with a target video bitrate in bits per
// second. It encodes the first video stream with libx264 and the first audio stream, when
// present, with AAC at 128,000 bits per second. The name is used for the generated files
// and as the master's STABLE-VARIANT-ID: ASCII letters, digits, _ and -, unique, and not
// entry, rendition-* or *-info.
func NewHLSVariant(name string, videoBitrate int) *HLSVariant {
	return &HLSVariant{name: name, videoCodec: new("libx264"), videoBitrate: videoBitrate,
		audioCodec: new("aac"), audioBitrate: 128000, videoMap: "0:v:0", audioMap: "0:a:0?"}
}

// Name returns the variant's name.
func (v *HLSVariant) Name() string { return v.name }

// Paths sets generation-relative paths for this variant's playlist, segments and
// initialization file.
func (v *HLSVariant) Paths(paths HLSPaths) *HLSVariant { v.paths = paths; return v }

// Video selects the video encoder. copy keeps the source video.
func (v *HLSVariant) Video(codec string) *HLSVariant { v.videoCodec = &codec; return v }

// Audio selects the encoder of an in-band audio track.
func (v *HLSVariant) Audio(codec string) *HLSVariant { v.audioCodec = &codec; return v }

// AudioBitrate sets the target in-band audio bitrate in bits per second.
func (v *HLSVariant) AudioBitrate(bitrate int) *HLSVariant { v.audioBitrate = bitrate; return v }

// VideoMap selects the input video stream, 0:v:0 by default, or a [label] output of
// [HLSExport.FilterComplex].
func (v *HLSVariant) VideoMap(spec string) *HLSVariant { v.videoMap = spec; return v }

// AudioMap selects the input audio stream, 0:a:0? by default, or a filter graph label.
func (v *HLSVariant) AudioMap(spec string) *HLSVariant { v.audioMap = spec; return v }

// VideoSettings sets extra video encoder settings. A codec or bitrate set here overrides
// Video and the target bitrate, and a CRF replaces the target bitrate. Its filters run
// after the variant's video filters.
func (v *HLSVariant) VideoSettings(settings *Track) *HLSVariant {
	v.videoSettings = settings.clone()
	return v
}

// AudioSettings sets extra audio encoder settings, applied like [HLSVariant.VideoSettings].
func (v *HLSVariant) AudioSettings(settings *Track) *HLSVariant {
	v.audioSettings = settings.clone()
	return v
}

// CRF sets the video encoder's constant rate factor.
func (v *HLSVariant) CRF(value float64) *HLSVariant { v.videoSettings.CRF(value); return v }

// Preset sets the video encoder's preset.
func (v *HLSVariant) Preset(value string) *HLSVariant { v.videoSettings.Preset(value); return v }

// VideoFilter appends a video filter for this variant, applied after the export-wide filters.
func (v *HLSVariant) VideoFilter(expression string) *HLSVariant {
	v.flushScale()
	v.videoFilters = append(v.videoFilters, expression)
	return v
}

// AudioFilter appends an audio filter for this variant.
func (v *HLSVariant) AudioFilter(expression string) *HLSVariant {
	v.audioFilters = append(v.audioFilters, expression)
	return v
}

// Geometry applies [Output] geometry methods in call order, between the export-wide filters
// and the final watermark, as in v.Geometry(func(o *ffmpeg.Output) *ffmpeg.Output {
// return o.Cover(640, 360) }). An invalid setting fails the export.
func (v *HLSVariant) Geometry(configure func(*Output) *Output) *HLSVariant {
	v.flushScale()
	var list filterList
	list.geometry(configure)
	if list.invalid != "" && v.invalid == "" {
		v.invalid = list.invalid
	}
	v.videoFilters = append(v.videoFilters, list.entries...)
	return v
}

func (v *HLSVariant) scaleFilter() string {
	switch {
	case v.width != nil && v.height != nil:
		return fmt.Sprintf("scale=%d:%d", *v.width, *v.height)
	case v.width != nil:
		return fmt.Sprintf("scale=w=%d:h=-2:reset_sar=1", *v.width)
	case v.height != nil:
		return fmt.Sprintf("scale=w=-2:h=%d:reset_sar=1", *v.height)
	}
	return ""
}

func (v *HLSVariant) flushScale() {
	if filter := v.scaleFilter(); filter != "" {
		v.videoFilters = append(v.videoFilters, filter)
		v.width, v.height = nil, nil
	}
}

func (v *HLSVariant) scaleTo(width, height *int) *HLSVariant {
	v.flushScale()
	v.width, v.height = width, height
	return v
}

// Resize scales the video to exactly width by height pixels. An earlier scale call stays in
// the filter chain before this one.
func (v *HLSVariant) Resize(width, height int) *HLSVariant { return v.scaleTo(&width, &height) }

// Width scales the video to width pixels, keeping the aspect ratio with an even height and
// square pixels.
func (v *HLSVariant) Width(width int) *HLSVariant { return v.scaleTo(&width, nil) }

// Height scales the video to height pixels, keeping the aspect ratio with an even width and
// square pixels.
func (v *HLSVariant) Height(height int) *HLSVariant { return v.scaleTo(nil, &height) }

// AudioGroup plays audio from the named rendition group, written as the master's AUDIO
// attribute, and drops this variant's in-band audio.
func (v *HLSVariant) AudioGroup(group string) *HLSVariant {
	v.audioGroup, v.audioCodec = &group, nil
	return v
}

// SubtitleGroup offers subtitles from the named rendition group, written as the master's
// SUBTITLES attribute.
func (v *HLSVariant) SubtitleGroup(group string) *HLSVariant { v.subtitleGroup = &group; return v }

// VideoOnly leaves audio out of this variant's segments.
func (v *HLSVariant) VideoOnly() *HLSVariant { v.audioCodec = nil; return v }

// AudioOnly drops the video and requires the first audio stream, replacing the audio map
// with 0:a:0.
func (v *HLSVariant) AudioOnly() *HLSVariant {
	v.videoCodec, v.audioMap = nil, "0:a:0"
	return v
}

// Rendition is an alternate audio or subtitle track, listed in the master with
// EXT-X-MEDIA and offered to every variant that references its group. Create one with
// [AudioRendition] or [SubtitleRendition].
type Rendition struct {
	paths      HLSPaths
	subtitles  bool
	group      string
	name       string
	spec       string
	language   string
	isDefault  bool
	autoselect bool
	forced     bool
	channels   *string
	bitrate    int
}

// AudioRendition creates an audio rendition of the stream map in group, displayed as name,
// encoded with AAC at 128,000 bits per second. It is autoselectable and not the default.
func AudioRendition(group, name, spec string) *Rendition {
	return &Rendition{group: group, name: name, spec: spec, autoselect: true, bitrate: 128000}
}

// SubtitleRendition creates a subtitle rendition, converted to one WebVTT segment spanning
// the presentation. It is autoselectable and neither the default nor forced.
func SubtitleRendition(group, name, spec string) *Rendition {
	r := AudioRendition(group, name, spec)
	r.subtitles = true
	return r
}

// Paths sets generation-relative paths for this rendition.
func (r *Rendition) Paths(paths HLSPaths) *Rendition { r.paths = paths; return r }

// Language sets the LANGUAGE attribute, such as en.
func (r *Rendition) Language(language string) *Rendition { r.language = language; return r }

// Default writes DEFAULT=YES. A group may have one default rendition, which must also be
// autoselectable.
func (r *Rendition) Default(enable ...bool) *Rendition { r.isDefault = enabled(enable); return r }

// Autoselect sets AUTOSELECT, which is YES by default.
func (r *Rendition) Autoselect(enable ...bool) *Rendition { r.autoselect = enabled(enable); return r }

// Forced writes FORCED=YES on a subtitle rendition. Audio renditions omit the attribute.
func (r *Rendition) Forced(enable ...bool) *Rendition { r.forced = enabled(enable); return r }

// Channels sets the CHANNELS attribute, such as 2 or 6, using ASCII letters, digits and /.
// It labels the playlist without changing the encoded channel count.
func (r *Rendition) Channels(value string) *Rendition { r.channels = &value; return r }

// AudioBitrate sets the target bitrate of an audio rendition in bits per second.
func (r *Rendition) AudioBitrate(bitrate int) *Rendition { r.bitrate = bitrate; return r }

// IsAudio reports whether this is an audio rendition rather than subtitles.
func (r *Rendition) IsAudio() bool { return !r.subtitles }

func (r *Rendition) kind() string {
	if r.subtitles {
		return "SUBTITLES"
	}
	return "AUDIO"
}

func yesNo(v bool) string {
	if v {
		return "YES"
	}
	return "NO"
}

func (r *Rendition) tag(uri string) string {
	line := fmt.Sprintf(`#EXT-X-MEDIA:TYPE=%s,GROUP-ID="%s",NAME="%s",DEFAULT=%s,AUTOSELECT=%s`,
		r.kind(), r.group, r.name, yesNo(r.isDefault), yesNo(r.autoselect))
	if r.language != "" {
		line += fmt.Sprintf(`,LANGUAGE="%s"`, r.language)
	}
	if r.channels != nil {
		line += fmt.Sprintf(`,CHANNELS="%s"`, *r.channels)
	}
	if r.subtitles {
		line += ",FORCED=" + yesNo(r.forced)
	}
	return line + fmt.Sprintf(`,URI="%s"`, uri)
}

type hlsMark struct {
	image *Media
	mark  Watermark
}

// HLSExport builds a finite, adaptive HLS export with a master playlist, variants and
// optional alternate renditions. [Media.HLS] creates it.
type HLSExport struct {
	hook       func(text, destination, variant string) (string, error)
	media      *Media
	inputs     []*Media
	seconds    float64
	variants   []*HLSVariant
	renditions []*Rendition
	encryption *Encryption
	fragmented bool
	twoPass    bool
	clip       *[2]float64
	graph      *string
	marks      []hlsMark
	filters    []string
	kind       PlaylistType
}

// HLS starts a finite HLS export with the given target segment duration in seconds, passed
// to FFmpeg as -hls_time. Saving accepts 0.1 to 3,600 seconds.
func (m *Media) HLS(segmentSeconds float64) *HLSExport {
	return &HLSExport{media: m, seconds: segmentSeconds, kind: PlaylistVOD}
}

// PlaylistUsing changes each finalized playlist before publication. The hook receives the
// playlist text, its destination path and the variant name, empty for the master, and may
// only add comments or non-resource metadata such as EXT-X-START or EXT-X-SESSION-DATA.
func (h *HLSExport) PlaylistUsing(hook func(text, destination, variant string) (string, error)) *HLSExport {
	h.hook = hook
	return h
}

// Variant adds a variant to the master playlist. At least one is required.
func (h *HLSExport) Variant(variant *HLSVariant) *HLSExport {
	h.variants = append(h.variants, variant)
	return h
}

// Rendition adds an alternate audio or subtitle rendition, which variants reference through
// its group.
func (h *HLSExport) Rendition(rendition *Rendition) *HLSExport {
	h.renditions = append(h.renditions, rendition)
	return h
}

// AddInput adds another input. The first added input is index 1 in stream maps.
func (h *HLSExport) AddInput(input *Media) *HLSExport {
	h.inputs = append(h.inputs, input)
	return h
}

// Watermark overlays a standalone PNG, JPEG or GIF image on every variant, after the
// variant's filters and scaling. Watermarks require every variant to encode video and can't
// be combined with added inputs or [HLSExport.FilterComplex].
func (h *HLSExport) Watermark(image *Media, mark *Watermark) *HLSExport {
	h.marks = append(h.marks, hlsMark{image, *mark})
	return h
}

// VideoFilter adds a video filter that runs in every variant before the variant's own filters.
func (h *HLSExport) VideoFilter(expression string) *HLSExport {
	h.filters = append(h.filters, expression)
	return h
}

// FilterComplex sets a -filter_complex graph whose [label] outputs variants select as
// maps. Each variant's command sends the labels that only other variants map to null sinks.
func (h *HLSExport) FilterComplex(expression string) *HLSExport { h.graph = &expression; return h }

// Clip encodes duration seconds starting at start seconds, passed as -ss and -t after the
// inputs. It requires a nonnegative start and a positive duration.
func (h *HLSExport) Clip(start, duration float64) *HLSExport {
	h.clip = &[2]float64{start, duration}
	return h
}

// Encrypt encrypts MPEG-TS segments with AES-128 using the key policy. It isn't available
// with [HLSExport.FMP4] or subtitle renditions.
func (h *HLSExport) Encrypt(encryption Encryption) *HLSExport { h.encryption = &encryption; return h }

// FMP4 packages segments as fragmented MP4 (.m4s) with an initialization file per playlist
// instead of MPEG-TS, and writes EXT-X-VERSION:7 in the master.
func (h *HLSExport) FMP4() *HLSExport { h.fragmented = true; return h }

// TwoPass encodes the video of each variant in two passes. Every video variant then needs a
// target bitrate, not a CRF or copy.
func (h *HLSExport) TwoPass() *HLSExport { h.twoPass = true; return h }

// PlaylistType sets the type of every media playlist. Defaults to [PlaylistVOD].
func (h *HLSExport) PlaylistType(kind PlaylistType) *HLSExport { h.kind = kind; return h }

func (h *HLSExport) validate() error {
	if err := validateSegment(h.seconds); err != nil {
		return err
	}
	if len(h.variants) == 0 {
		return Invalid("HLS requires at least one variant")
	}
	if !slices.Contains([]PlaylistType{PlaylistVOD, PlaylistEvent, PlaylistLive}, h.kind) {
		return Invalid("Unknown HLS playlist type")
	}
	if h.encryption != nil && (h.fragmented || h.encryption.every < 0) {
		return Invalid("Invalid HLS encryption settings")
	}
	if h.encryption != nil && slices.ContainsFunc(h.renditions, func(r *Rendition) bool { return r.subtitles }) {
		return Invalid("Encrypted HLS does not support alternate subtitles")
	}
	if c := h.clip; c != nil && (c[0] < 0 || c[1] <= 0 || !finite(c[0]) || !finite(c[1])) {
		return Invalid("Invalid HLS clip")
	}
	if len(h.marks) > 0 && (len(h.inputs) > 0 || h.graph != nil ||
		slices.ContainsFunc(h.marks, func(m hlsMark) bool { return m.mark.invalid }) ||
		slices.ContainsFunc(h.variants, func(v *HLSVariant) bool { return v.videoCodec == nil || *v.videoCodec == "copy" })) {
		return Invalid("HLS watermarks require encoded video, a primary input and standalone images")
	}
	if h.graph != nil {
		if err := validateFilter(*h.graph); err != nil {
			return err
		}
	}
	for _, f := range h.filters {
		if err := validateFilter(f); err != nil {
			return err
		}
	}
	identities, defaults := map[[3]string]bool{}, map[[2]string]bool{}
	for _, r := range h.renditions {
		identity := [3]string{r.kind(), r.group, r.name}
		bad := !nameOK(r.group) || r.name == "" ||
			strings.ContainsFunc(r.name, func(c rune) bool { return unicode.IsControl(c) || c == '"' || c == '\\' }) ||
			(r.language != "" && !nameOK(r.language)) ||
			(r.channels != nil && !matches(`^[A-Za-z0-9/]+$`, *r.channels)) || identities[identity] ||
			(r.isDefault && (!r.autoselect || defaults[[2]string{r.kind(), r.group}]))
		if bad {
			return Invalid("Invalid or duplicate rendition attributes")
		}
		identities[identity] = true
		if r.isDefault {
			defaults[[2]string{r.kind(), r.group}] = true
		}
	}
	names := map[string]bool{}
	for _, v := range h.variants {
		if v.invalid != "" {
			return Invalid(v.invalid)
		}
		for _, f := range slices.Concat(v.videoFilters, v.audioFilters) {
			if err := validateFilter(f); err != nil {
				return err
			}
		}
		if !nameOK(v.name) || names[v.name] || strings.HasPrefix(v.name, "rendition-") || v.name == "entry" ||
			strings.HasSuffix(v.name, "-info") || (v.videoCodec == nil && v.audioCodec == nil) ||
			(v.width != nil && *v.width <= 0) || (v.height != nil && *v.height <= 0) ||
			(v.videoCodec != nil && *v.videoCodec != "copy" && v.videoBitrate <= 0) ||
			(v.audioGroup != nil && v.audioCodec != nil) {
			return Invalid("Invalid or duplicate HLS variant")
		}
		names[v.name] = true
		for _, ref := range []struct {
			subtitles bool
			group     *string
		}{{false, v.audioGroup}, {true, v.subtitleGroup}} {
			if ref.group != nil && !slices.ContainsFunc(h.renditions, func(r *Rendition) bool {
				return r.subtitles == ref.subtitles && r.group == *ref.group
			}) {
				return Invalid("HLS variant references an unknown rendition group")
			}
		}
	}
	return nil
}

func (h *HLSExport) inputArgs(inspect bool) ([]string, error) {
	get := func(m *Media, i int) ([]string, error) {
		if inspect {
			return m.InspectInputArgs(i)
		}
		return m.InputArgs()
	}
	args, err := get(h.media, 0)
	if err != nil {
		return nil, err
	}
	for i, input := range h.inputs {
		more, err := get(input, i+1)
		if err != nil {
			return nil, err
		}
		args = append(args, more...)
	}
	for i, m := range h.marks {
		if m.mark.looping {
			args = append(args, "-stream_loop", "-1")
		}
		more, err := get(m.image, len(h.inputs)+1+i)
		if err != nil {
			return nil, err
		}
		args = append(args, more...)
	}
	if c := h.clip; c != nil {
		args = append(args, "-ss", formatFloat(c[0]), "-t", formatFloat(c[1]))
	}
	return args, nil
}

func (h *HLSExport) commands(v *HLSVariant, dir string, inspect bool) ([][]string, error) {
	name := v.name
	var commands [][]string
	args, err := h.inputArgs(inspect)
	if err != nil {
		return nil, err
	}
	videoEncoder, err := encoderTrack(v.videoCodec, v.videoBitrate, &v.videoSettings, "v", h.clip != nil)
	if err != nil {
		return nil, err
	}
	audioEncoder, err := encoderTrack(v.audioCodec, v.audioBitrate, &v.audioSettings, "a", h.clip != nil)
	if err != nil {
		return nil, err
	}
	var graph []string
	if h.graph != nil {
		graph = append(graph, strings.TrimRight(*h.graph, ";"))
	}
	filters := slices.Concat(h.filters, v.videoFilters, v.videoSettings.filters)
	if f := v.scaleFilter(); f != "" {
		filters = append(filters, f)
	}
	video, audio := v.videoMap, v.audioMap
	if h.graph != nil {
		used := map[string]bool{}
		for _, other := range h.variants {
			for _, pair := range [][2]string{{other.videoMap, "nullsink"}, {other.audioMap, "anullsink"}} {
				spec := pair[0]
				if strings.HasPrefix(spec, "[") && spec != video && spec != audio && !used[spec] {
					used[spec] = true
					graph = append(graph, spec+pair[1])
				}
			}
		}
	}
	if v.videoCodec != nil && len(h.marks) > 0 {
		first := "null"
		if len(filters) > 0 {
			first = strings.Join(filters, ",")
		}
		graph = append(graph, "[0:V:0]"+first+"[hlsmain0]")
		filters = nil
		for i, m := range h.marks {
			image := "format=rgba"
			if len(m.mark.filters) > 0 {
				image = strings.Join(m.mark.filters, ",")
			}
			graph = append(graph, fmt.Sprintf("[%d:v:0]%s[hlsmark%d]", i+1, image, i),
				fmt.Sprintf("[hlsmain%d][hlsmark%d]overlay=x=%s:y=%s:eof_action=repeat:repeatlast=1:shortest=%s[hlsmain%d]",
					i, i, m.mark.x, m.mark.y, boolDigit(m.mark.looping), i+1))
		}
		video = fmt.Sprintf("[hlsmain%d]", len(h.marks))
	} else if strings.HasPrefix(video, "[") && len(filters) > 0 {
		graph = append(graph, video+strings.Join(filters, ",")+"[hlsv]")
		filters, video = nil, "[hlsv]"
	}
	audioFilters := slices.Concat(v.audioFilters, v.audioSettings.filters)
	if strings.HasPrefix(audio, "[") && len(audioFilters) > 0 {
		graph = append(graph, audio+strings.Join(audioFilters, ",")+"[hlsa]")
		audioFilters, audio = nil, "[hlsa]"
	}
	if len(graph) > 0 {
		args = append(args, "-filter_complex", strings.Join(graph, ";"))
	}
	if t := videoEncoder; t != nil {
		codec := t.params["c"]
		_, pixFmt := t.params["pix_fmt"]
		args = append(args, "-map", video)
		args = t.appendParams(args, "v", codec == "libx264" && !pixFmt)
		if codec != "copy" {
			args = keyframes(args, "-force_key_frames", h.seconds)
			if len(filters) > 0 {
				args = append(args, "-vf", strings.Join(filters, ","))
			}
			if codec == "libx265" {
				args = append(args, "-tag:v", "hvc1")
			}
		} else if len(v.videoFilters) > 0 || v.width != nil || v.height != nil {
			return nil, Invalid("Copied HLS video cannot be filtered")
		}
	}
	if t := audioEncoder; t != nil {
		args = append(args, "-map", audio)
		args = t.appendParams(args, "a", false)
		if len(audioFilters) > 0 {
			args = append(args, "-af", strings.Join(audioFilters, ","))
		}
	}
	if h.twoPass && v.videoCodec != nil {
		if t := videoEncoder; t != nil {
			if _, crf := t.params["crf"]; t.params["c"] == "copy" || crf {
				return nil, Invalid("Two-pass HLS needs a video encoder")
			}
		}
		args = append(args, "-passlogfile", filepath.Join(dir, name+"-pass"))
		first := append(slices.Clone(args), "-pass:v", "1", "-f", "null", "-")
		commands = append(commands, first)
		args = append(args, "-pass:v", "2")
	}
	args = append(args, "-f", "hls", "-hls_time", formatFloat(h.seconds), "-hls_list_size", "0")
	switch h.kind {
	case PlaylistVOD:
		args = append(args, "-hls_playlist_type", "vod")
	case PlaylistEvent:
		args = append(args, "-hls_playlist_type", "event")
	}
	ext := "ts"
	if h.fragmented {
		ext = "m4s"
		args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", name+"-init.mp4")
	}
	args = append(args, "-hls_segment_filename", filepath.Join(dir, fmt.Sprintf("%s-%%06d.%s", name, ext)),
		"-master_pl_name", name+"-info.m3u8", filepath.Join(dir, name+".m3u8"))
	return append(commands, args), nil
}

func (h *HLSExport) audioVariant(r *Rendition, name string) *HLSVariant {
	v := NewHLSVariant(name, 0).AudioOnly()
	v.audioMap, v.audioBitrate = r.spec, r.bitrate
	return v
}

func (h *HLSExport) subtitleCommand(r *Rendition, file string, inspect bool) ([]string, error) {
	args, err := h.inputArgs(inspect)
	if err != nil {
		return nil, err
	}
	return append(args, "-map", r.spec, "-c:s", "webvtt", "-f", "webvtt", file), nil
}

// Inspect compiles the FFmpeg commands without opening inputs, creating files or generating
// encryption keys. Paths start with [workspace].
func (h *HLSExport) Inspect() ([][]string, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	const root = "[workspace]"
	var commands [][]string
	for _, v := range h.variants {
		more, err := h.commands(v, root, true)
		if err != nil {
			return nil, err
		}
		commands = append(commands, more...)
	}
	for i, r := range h.renditions {
		name := fmt.Sprintf("rendition-%d", i)
		if r.IsAudio() {
			more, err := h.commands(h.audioVariant(r, name), root, true)
			if err != nil {
				return nil, err
			}
			commands = append(commands, more...)
		} else {
			cmd, err := h.subtitleCommand(r, filepath.Join(root, name+".vtt"), true)
			if err != nil {
				return nil, err
			}
			commands = append(commands, cmd)
		}
	}
	for i := range commands {
		commands[i] = h.media.Engine.RedactArgs(commands[i])
	}
	return commands, nil
}

type encodeProgress struct {
	duration    float64
	pass, total int
}

func (p *encodeProgress) run(engine *Engine, args []string) error {
	p.pass++
	_, err := engine.runPass(args, PhaseEncoding, p.duration, p.pass, p.total)
	return err
}

type hlsStats struct {
	startTime     float64
	codecs        []string
	hasCodecs     bool
	peak, average uint64
	duration      float64
	attrs         []string
}

func ratio(text any, separator string) (float64, bool) {
	s, _ := text.(string)
	a, b, ok := strings.Cut(s, separator)
	x, errA := strconv.ParseFloat(a, 64)
	y, errB := strconv.ParseFloat(b, 64)
	v := x / y
	return v, ok && errA == nil && errB == nil && finite(v) && v > 0
}

func (h *HLSExport) encode(v *HLSVariant, dir string, keys map[int][16]byte, progress *encodeProgress) (*hlsStats, error) {
	commands, err := h.commands(v, dir, false)
	if err != nil {
		return nil, err
	}
	for _, args := range commands {
		if err := progress.run(h.media.Engine, args); err != nil {
			return nil, err
		}
	}
	name := v.name
	playlist := filepath.Join(dir, name+".m3u8")
	info := filepath.Join(dir, name+"-info.m3u8")
	infoText, err := readPlaylist(info)
	if err != nil {
		return nil, err
	}
	header := ""
	for _, line := range textLines(infoText) {
		if rest, ok := strings.CutPrefix(line, "#EXT-X-STREAM-INF:"); ok {
			header = rest
			break
		}
	}
	if err := os.Remove(info); err != nil {
		return nil, ioError(err)
	}
	if h.twoPass {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, ioError(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), name+"-pass-") {
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
					return nil, ioError(err)
				}
			}
		}
	}
	stats, err := playlistStats(playlist, h.fragmented, h.kind)
	if err != nil {
		return nil, err
	}
	if stats.attrs, err = streamAttributes(header); err != nil {
		return nil, err
	}
	out, err := h.media.Engine.RunProbe("-v", "error", "-show_streams", "-show_data", "-of", "json",
		"-protocol_whitelist", "file,crypto", "-i", playlist)
	if err != nil {
		return nil, err
	}
	var probe struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out.Stdout, &probe); err != nil {
		return nil, &Error{Kind: ErrJSON, Err: err}
	}
	if probe.Streams == nil {
		return nil, Invalid("Could not verify HLS streams")
	}
	for _, a := range stats.attrs {
		if value, ok := strings.CutPrefix(a, "CODECS="); ok {
			stats.codecs, stats.hasCodecs = strings.Split(strings.Trim(value, `"`), ","), true
		}
	}
	stats.attrs = slices.DeleteFunc(stats.attrs, func(a string) bool { return strings.HasPrefix(a, "CODECS=") })
	if !stats.hasCodecs {
		stats.hasCodecs = true
		for _, s := range probe.Streams {
			if s["codec_type"] != "video" && s["codec_type"] != "audio" {
				continue
			}
			id, ok := codecIdentifier(s)
			if !ok {
				stats.codecs, stats.hasCodecs = nil, false
				break
			}
			stats.codecs = append(stats.codecs, id)
		}
	}
	var videoStream map[string]any
	hasAudio := false
	for _, s := range probe.Streams {
		if s["codec_type"] == "video" && videoStream == nil {
			videoStream = s
		}
		hasAudio = hasAudio || s["codec_type"] == "audio"
	}
	if (v.videoCodec != nil) != (videoStream != nil) || (v.audioCodec == nil && hasAudio) {
		return nil, Invalid("The HLS output contains unexpected tracks")
	}
	if s := videoStream; s != nil {
		width, _ := s["width"].(float64)
		height, _ := s["height"].(float64)
		sar, ok := ratio(s["sample_aspect_ratio"], ":")
		if !ok {
			sar = 1
		}
		stats.attrs = slices.DeleteFunc(stats.attrs, func(a string) bool {
			return strings.HasPrefix(a, "RESOLUTION=") || strings.HasPrefix(a, "FRAME-RATE=")
		})
		stats.attrs = append(stats.attrs, fmt.Sprintf("RESOLUTION=%.0fx%.0f", width*max(sar, 1), height/min(sar, 1)))
		if rate, ok := ratio(s["avg_frame_rate"], "/"); ok {
			stats.attrs = append(stats.attrs, fmt.Sprintf("FRAME-RATE=%.3f", rate))
		}
		start, _ := s["start_time"].(string)
		stats.startTime, _ = strconv.ParseFloat(start, 64)
	}
	if h.encryption != nil {
		if err := encryptPlaylist(playlist, *h.encryption, keys); err != nil {
			return nil, err
		}
	}
	return stats, nil
}

// Save encodes, validates and publishes the presentation. The master goes to target, which
// needs an .m3u8 extension, and every other file, including any keys, goes to a new media-*
// directory beside it. The result's Artifacts describe each published file.
func (h *HLSExport) Save(target string) (*ExportResult, error) { return h.saveTo(target, "", nil) }

// SaveWithPrivateKeys keeps the AES keys in a new keys-* directory below keyDirectory and
// writes the URL that url returns for each key into the playlists. url receives the key's
// path, the playlist's variant name and the key's rotation number. The result lists the key
// paths too, so the application can keep or remove the whole generation.
func (h *HLSExport) SaveWithPrivateKeys(target, keyDirectory string, url func(key, variant string, rotation int) (string, error)) (*ExportResult, error) {
	if h.encryption == nil {
		return nil, Invalid("Private key storage requires HLS encryption")
	}
	return h.saveTo(target, keyDirectory, url)
}

func (h *HLSExport) saveTo(target, keyDirectory string, keyURL func(string, string, int) (string, error)) (*ExportResult, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	engine := h.media.Engine
	if err := engine.reportPhase(PhaseStaging); err != nil {
		return nil, err
	}
	b, err := newBundle(h.media, target, "m3u8")
	if err != nil {
		return nil, err
	}
	defer b.close()
	if err := engine.reportPhase(PhaseProbing); err != nil {
		return nil, err
	}
	for _, m := range h.marks {
		probe, err := m.image.Probe()
		if err != nil {
			return nil, err
		}
		stream, _ := probe.Video()
		codec, _ := stream.Codec()
		format, _ := probe.Get("format.format_name")
		kind, _ := format.(string)
		gif := kind == "gif" && codec == "gif"
		if len(probe.Streams()) != 1 || !(gif || listed("png_pipe jpeg_pipe image2", kind) && (codec == "png" || codec == "mjpeg")) || (m.mark.looping && !gif) {
			return nil, Invalid("Watermarks require a standalone PNG, JPEG or GIF")
		}
	}
	dir := b.stage()
	keys := map[int][16]byte{}
	extra := 0
	if h.twoPass {
		for _, v := range h.variants {
			if v.videoCodec != nil {
				extra++
			}
		}
	}
	altered := slices.ContainsFunc(h.filters, changesDuration)
	for _, v := range h.variants {
		altered = altered || slices.ContainsFunc(slices.Concat(v.videoFilters, v.audioFilters, v.videoSettings.filters, v.audioSettings.filters), changesDuration)
	}
	progress := &encodeProgress{total: len(h.variants) + len(h.renditions) + extra}
	if h.graph == nil && !altered {
		if progress.duration, err = streamingDuration(h.media, h.inputs, h.clip); err != nil {
			return nil, err
		}
	}
	stats := make([]*hlsStats, len(h.variants))
	for i, v := range h.variants {
		if stats[i], err = h.encode(v, dir, keys, progress); err != nil {
			return nil, err
		}
	}
	duration := stats[0].duration
	version := 3
	if h.fragmented {
		version = 7
	}
	var master strings.Builder
	fmt.Fprintf(&master, "#EXTM3U\n#EXT-X-VERSION:%d\n", version)
	overhead := map[[2]string][2]uint64{}
	audioCodecs := map[string]map[string]bool{}
	for i, r := range h.renditions {
		name := fmt.Sprintf("rendition-%d", i)
		var peak, average uint64
		if r.IsAudio() {
			s, err := h.encode(h.audioVariant(r, name), dir, keys, progress)
			if err != nil {
				return nil, err
			}
			group, seen := audioCodecs[r.group]
			if !seen {
				group = map[string]bool{}
			}
			if group != nil && s.hasCodecs {
				for _, c := range s.codecs {
					group[c] = true
				}
			} else {
				group = nil
			}
			audioCodecs[r.group] = group
			peak, average = s.peak, s.average
		} else {
			file := filepath.Join(dir, name+".vtt")
			args, err := h.subtitleCommand(r, file, false)
			if err != nil {
				return nil, err
			}
			if err := progress.run(engine, args); err != nil {
				return nil, err
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, ioError(err)
			}
			_, rest, ok := strings.Cut(string(data), "\n")
			if !ok {
				return nil, Invalid("Invalid WebVTT output")
			}
			timestamp := int64(math.Round(stats[0].startTime * 90_000))
			vtt := fmt.Sprintf("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:%d\n%s", timestamp, rest)
			if err := os.WriteFile(file, []byte(vtt), 0o600); err != nil {
				return nil, ioError(err)
			}
			list := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%s\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:%.6f,\n%s.vtt\n#EXT-X-ENDLIST\n",
				formatFloat(max(math.Ceil(duration), 1)), duration, name)
			if err := os.WriteFile(filepath.Join(dir, name+".m3u8"), []byte(list), 0o600); err != nil {
				return nil, ioError(err)
			}
			rate := uint64(math.Ceil(float64(len(vtt)) * 8 / duration))
			peak, average = rate, rate
		}
		key := [2]string{r.kind(), r.group}
		limit := overhead[key]
		overhead[key] = [2]uint64{max(limit[0], peak), max(limit[1], average)}
		master.WriteString(r.tag(name+".m3u8") + "\n")
	}
	if err := engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	for i, v := range h.variants {
		s := stats[i]
		peak, average := s.peak, s.average
		groups := fmt.Sprintf(`,STABLE-VARIANT-ID="%s"`, v.name)
		for _, ref := range []struct {
			kind  string
			group *string
		}{{"AUDIO", v.audioGroup}, {"SUBTITLES", v.subtitleGroup}} {
			if ref.group != nil {
				extra := overhead[[2]string{ref.kind, *ref.group}]
				peak += extra[0]
				average += extra[1]
				groups += fmt.Sprintf(`,%s="%s"`, ref.kind, *ref.group)
			}
		}
		var codecSet map[string]bool
		if s.hasCodecs {
			codecSet = map[string]bool{}
			for _, c := range s.codecs {
				codecSet[c] = true
			}
		}
		if v.audioGroup != nil {
			if extra := audioCodecs[*v.audioGroup]; codecSet != nil && extra != nil {
				maps.Copy(codecSet, extra)
			} else {
				codecSet = nil
			}
		}
		attrs := s.attrs
		if len(codecSet) > 0 {
			attrs = append(attrs, `CODECS="`+strings.Join(slices.Sorted(maps.Keys(codecSet)), ",")+`"`)
		}
		for _, a := range attrs {
			groups += "," + a
		}
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d%s\n%s.m3u8\n", peak, average, groups, v.name)
	}
	entry := filepath.Join(dir, "entry.m3u8")
	if err := os.WriteFile(entry, []byte(master.String()), 0o600); err != nil {
		return nil, ioError(err)
	}
	presentation, err := OpenPresentation(entry)
	if err != nil {
		return nil, err
	}
	resources := presentation.Files()
	all, err := filesIn(dir)
	if err != nil {
		return nil, err
	}
	if len(all) != len(resources) {
		return nil, Invalid("Unexpected generated HLS artifacts")
	}
	layouts := map[string]HLSPaths{}
	for _, v := range h.variants {
		layouts[v.name] = v.paths
	}
	for i, r := range h.renditions {
		layouts[fmt.Sprintf("rendition-%d", i)] = r.paths
	}
	layout := filepath.Join(dir, "layout")
	if err := os.Mkdir(layout, 0o700); err != nil {
		return nil, ioError(err)
	}
	destinations, seen := map[string]string{}, map[string]bool{}
	for _, r := range resources {
		name, err := layoutName(r.ID, layouts, h.fragmented)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, Invalid("HLS output paths collide")
		}
		seen[name] = true
		destinations[r.ID] = name
	}
	private := ""
	var privateFiles []string
	if keyURL != nil {
		if err := os.MkdirAll(keyDirectory, 0o755); err != nil {
			return nil, ioError(err)
		}
		if private, err = os.MkdirTemp(keyDirectory, "keys-"); err != nil {
			return nil, ioError(err)
		}
		defer func() {
			if !b.kept {
				os.RemoveAll(private)
			}
		}()
		for _, r := range resources {
			if r.Kind == ResourceKey {
				destination := filepath.Join(private, r.ID)
				if err := b.workspace.Publish(filepath.Join(dir, r.ID), destination); err != nil {
					return nil, err
				}
				privateFiles = append(privateFiles, destination)
			}
		}
	}
	var children []string
	for _, r := range resources {
		if private != "" && r.Kind == ResourceKey {
			continue
		}
		name := destinations[r.ID]
		file := filepath.Join(layout, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return nil, ioError(err)
		}
		if r.Kind == ResourcePlaylist {
			isEntry := r.ID == "entry.m3u8"
			variant := strings.TrimSuffix(r.ID, ".m3u8")
			keyURLs := map[string]string{}
			text, err := presentation.Render(r.ID, func(ref MediaResource) (string, error) {
				if ref.Kind == ResourceKey && keyURL != nil {
					if u, ok := keyURLs[ref.ID]; ok {
						return u, nil
					}
					number, ok := strings.CutPrefix(strings.TrimSuffix(ref.ID, ".key"), "key-")
					rotation, err := strconv.Atoi(number)
					if !ok || err != nil {
						return "", Invalid("Invalid generated HLS key name")
					}
					u, err := keyURL(filepath.Join(private, ref.ID), variant, rotation)
					if err != nil {
						return "", err
					}
					if slices.Contains(slices.Collect(maps.Values(keyURLs)), u) {
						return "", Invalid("Rotated keys must resolve to distinct URLs")
					}
					keyURLs[ref.ID] = u
					return u, nil
				}
				return relativeURL(name, destinations[ref.ID]), nil
			})
			if err != nil {
				return nil, err
			}
			destination := filepath.Join(b.assets, filepath.FromSlash(name))
			if isEntry {
				if text, err = prefixURIs(text, b.namespace()); err != nil {
					return nil, err
				}
				destination, variant = target, ""
			}
			if h.hook != nil {
				modified, err := h.hook(text, destination, variant)
				if err != nil {
					return nil, err
				}
				if text, err = validCustomPlaylist(text, modified); err != nil {
					return nil, err
				}
			}
			if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
				return nil, ioError(err)
			}
		} else if err := os.Link(filepath.Join(dir, r.ID), file); err != nil {
			return nil, ioError(err)
		}
		if r.ID != "entry.m3u8" {
			children = append(children, file)
		}
	}
	artifacts, err := mapArtifacts(presentation, func(id string, kind ResourceKind) (string, uint64, bool, error) {
		location := filepath.Join(b.assets, filepath.FromSlash(destinations[id]))
		staged := filepath.Join(layout, filepath.FromSlash(destinations[id]))
		switch {
		case kind == ResourceKey && private != "":
			location, staged = filepath.Join(private, id), filepath.Join(private, id)
		case id == presentation.Entry():
			location = target
		}
		info, err := os.Stat(staged)
		if err != nil {
			return "", 0, false, ioError(err)
		}
		return location, uint64(info.Size()), true, nil
	})
	if err != nil {
		return nil, err
	}
	result, err := b.publish(filepath.Join(layout, "entry.m3u8"), children)
	if err != nil {
		return nil, err
	}
	result.Files = append(result.Files, privateFiles...)
	result.Artifacts = artifacts
	return result, nil
}

func playlistStats(file string, fragmented bool, kind PlaylistType) (*hlsStats, error) {
	text, err := readPlaylist(file)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(file)
	lines := textLines(text)
	name := strings.TrimSuffix(filepath.Base(file), ".m3u8")
	var maps []string
	for _, l := range lines {
		if strings.HasPrefix(l, "#EXT-X-MAP:") {
			maps = append(maps, l)
		}
	}
	var expectedMaps []string
	if fragmented {
		expectedMaps = []string{`#EXT-X-MAP:URI="` + name + `-init.mp4"`}
	}
	typed := map[PlaylistType]bool{
		PlaylistVOD:   slices.Contains(lines, "#EXT-X-PLAYLIST-TYPE:VOD"),
		PlaylistEvent: slices.Contains(lines, "#EXT-X-PLAYLIST-TYPE:EVENT"),
		PlaylistLive:  true,
	}[kind]
	if len(lines) == 0 || lines[len(lines)-1] != "#EXT-X-ENDLIST" || !slices.Equal(maps, expectedMaps) ||
		slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "#EXT-X-KEY:") }) ||
		!slices.Contains(lines, "#EXT-X-MEDIA-SEQUENCE:0") || !typed {
		return nil, Invalid("Unexpected HLS packaging or incomplete playlist")
	}
	ext := "ts"
	if fragmented {
		ext = "m4s"
	}
	sequence, total := 0, 0.0
	var bits, peak uint64
	duration := math.NaN()
	for _, line := range lines {
		if v, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			value, _, _ := strings.Cut(v, ",")
			if duration, err = strconv.ParseFloat(value, 64); err != nil {
				duration = math.NaN()
			}
		} else if line != "" && !strings.HasPrefix(line, "#") {
			d := duration
			duration = math.NaN()
			if !finite(d) || d <= 0 {
				return nil, Invalid("Invalid HLS segment duration")
			}
			if line != fmt.Sprintf("%s-%06d.%s", name, sequence, ext) {
				return nil, Invalid("Unexpected HLS segment path")
			}
			sequence++
			info, err := os.Lstat(filepath.Join(dir, line))
			if err != nil {
				return nil, ioError(err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return nil, Invalid("Invalid generated HLS segment")
			}
			length := uint64(info.Size()) * 8
			total += d
			bits += length
			peak = max(peak, uint64(math.Ceil(float64(length)/d)))
		}
	}
	if bits == 0 {
		return nil, Invalid("HLS has no encoded segments")
	}
	return &hlsStats{peak: peak, average: uint64(math.Ceil(float64(bits) / total)), duration: total}, nil
}

// codecIdentifier returns the RFC 6381 ID of an encoded stream, used when the muxer omits
// CODECS.
func codecIdentifier(stream map[string]any) (string, bool) {
	name, _ := stream["codec_name"].(string)
	switch name {
	case "aac":
		profile, _ := stream["profile"].(string)
		object, ok := map[string]int{"LC": 2, "Main": 1, "SSR": 3, "LTP": 4, "HE-AAC": 5, "HE-AACv2": 29}[profile]
		return fmt.Sprintf("mp4a.40.%d", object), ok
	case "ac3":
		return "ac-3", true
	case "eac3":
		return "ec-3", true
	case "opus":
		return "opus", true
	case "h264":
		data, _ := stream["extradata"].(string)
		var bytes []byte
		for _, line := range textLines(data) {
			if line == "" {
				continue
			}
			_, rest, ok := strings.Cut(line, ": ")
			if !ok {
				return "", false
			}
			hexPart, _, _ := strings.Cut(rest, "  ")
			decoded, err := hex.DecodeString(strings.ReplaceAll(hexPart, " ", ""))
			if err != nil {
				return "", false
			}
			bytes = append(bytes, decoded...)
		}
		at := -1
		if len(bytes) > 0 && bytes[0] == 1 {
			at = 1
		} else {
			for i := 0; i+4 <= len(bytes); i++ {
				if bytes[i] == 0 && bytes[i+1] == 0 && bytes[i+2] == 1 && bytes[i+3]&31 == 7 {
					at = i + 4
					break
				}
			}
		}
		if at < 0 || at+3 > len(bytes) {
			return "", false
		}
		return fmt.Sprintf("avc1.%02x%02x%02x", bytes[at], bytes[at+1], bytes[at+2]), true
	}
	return "", false
}

func randomBlock() ([16]byte, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return b, Invalid("Failed to generate an HLS key or IV")
	}
	return b, nil
}

func encryptPlaylist(file string, enc Encryption, keys map[int][16]byte) error {
	dir := filepath.Dir(file)
	text, err := readPlaylist(file)
	if err != nil {
		return err
	}
	prefix := strings.TrimSuffix(filepath.Base(file), ".m3u8")
	var out strings.Builder
	index := 0
	for _, line := range textLines(text) {
		if strings.HasPrefix(line, "#EXTINF:") {
			n := 0
			if enc.every > 0 {
				n = index / enc.every
			}
			key, ok := keys[n]
			if !ok {
				if enc.fixed != nil {
					key = *enc.fixed
				} else if key, err = randomBlock(); err != nil {
					return err
				}
				f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("key-%d.key", n)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					return ioError(err)
				}
				_, err = f.Write(key[:])
				if closeErr := f.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					return ioError(err)
				}
				keys[n] = key
			}
			iv, err := randomBlock()
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, "#EXT-X-KEY:METHOD=AES-128,URI=\"key-%d.key\",IV=0x%s\n", n, hex.EncodeToString(iv[:]))
			if err := encryptFile(filepath.Join(dir, fmt.Sprintf("%s-%06d.ts", prefix, index)), key, iv); err != nil {
				return err
			}
			index++
		}
		out.WriteString(line + "\n")
	}
	return ioError(os.WriteFile(file, []byte(out.String()), 0o600))
}

// encryptFile replaces a segment with its AES-128-CBC encryption with PKCS#7 padding.
func encryptFile(file string, key, iv [16]byte) error {
	source, err := os.Open(file)
	if err != nil {
		return ioError(err)
	}
	defer source.Close()
	temp, err := os.CreateTemp(filepath.Dir(file), ".tmp")
	if err != nil {
		return ioError(err)
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	block, _ := aes.NewCipher(key[:])
	mode := cipher.NewCBCEncrypter(block, iv[:])
	reader, writer := bufio.NewReader(source), bufio.NewWriter(temp)
	const chunk = 64 * 1024
	buffer := make([]byte, chunk+aes.BlockSize)
	for {
		n, err := io.ReadFull(reader, buffer[:chunk])
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			pad := aes.BlockSize - n%aes.BlockSize
			for i := range pad {
				buffer[n+i] = byte(pad)
			}
			mode.CryptBlocks(buffer[:n+pad], buffer[:n+pad])
			if _, err := writer.Write(buffer[:n+pad]); err != nil {
				return ioError(err)
			}
			break
		}
		if err != nil {
			return ioError(err)
		}
		mode.CryptBlocks(buffer[:n], buffer[:n])
		if _, err := writer.Write(buffer[:n]); err != nil {
			return ioError(err)
		}
	}
	if err := writer.Flush(); err != nil {
		return ioError(err)
	}
	if err := temp.Close(); err != nil {
		return ioError(err)
	}
	return ioError(os.Rename(temp.Name(), file))
}

// validCustomPlaylist accepts a hook's playlist when it only adds comments or
// non-resource metadata to the original.
func validCustomPlaylist(original, modified string) (string, error) {
	text := strings.ReplaceAll(modified, "\r\n", "\n")
	if len(text) > maxPlaylistBytes || !strings.HasPrefix(text, "#EXTM3U\n") ||
		strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
		return "", Invalid("Invalid customized playlist")
	}
	nonEmpty := func(s string) []string {
		return slices.DeleteFunc(textLines(s), func(l string) bool { return l == "" })
	}
	expected := nonEmpty(original)
	for _, line := range nonEmpty(text) {
		if len(expected) > 0 && expected[0] == line {
			expected = expected[1:]
			continue
		}
		safe := false
		for _, tag := range []string{"#EXT-X-START:", "#EXT-X-SESSION-DATA:", "#EXT-X-DATERANGE:", "#EXT-X-PROGRAM-DATE-TIME:"} {
			safe = safe || strings.HasPrefix(line, tag)
		}
		compact := strings.ToUpper(strings.ReplaceAll(line, " ", ""))
		if !strings.HasPrefix(line, "#") || (strings.HasPrefix(line, "#EXT") && (!safe || strings.Contains(compact, "URI="))) {
			return "", Invalid("Playlist hooks may only add comments or non-resource metadata")
		}
	}
	if len(expected) > 0 {
		return "", Invalid("Playlist hook removed a generated line")
	}
	return text, nil
}

func layoutName(id string, layouts map[string]HLSPaths, fragmented bool) (string, error) {
	ext := path.Ext(id)
	stem := strings.TrimSuffix(path.Base(id), ext)
	ext = strings.TrimPrefix(ext, ".")
	custom := ""
	switch {
	case ext == "m3u8":
		custom = layouts[stem].Playlist
	case ext == "mp4" && fragmented:
		if variant, ok := strings.CutSuffix(stem, "-init"); ok {
			custom = layouts[variant].Init
		}
	case ext == "ts" || ext == "m4s" || ext == "vtt":
		variant, index := stem, 0
		if ext != "vtt" {
			dash := strings.LastIndex(stem, "-")
			if dash < 0 {
				return "", Invalid("Invalid segment name")
			}
			number := stem[dash+1:]
			n, err := strconv.Atoi(number)
			if err != nil || !digits(number) {
				return "", Invalid("Invalid segment number")
			}
			variant, index = stem[:dash], n
		}
		if pattern := layouts[variant].Segments; pattern != "" {
			var err error
			if custom, err = segmentName(pattern, index); err != nil {
				return "", err
			}
		}
	}
	name := cmp.Or(custom, id)
	if strings.TrimPrefix(path.Ext(name), ".") != ext || strings.ContainsAny(name, `\:`) ||
		strings.ContainsFunc(name, unicode.IsControl) || !plainID(name) {
		return "", Invalid("HLS layout requires a canonical relative path with the correct extension")
	}
	return name, nil
}

func segmentName(pattern string, index int) (string, error) {
	dir, base := path.Split(pattern)
	if base == "" {
		return "", Invalid("Invalid segment pattern")
	}
	prefix, rest, ok := strings.Cut(base, "%")
	if !ok {
		return "", Invalid("HLS segment needs one decimal placeholder")
	}
	width, suffix, ok := strings.Cut(rest, "d")
	if !ok {
		return "", Invalid("Invalid HLS segment placeholder")
	}
	if strings.Contains(suffix, "%") || !(width == "" || len(width) == 2 && width[0] == '0' && width[1] >= '1' && width[1] <= '9') {
		return "", Invalid("HLS segment needs %d or %01d to %09d")
	}
	w, _ := strconv.Atoi(width)
	return dir + fmt.Sprintf("%s%0*d%s", prefix, w, index, suffix), nil
}
