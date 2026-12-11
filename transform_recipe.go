package ffmpeg

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// TransformRecipe is a serializable transform for a job that may run on another worker. Its
// inputs are named disks and keys. Encoder parameters and self-contained filters are restored
// on the worker, and source metadata is read again there. The recipes are [StillTransform],
// [SpeedTransform], [LoudnessTransform], [ConcatTransform], [ConcatTranscodedTransform],
// [AudioMixTransform] and [BackgroundMusicTransform].
type TransformRecipe interface {
	transformType() string
	inputs() []DiskPath
}

// AudioConformance is the audio layout a transcoded join converts every input to.
type AudioConformance struct {
	// SampleRate is the output sample rate in hertz. It must be positive.
	SampleRate int `json:"sample_rate"`
	// Channels is the output channel count, 1 or 2.
	Channels int `json:"channels"`
	// SourceChannel optionally takes one zero-based channel of each input's first audio track.
	SourceChannel *int `json:"source_channel"`
}

// DefaultAudioConformance returns 48 kHz stereo.
func DefaultAudioConformance() *AudioConformance {
	return &AudioConformance{SampleRate: 48000, Channels: 2}
}

// MixSettings holds the settings of [AudioMixTransform] and [BackgroundMusicTransform]. Gains
// are nonnegative amplitude multipliers.
type MixSettings struct {
	// AddedVolume defaults to 1 for an audio mix and 0.2 for background music.
	AddedVolume *float64 `json:"added_volume"`
	// OriginalVolume is the gain on the primary input's audio. Nil keeps the default of 1.
	OriginalVolume *float64 `json:"original_volume"`
	// Normalize halves each contribution while the original audio is present, to avoid
	// clipping.
	Normalize bool `json:"normalize"`
	// Offset delays the added track in seconds, rounded to the nearest 48 kHz sample. It must
	// be nonnegative.
	Offset float64 `json:"offset"`
	// Repeat defaults to false for an audio mix and true for background music.
	Repeat *bool `json:"repeat"`
	// WithoutVideo drops the video stream and writes audio only.
	WithoutVideo bool `json:"without_video"`
	// Video holds video encoder settings and filters. Without filters, the video may use
	// stream copy.
	Video Track `json:"video"`
	// Audio holds the audio encoder settings and filters of the mixed track.
	Audio Track `json:"audio"`
}

// LoudnessSettings holds the two-pass loudness normalization targets of [LoudnessTransform].
type LoudnessSettings struct {
	// Integrated is the integrated loudness target in LUFS, from -70 to -5.
	Integrated float64 `json:"integrated"`
	// TruePeak is the true-peak ceiling in dBTP, from -9 to 0.
	TruePeak float64 `json:"true_peak"`
	// Range is the loudness range target in LU, from 1 to 50.
	Range float64 `json:"range"`
	// Linear requests linear normalization. FFmpeg may fall back to dynamic normalization.
	Linear bool `json:"linear"`
	// SampleRate is the output sample rate in hertz, from 8000 to 192000.
	SampleRate int `json:"sample_rate"`
	// AudioTrack is the zero-based index of the audio track to normalize.
	AudioTrack int `json:"audio_track"`
	// Clip is an accurate clip in seconds: a start and an optional duration.
	Clip *LoudnessClip `json:"clip"`
	// Encoder holds the audio encoder settings and filters. It may not set ar, ac or
	// channel_layout.
	Encoder Track `json:"encoder"`
}

// LoudnessClip is a start and an optional duration in seconds. It encodes as a JSON pair.
type LoudnessClip struct {
	// Start is the start in seconds.
	Start float64
	// Duration is the length in seconds, or nil for the rest of the input.
	Duration *float64
}

// MarshalJSON encodes the clip as [start, duration].
func (c LoudnessClip) MarshalJSON() ([]byte, error) { return json.Marshal([]any{c.Start, c.Duration}) }

