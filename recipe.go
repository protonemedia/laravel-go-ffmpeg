package ffmpeg

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strconv"
	"strings"
)

// OutputRecipe is a replayable output configuration for a Laravel export or queue job. The
// worker supplies the input and destination. Local file resources and probed stream handles
// belong to the originating process, so a recipe can't hold them.
type OutputRecipe struct {
	settings settings
	twoPass  bool
}

// NewOutputRecipe configures a fresh [Output] with configure and validates it as a recipe. It
// fails for file resources, probed stream maps and filters outside the portable allowlist.
func NewOutputRecipe(configure func(*Output) *Output) (*OutputRecipe, error) {
	return configure(NewOutput()).Recipe()
}

// Recipe validates these settings for reuse in a Laravel export or queue job.
func (o *Output) Recipe() (*OutputRecipe, error) {
	if o.settings.invalid != "" {
		return nil, Invalid(o.settings.invalid)
	}
	return newRecipe(cloneSettings(o.settings), false)
}

// TwoPass returns a copy of the recipe with two-pass encoding enabled, validated again. It
// fails unless the recipe sets a video encoder other than copy and a target bitrate, without
// per-track video overrides.
func (r *OutputRecipe) TwoPass() (*OutputRecipe, error) {
	return newRecipe(cloneSettings(r.settings), true)
}

// WithRecipe replaces this output's settings with a validated recipe.
func (o *Output) WithRecipe(recipe *OutputRecipe) *Output {
	o.settings = cloneSettings(recipe.settings)
	if recipe.twoPass && o.state != nil {
		o.state.twoPass = true
	}
	return o
}

func newRecipe(s settings, twoPass bool) (*OutputRecipe, error) {
	if len(s.resources) > 0 || hasProbedMap(s.maps) {
		return nil, Invalid("Queue settings require durable resources and numeric stream maps")
	}
	// A queue worker can run on a different host. Only self-contained filter chains can be
	// replayed, even if a path happened to exist at dispatch.
	tracks := []*Track{&s.video, &s.audio}
	for _, n := range sortedTracks(s.videoTracks) {
		tracks = append(tracks, s.videoTracks[n])
	}
	for _, n := range sortedTracks(s.audioTracks) {
		tracks = append(tracks, s.audioTracks[n])
	}
	for _, track := range tracks {
		for _, expression := range track.filters {
			for _, part := range splitTopLevel(expression, ",;") {
				name := strings.TrimSpace(strings.SplitN(part.text, "=", 2)[0])
				if part.separator == ';' || !portableFilter(name) ||
					matches(`(?:[=:]\s*)/[^=]*=`, part.text) || strings.ContainsAny(part.text, "[]{}") {
					return nil, Invalid("Queue recipes require self-contained audio and video filters")
				}
			}
		}
	}
	s.configured = true
	recipe := &OutputRecipe{settings: s, twoPass: twoPass}
	// Compilation enforces the same codec, option arity, value, map and filter rules as a
	// local export. Inspection performs no filesystem or process I/O.
	if _, err := NewEngine().Open("input").Export().WithRecipe(recipe).Inspect(); err != nil {
		return nil, err
	}
	return recipe, nil
}

func hasProbedMap(maps []streamMap) bool {
	for _, m := range maps {
		if m.probed != nil {
			return true
		}
	}
	return false
}

// apply configures output with the recipe for a composition, overriding the metadata and
// chapter sources when set and prepending video filters.
func (r *OutputRecipe) apply(output *Output, metadata, chapters *sourceOverride, prefix []string) *Output {
	output.settings = cloneSettings(r.settings)
	if len(prefix) > 0 {
		output.settings.requireVideo = true
		output.settings.video.filters = append(append([]string{}, prefix...), output.settings.video.filters...)
	}
	metadataFrom := r.settings.metadataFrom
	if metadata != nil {
		metadataFrom = metadata.input
	}
	var chaptersFrom *int
	switch {
	case chapters != nil:
		chaptersFrom = chapters.input
	case r.settings.chaptersSet:
		chaptersFrom = r.settings.chaptersFrom
	case r.settings.clip == nil:
		chaptersFrom = new(0)
	}
	return output.MetadataFrom(metadataFrom).ChaptersFrom(chaptersFrom)
}

type sourceOverride struct{ input *int }