// UnmarshalJSON decodes a [start, duration] pair.
func (c *LoudnessClip) UnmarshalJSON(data []byte) error {
	var pair []jsontext.Value
	if err := json.Unmarshal(data, &pair); err != nil || len(pair) != 2 {
		return Invalid("Expected a [start, duration] clip")
	}
	if err := json.Unmarshal(pair[0], &c.Start); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &c.Duration)
}

// DefaultLoudnessSettings returns -23 LUFS, -2 dBTP and 7 LU, linear, at 48 kHz with AAC.
func DefaultLoudnessSettings() LoudnessSettings {
	return LoudnessSettings{Integrated: -23, TruePeak: -2, Range: 7, Linear: true, SampleRate: 48000, Encoder: *NewTrack().Codec("aac")}
}

// StreamSelection is a track that a speed change maps, by zero-based ordinal within its type.
// Create it with [SelectAudio] or [SelectVideo].
type StreamSelection struct {
	// Audio is the ordinal of an audio track.
	Audio *int `json:"audio,omitempty"`
	// Video is the ordinal of a motion video track.
	Video *int `json:"video,omitempty"`
}

// SelectAudio selects the audio track with this ordinal.
func SelectAudio(n int) StreamSelection { return StreamSelection{Audio: &n} }

// SelectVideo selects the motion video track with this ordinal.
func SelectVideo(n int) StreamSelection { return StreamSelection{Video: &n} }

// StillTransform turns a single image into a video without audio.
type StillTransform struct {
	// Duration is the video duration in seconds. It must be finite and positive.
	Duration float64 `json:"duration"`
	// FrameRate is the frame rate in frames per second, from 1 to 240.
	FrameRate int `json:"frame_rate"`
	// Size is the exact frame size as [width, height], both even and positive. Nil keeps the
	// image size.
	Size *[2]int `json:"size"`
	// Encoder holds the video encoder settings and filters.
	Encoder Track `json:"encoder"`
}

// NewStillTransform returns a still of duration seconds at frameRate frames per second,
// encoded with libx264 at the image's size.
func NewStillTransform(duration float64, frameRate int) *StillTransform {
	return &StillTransform{Duration: duration, FrameRate: frameRate, Encoder: *NewTrack().Codec("libx264")}
}

// SpeedTransform changes playback speed while preserving audio pitch.
type SpeedTransform struct {
	// Factor is the speed multiplier, such as 2 for double speed. It must be finite and
	// positive.
	Factor float64 `json:"factor"`
	// Maps lists the tracks to keep, in output order. An empty list selects the first tracks
	// automatically. Explicit maps can't be combined with WithoutVideo or WithoutAudio.
	Maps []StreamSelection `json:"maps"`
	// WithoutVideo drops video and writes audio only.
	WithoutVideo bool `json:"without_video"`
	// WithoutAudio drops audio. The output must still contain video.
	WithoutAudio bool `json:"without_audio"`
	// TwoPass requires a target bitrate in the video encoder settings.
	TwoPass bool `json:"two_pass"`
	// Video holds the video encoder settings and filters.
	Video Track `json:"video"`
	// Audio holds the audio encoder settings and filters.
	Audio Track `json:"audio"`
}

// NewSpeedTransform returns a speed change by factor that keeps the automatically selected
// tracks.
func NewSpeedTransform(factor float64) *SpeedTransform {
	return &SpeedTransform{Factor: factor, Maps: []StreamSelection{}}
}

// LoudnessTransform normalizes one audio track to a loudness target in two passes and writes
// audio only.
type LoudnessTransform struct {
	// Settings holds the targets, track, clip and encoder.
	Settings LoudnessSettings `json:"settings"`
}

// NewLoudnessTransform returns a loudness pass with [DefaultLoudnessSettings].
func NewLoudnessTransform() *LoudnessTransform {
	return &LoudnessTransform{Settings: DefaultLoudnessSettings()}
}

// ConcatTransform joins the primary input and the following clips without re-encoding, then
// applies an ordinary output recipe.
type ConcatTransform struct {
	// Following lists the clips appended after the primary input, in order. At least one.
	Following []DiskPath `json:"following"`
	// Output holds the output settings of the joined stream. Nil copies video and audio.
	Output *OutputRecipe `json:"output"`
}

// NewConcatTransform appends following to the primary input without re-encoding.
func NewConcatTransform(following ...DiskPath) *ConcatTransform {
	return &ConcatTransform{Following: following}
}

// ConcatTranscodedTransform encodes every clip to a common frame size, frame rate and audio
// layout, then joins them.
type ConcatTranscodedTransform struct {
	// Following lists the clips appended after the primary input, in order. At least one.
	Following []DiskPath `json:"following"`
	// Size is the canvas size as [width, height] in pixels.
	Size [2]int `json:"size"`
	// FrameRate is the output frame rate as a positive number or rational, such as 30 or
	// 30000/1001.
	FrameRate string `json:"frame_rate"`
	// Fit says how each clip fills the canvas.
	Fit Fit `json:"fit"`
	// ConformAudio is the audio layout. Nil produces video-only output.
	ConformAudio *AudioConformance `json:"conform_audio"`
	// TwoPass requires a target bitrate in the video encoder settings.
	TwoPass bool `json:"two_pass"`
	// Video holds video encoder settings, without filters.
	Video Track `json:"video"`
	// Audio holds audio encoder settings, without filters. It must be empty for video-only
	// output.
	Audio Track `json:"audio"`
}

// NewConcatTranscodedTransform fits every clip inside a width × height canvas at frameRate
// and conforms audio to 48 kHz stereo.
func NewConcatTranscodedTransform(width, height int, frameRate string, following ...DiskPath) *ConcatTranscodedTransform {
	return &ConcatTranscodedTransform{Following: following, Size: [2]int{width, height}, FrameRate: frameRate, Fit: FitContain, ConformAudio: DefaultAudioConformance()}
}

// AudioMixTransform mixes an added audio track into the primary input. By default, both
// tracks have a gain of 1 and the added track plays once.
type AudioMixTransform struct {
	// Audio is the added audio source.
	Audio DiskPath `json:"audio"`
	// Settings holds the levels, timing and encoder settings of the mix.
	Settings MixSettings `json:"settings"`
}

// NewAudioMixTransform adds the track at audio with default settings.
func NewAudioMixTransform(audio DiskPath) *AudioMixTransform { return &AudioMixTransform{Audio: audio} }

// BackgroundMusicTransform mixes music under the primary input. By default, the music repeats
// at a gain of 0.2.
type BackgroundMusicTransform struct {
	// Music is the music source.
	Music DiskPath `json:"music"`
	// Settings holds the levels, timing and encoder settings of the mix.
	Settings MixSettings `json:"settings"`
}

// NewBackgroundMusicTransform adds the music at music with default settings.
func NewBackgroundMusicTransform(music DiskPath) *BackgroundMusicTransform {
	return &BackgroundMusicTransform{Music: music}
}

func (*StillTransform) transformType() string            { return "still" }
func (*SpeedTransform) transformType() string            { return "speed" }
func (*LoudnessTransform) transformType() string         { return "loudness" }
func (*ConcatTransform) transformType() string           { return "concat" }
func (*ConcatTranscodedTransform) transformType() string { return "concat_transcoded" }
func (*AudioMixTransform) transformType() string         { return "audio_mix" }
func (*BackgroundMusicTransform) transformType() string  { return "background_music" }

func (*StillTransform) inputs() []DiskPath              { return nil }
func (*SpeedTransform) inputs() []DiskPath              { return nil }
func (*LoudnessTransform) inputs() []DiskPath           { return nil }
func (t *ConcatTransform) inputs() []DiskPath           { return t.Following }
func (t *ConcatTranscodedTransform) inputs() []DiskPath { return t.Following }
func (t *AudioMixTransform) inputs() []DiskPath         { return []DiskPath{t.Audio} }
func (t *BackgroundMusicTransform) inputs() []DiskPath  { return []DiskPath{t.Music} }