func portableFilter(name string) bool {
	switch name {
	case "scale", "crop", "pad", "transpose", "hflip", "vflip", "hue", "bwdif", "fps", "volume",
		"adelay", "fade", "afade", "setparams", "sidedata", "format", "aformat", "aresample",
		"atempo", "setpts", "asetpts", "trim", "atrim", "setsar", "setdar", "null", "anull", "eq",
		"unsharp", "gblur", "yadif", "afrequencyshift", "lowpass", "highpass":
		return true
	}
	return false
}

// validateQueueGraph restricts graphs carried by queue jobs to operations that use job-owned
// inputs.
func validateQueueGraph(graph string) error {
	if err := validateFilter(graph); err != nil {
		return err
	}
	for _, part := range splitTopLevel(graph, ",;") {
		body := strings.TrimSpace(part.text)
		if body == "" {
			continue
		}
		for strings.HasPrefix(body, "[") {
			_, rest, ok := strings.Cut(body[1:], "]")
			if !ok {
				return Invalid("Unclosed graph input label")
			}
			body = strings.TrimLeft(rest, " \t\r\n")
		}
		name := body
		if i := strings.IndexAny(body, "=["); i >= 0 {
			name = body[:i]
		}
		name = strings.TrimSpace(name)
		allowed := portableFilter(name)
		switch name {
		case "split", "asplit", "concat", "amix", "amerge", "acrossfade", "crossfeed", "overlay",
			"xfade", "hstack", "vstack", "xstack", "scale2ref", "channelsplit", "channelmap", "pan",
			"apad", "tpad", "anullsrc", "color", "hwupload", "hwdownload":
			allowed = true
		}
		if !allowed || matches(`(?:[=:]\s*)/[^=]*=`, body) || strings.ContainsAny(body, "{}") {
			return Invalid("Queued graphs require input streams and self-contained filters; attach resource files on their output")
		}
	}
	return nil
}

// The JSON shape matches the Laravel Rust crate's serialized settings, so stored plans read the
// same in both.

type trackJSON struct {
	Params  map[string]string `json:"params"`
	Filters []string          `json:"filters"`
}

func (t Track) toJSON() trackJSON {
	params := t.params
	if params == nil {
		params = map[string]string{}
	}
	return trackJSON{Params: params, Filters: append([]string{}, t.filters...)}
}

func (j trackJSON) track() Track {
	params := map[string]string{}
	for k, v := range j.Params {
		params[k] = v
	}
	return Track{params: params, filters: append([]string(nil), j.Filters...)}
}

// MarshalJSON encodes the track's parameters and filters.
func (t Track) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.toJSON(), json.Deterministic(true))
}

// UnmarshalJSON decodes the track's parameters and filters.
func (t *Track) UnmarshalJSON(data []byte) error {
	var decoded trackJSON
	if err := json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	*t = decoded.track()
	return nil
}

type settingsJSON struct {
	Video            trackJSON            `json:"video"`
	Audio            trackJSON            `json:"audio"`
	VideoTracks      map[string]trackJSON `json:"video_tracks"`
	AudioTracks      map[string]trackJSON `json:"audio_tracks"`
	Maps             []string             `json:"maps"`
	OmitVideo        bool                 `json:"omit_video"`
	OmitAudio        bool                 `json:"omit_audio"`
	RequireVideo     bool                 `json:"require_video"`
	Clip             *[3]jsontext.Value   `json:"clip"`
	MetadataFrom     *int                 `json:"metadata_from"`
	ExplicitMetadata bool                 `json:"explicit_metadata"`
	ChaptersFrom     jsontext.Value       `json:"chapters_from,omitempty"`
	Tags             [][3]*string         `json:"tags"`
	Dispositions     [][2]string          `json:"dispositions"`
	Options          []string             `json:"options"`
	FastStart        bool                 `json:"fast_start,omitzero"`
}