// MarshalJSON encodes the operation with its recipe tagged by type, as in
// {"type":"transform","recipe":{"type":"speed",...}}.
func (op TransformOperation) MarshalJSON() ([]byte, error) {
	recipe, err := marshalTagged(op.Recipe.transformType(), op.Recipe)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Recipe jsontext.Value `json:"recipe"`
	}{recipe})
}

func unmarshalTransform(data jsontext.Value) (TransformRecipe, error) {
	tag, rest, err := tagOf(data)
	if err != nil {
		return nil, err
	}
	var recipe TransformRecipe
	switch tag {
	case "still":
		recipe = &StillTransform{Encoder: *NewTrack().Codec("libx264")}
	case "speed":
		recipe = &SpeedTransform{}
	case "loudness":
		recipe = &LoudnessTransform{Settings: DefaultLoudnessSettings()}
	case "concat":
		recipe = &ConcatTransform{}
	case "concat_transcoded":
		recipe = &ConcatTranscodedTransform{}
	case "audio_mix":
		recipe = &AudioMixTransform{}
	case "background_music":
		recipe = &BackgroundMusicTransform{}
	default:
		return nil, Invalidf("Unknown transform recipe %q", tag)
	}
	return recipe, json.Unmarshal(rest, recipe, json.RejectUnknownMembers(true))
}

func evenSize(size [2]int) bool {
	return size[0] > 0 && size[1] > 0 && size[0]%2 == 0 && size[1]%2 == 0
}

func inRange(v, low, high float64) bool { return v >= low && v <= high }

func validateTransform(recipe TransformRecipe, output DiskPath) error {
	if err := output.Validate(); err != nil {
		return err
	}
	if err := validateOperation(EncodeOperation{}, output); err != nil {
		return err
	}
	for _, extra := range recipe.inputs() {
		if err := extra.Validate(); err != nil {
			return err
		}
		if err := standalonePath(extra.Path); err != nil {
			return err
		}
		if extra == output {
			return Invalid("A transform cannot replace any of its input objects")
		}
	}
	audioFile, err := compositionAudioOnly(output.Path)
	if err != nil {
		return err
	}
	var valid bool
	switch r := recipe.(type) {
	case *StillTransform:
		if err := validateRecipeTrack(&r.Encoder, "v", true); err != nil {
			return err
		}
		valid = !audioFile && finite(r.Duration) && r.Duration > 0 && r.FrameRate >= 1 && r.FrameRate <= 240 &&
			(r.Size == nil || evenSize(*r.Size))
	case *SpeedTransform:
		if err := validateRecipeTrack(&r.Video, "v", true); err != nil {
			return err
		}
		if err := validateRecipeTrack(&r.Audio, "a", true); err != nil {
			return err
		}
		mapsVideo := false
		for _, m := range r.Maps {
			if (m.Audio == nil) == (m.Video == nil) {
				return Invalid("Select either an audio or a video track")
			}
			mapsVideo = mapsVideo || m.Video != nil
		}
		canWriteVideo := !audioFile && !r.WithoutVideo && (len(r.Maps) == 0 || mapsVideo)
		_, bitrate := r.Video.params["b"]
		valid = finite(r.Factor) && r.Factor > 0 && (!r.WithoutAudio || canWriteVideo) &&
			(len(r.Maps) == 0 || !(r.WithoutAudio || r.WithoutVideo)) &&
			(!r.TwoPass || (canWriteVideo && bitrate)) && (!audioFile || !mapsVideo)
	case *LoudnessTransform:
		s := r.Settings
		if err := validateRecipeTrack(&s.Encoder, "a", true); err != nil {
			return err
		}
		valid = inRange(s.Integrated, -70, -5) && inRange(s.TruePeak, -9, 0) && inRange(s.Range, 1, 50) &&
			s.SampleRate >= 8000 && s.SampleRate <= 192000 && s.AudioTrack >= 0 &&
			(s.Clip == nil || (finite(s.Clip.Start) && s.Clip.Start >= 0 && (s.Clip.Duration == nil || (finite(*s.Clip.Duration) && *s.Clip.Duration > 0))))
		for _, p := range []string{"ar", "ac", "channel_layout"} {
			if _, ok := s.Encoder.params[p]; ok {
				valid = false
			}
		}
	case *ConcatTransform:
		if r.Output != nil {
			if _, err := NewEngine().Open("input").Export().WithRecipe(r.Output).InspectFor(&output.Path); err != nil {
				return err
			}
		}
		valid = len(r.Following) > 0
	case *ConcatTranscodedTransform:
		if len(r.Video.filters) > 0 || len(r.Audio.filters) > 0 {
			return Invalid("Transcoded concat owns the conformance filters")
		}
		if err := validateRecipeTrack(&r.Video, "v", true); err != nil {
			return err
		}
		if err := validateRecipeTrack(&r.Audio, "a", true); err != nil {
			return err
		}
		canvas := NewOutput()
		switch r.Fit {
		case FitContain:
			canvas.Contain(r.Size[0], r.Size[1], "black")
		case FitCover:
			canvas.Cover(r.Size[0], r.Size[1])
		case FitStretch:
			canvas.Resize(r.Size[0], r.Size[1])
		default:
			return Invalid("Unknown fit")
		}
		canvas.FrameRate(r.FrameRate)
		if canvas.settings.invalid != "" {
			return Invalid(canvas.settings.invalid)
		}
		for _, expression := range canvas.settings.video.filters {
			if err := validateFilter(expression); err != nil {
				return err
			}
		}
		_, bitrate := r.Video.params["b"]
		c := r.ConformAudio
		valid = len(r.Following) > 0 && !audioFile && (!r.TwoPass || bitrate) &&
			(c == nil || (c.SampleRate > 0 && (c.Channels == 1 || c.Channels == 2))) &&
			(c != nil || len(r.Audio.params) == 0)
	case *AudioMixTransform:
		valid, err = validMix(r.Settings)
	case *BackgroundMusicTransform:
		valid, err = validMix(r.Settings)
	}
	if err != nil {
		return err
	}
	if !valid {
		return Invalid("Invalid transform settings or incompatible output container")
	}
	return nil
}

func validMix(s MixSettings) (bool, error) {
	if err := validateRecipeTrack(&s.Video, "v", false); err != nil {
		return false, err
	}
	if err := validateRecipeTrack(&s.Audio, "a", true); err != nil {
		return false, err
	}
	for _, gain := range []*float64{s.AddedVolume, s.OriginalVolume} {
		if gain != nil && (!finite(*gain) || *gain < 0) {
			return false, nil
		}
	}
	return finite(s.Offset) && s.Offset >= 0, nil
}

// validateRecipeTrack checks the encoder settings and reuses the queue recipe checks to reject
// resources and worker-local paths in filters.
func validateRecipeTrack(track *Track, kind string, filtered bool) error {
	if err := track.validate(kind, filtered); err != nil {
		return err
	}
	if len(track.filters) == 0 {
		return nil
	}
	_, err := NewOutputRecipe(func(out *Output) *Output {
		for _, filter := range track.filters {
			if kind == "a" {
				out.AudioFilter(filter)
			} else {
				out.VideoFilter(filter)
			}
		}
		return out
	})
	return err
}

// scalar returns the track's encoder settings without its filters.
func scalar(track Track) *Track {
	settings := track.clone()
	settings.filters = nil
	return &settings
}

func videoBitrate(track Track) (string, error) {
	if b, ok := track.params["b"]; ok {
		return b, nil
	}
	return "", Invalid("Two-pass encoding requires a video bitrate")
}