func (s settings) toJSON() settingsJSON {
	out := settingsJSON{
		Video: s.video.toJSON(), Audio: s.audio.toJSON(),
		VideoTracks: map[string]trackJSON{}, AudioTracks: map[string]trackJSON{},
		Maps: []string{}, OmitVideo: s.omitVideo, OmitAudio: s.omitAudio, RequireVideo: s.requireVideo,
		MetadataFrom: s.metadataFrom, ExplicitMetadata: s.explicitMetadata,
		Tags: [][3]*string{}, Dispositions: [][2]string{}, Options: append([]string{}, s.options...),
		FastStart: s.fastStart,
	}
	for n, t := range s.videoTracks {
		out.VideoTracks[strconv.Itoa(n)] = t.toJSON()
	}
	for n, t := range s.audioTracks {
		out.AudioTracks[strconv.Itoa(n)] = t.toJSON()
	}
	for _, m := range s.maps {
		out.Maps = append(out.Maps, m.spec)
	}
	if s.clip != nil {
		start, _ := json.Marshal(s.clip.start)
		duration, _ := json.Marshal(s.clip.duration)
		seek, _ := json.Marshal(string(s.clip.seek))
		out.Clip = &[3]jsontext.Value{start, duration, seek}
	}
	if s.chaptersSet {
		out.ChaptersFrom, _ = json.Marshal(s.chaptersFrom)
	}
	for _, tag := range s.tags {
		out.Tags = append(out.Tags, [3]*string{tag.selector, new(tag.key), new(tag.value)})
	}
	for _, d := range s.dispositions {
		out.Dispositions = append(out.Dispositions, [2]string{d.selector, d.flags})
	}
	return out
}

func (j settingsJSON) settings() (settings, error) {
	s := freshSettings()
	s.video, s.audio = j.Video.track(), j.Audio.track()
	for key, tracks := range map[*map[int]*Track]map[string]trackJSON{&s.videoTracks: j.VideoTracks, &s.audioTracks: j.AudioTracks} {
		for k, v := range tracks {
			n, err := strconv.Atoi(k)
			if err != nil || n < 0 {
				return s, Invalid("Expected a track index")
			}
			track := v.track()
			(*key)[n] = &track
		}
	}
	for _, spec := range j.Maps {
		s.maps = append(s.maps, streamMap{spec: spec})
	}
	s.omitVideo, s.omitAudio, s.requireVideo = j.OmitVideo, j.OmitAudio, j.RequireVideo
	if j.Clip != nil {
		var c clipRange
		var seek string
		if json.Unmarshal(j.Clip[0], &c.start) != nil || json.Unmarshal(j.Clip[1], &c.duration) != nil ||
			json.Unmarshal(j.Clip[2], &seek) != nil || (seek != string(SeekAccurate) && seek != string(SeekKeyframe)) {
			return s, Invalid("Invalid clip settings")
		}
		c.seek = Seek(seek)
		s.clip = &c
	}
	s.metadataFrom, s.explicitMetadata = j.MetadataFrom, j.ExplicitMetadata
	if len(j.ChaptersFrom) > 0 {
		s.chaptersSet = true
		if err := json.Unmarshal(j.ChaptersFrom, &s.chaptersFrom); err != nil {
			return s, err
		}
	}
	for _, tag := range j.Tags {
		if tag[1] == nil || tag[2] == nil {
			return s, Invalid("Invalid metadata tag")
		}
		s.tags = append(s.tags, metadataTag{selector: tag[0], key: *tag[1], value: *tag[2]})
	}
	for _, d := range j.Dispositions {
		s.dispositions = append(s.dispositions, disposition{selector: d[0], flags: d[1]})
	}
	s.options, s.fastStart = j.Options, j.FastStart
	return s, nil
}

func cloneSettings(s settings) settings {
	copied, err := s.toJSON().settings()
	if err != nil {
		panic("ffmpeg: settings don't survive a copy: " + err.Error())
	}
	copied.resources = append([]resource(nil), s.resources...)
	copied.invalid, copied.configured = s.invalid, s.configured
	copy(copied.maps, s.maps)
	return copied
}

type recipeJSON struct {
	Settings settingsJSON `json:"settings"`
	TwoPass  bool         `json:"two_pass"`
}

// MarshalJSON encodes the recipe as {"settings": ..., "two_pass": ...}.
func (r *OutputRecipe) MarshalJSON() ([]byte, error) {
	return json.Marshal(recipeJSON{Settings: r.settings.toJSON(), TwoPass: r.twoPass}, json.Deterministic(true))
}

// UnmarshalJSON decodes a recipe and repeats its validation.
func (r *OutputRecipe) UnmarshalJSON(data []byte) error {
	var decoded recipeJSON
	if err := json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	s, err := decoded.Settings.settings()
	if err != nil {
		return err
	}
	recipe, err := newRecipe(s, decoded.TwoPass)
	if err != nil {
		return err
	}
	*r = *recipe
	return nil
}