func renderTransform(recipe TransformRecipe, media *Media, extras []*Media, target string) (*ExportResult, error) {
	if len(recipe.inputs()) != len(extras) {
		return nil, Invalid("The staged input count does not match the transform recipe")
	}
	switch r := recipe.(type) {
	case *StillTransform:
		builder := media.Still(r.Duration, r.FrameRate).VideoSettings(scalar(r.Encoder))
		if r.Size != nil {
			builder.Resize(r.Size[0], r.Size[1])
		}
		for _, f := range r.Encoder.filters {
			builder.VideoFilter(f)
		}
		return builder.Save(target)
	case *SpeedTransform:
		builder := media.Speed(r.Factor).VideoSettings(scalar(r.Video)).AudioSettings(scalar(r.Audio))
		for _, m := range r.Maps {
			if m.Audio != nil {
				builder.MapAudio(*m.Audio)
			} else {
				builder.MapVideo(*m.Video)
			}
		}
		if r.WithoutVideo {
			builder.WithoutVideo()
		}
		if r.WithoutAudio {
			builder.WithoutAudio()
		}
		if r.TwoPass {
			bitrate, err := videoBitrate(r.Video)
			if err != nil {
				return nil, err
			}
			builder.TwoPass(bitrate)
		}
		for _, f := range r.Video.filters {
			builder.VideoFilter(f)
		}
		for _, f := range r.Audio.filters {
			builder.AudioFilter(f)
		}
		return builder.Save(target)
	case *LoudnessTransform:
		s := r.Settings
		builder := media.NormalizeLoudness().Targets(s.Integrated, s.TruePeak, s.Range).Linear(s.Linear).
			SampleRate(s.SampleRate).AudioTrack(s.AudioTrack).AudioSettings(scalar(s.Encoder))
		if s.Clip != nil {
			builder.Clip(s.Clip.Start, s.Clip.Duration)
		}
		for _, f := range s.Encoder.filters {
			builder.AudioFilter(f)
		}
		result, err := builder.Save(target)
		if err != nil {
			return nil, err
		}
		return result.Export, nil
	case *ConcatTransform:
		joined, err := media.Concat(extras...)
		if err != nil {
			return nil, err
		}
		builder := joined.Export()
		if r.Output != nil {
			builder.WithRecipe(r.Output)
		} else {
			builder.Video("copy").Audio("copy")
		}
		return builder.Save(target)
	case *ConcatTranscodedTransform:
		video, audio := r.Video.clone(), r.Audio.clone()
		builder := media.ConcatTranscoded(extras...).ConformVideo(r.Size[0], r.Size[1], r.FrameRate, r.Fit).
			VideoSettings(&video).AudioSettings(&audio)
		if r.TwoPass {
			bitrate, err := videoBitrate(r.Video)
			if err != nil {
				return nil, err
			}
			builder.TwoPass(bitrate)
		}
		if c := r.ConformAudio; c != nil {
			builder.ConformAudio(c.SampleRate, c.Channels, c.SourceChannel)
		} else {
			builder.WithoutAudio()
		}
		return builder.Save(target)
	case *AudioMixTransform:
		return renderMix(media.MixAudio(extras[0]), r.Settings, target)
	case *BackgroundMusicTransform:
		return renderMix(media.BackgroundMusic(extras[0]), r.Settings, target)
	}
	return nil, Invalid("Unknown transform recipe")
}

func renderMix(builder *AudioMix, s MixSettings, target string) (*ExportResult, error) {
	builder.At(s.Offset).Normalize(s.Normalize).VideoSettings(scalar(s.Video)).AudioSettings(scalar(s.Audio))
	if s.AddedVolume != nil {
		builder.AddedVolume(*s.AddedVolume)
	}
	if s.OriginalVolume != nil {
		builder.OriginalVolume(*s.OriginalVolume)
	}
	if s.Repeat != nil {
		builder.Repeat(*s.Repeat)
	}
	if s.WithoutVideo {
		builder.WithoutVideo()
	}
	for _, f := range s.Video.filters {
		builder.VideoFilter(f)
	}
	for _, f := range s.Audio.filters {
		builder.AudioFilter(f)
	}
	return builder.Save(target)
}
