package ffmpeg

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math"
	"os"
	"path/filepath"
	"strings"

	"go.laravel.com/crypt"
	"go.laravel.com/queue"
	"go.laravel.com/storage"
	"go.laravel.com/str"
)

// VideoRendition is a rendition of a queued HLS or DASH export. Bitrates are bits per second.
type VideoRendition struct {
	// Name is unique and made of ASCII letters, digits, - and _, starting with a letter or
	// digit. entry and names starting with rendition- are reserved.
	Name string `json:"name"`
	// Bitrate is the target video bitrate in bits per second. It must be positive.
	Bitrate int `json:"bitrate"`
	// Size is the frame size as [width, height], both even and positive. Nil keeps the
	// source size.
	Size *[2]int `json:"size"`
}

// ExportOperation is a portable operation of an [ExportPlan] with fixed argument types. Every
// output is represented in the disk receipt. The operations are [EncodeOperation],
// [TransformOperation], [FrameOperation], [GifOperation], [WaveformOperation],
// [WaveformPeaksOperation], [StoryboardOperation], [HLSOperation] and [DASHOperation].
type ExportOperation interface {
	operationType() string
}

// EncodeOperation encodes one file. The destination extension must name a supported container,
// such as mp4, mkv, webm, mp3 or wav. Only this operation accepts encoder settings.
type EncodeOperation struct{}

// TransformOperation runs a speed change, still, loudness pass, join or audio mix. The
// destination must be a container that [EncodeOperation] accepts.
type TransformOperation struct {
	// Recipe is the transform to render, including any extra disk inputs it reads.
	Recipe TransformRecipe `json:"recipe"`
}

// FrameOperation saves one frame to a .jpg, .jpeg or .png destination.
type FrameOperation struct {
	// At is the position of the frame in seconds. It must be finite and nonnegative.
	At float64 `json:"at"`
	// Size is the image size as [width, height] in pixels. Nil keeps the source size.
	Size *[2]int `json:"size"`
}

// GifOperation renders an animated .gif preview.
type GifOperation struct {
	// Width is the output width in pixels, from 1 to 65535.
	Width int `json:"width"`
	// FPS is the frame rate in frames per second. It must be finite and positive.
	FPS float64 `json:"fps"`
}

// WaveformOperation draws the audio waveform to a .jpg, .jpeg or .png destination.
type WaveformOperation struct {
	// Size is the image size as [width, height] in pixels, both positive.
	Size [2]int `json:"size"`
}

// WaveformPeaksOperation writes waveform peak data to a .json destination.
type WaveformPeaksOperation struct {
	// SamplesPerBucket is the number of audio samples each peak bucket summarizes. It must be
	// positive.
	SamplesPerBucket uint64 `json:"samples_per_bucket"`
}

// StoryboardOperation writes a .vtt thumbnail track. Its JPEG sheets are published in a fresh
// sheets-<uuid> directory beside the track.
type StoryboardOperation struct {
	// Interval is the number of seconds between thumbnails, a whole number of milliseconds
	// and at least 0.001.
	Interval float64 `json:"interval"`
	// Grid is the number of thumbnails per sheet as [columns, rows], both positive.
	Grid [2]int `json:"grid"`
	// Size is the thumbnail size as [width, height] in pixels, both positive.
	Size [2]int `json:"size"`
}

// HLSOperation renders an HLS presentation with an .m3u8 master playlist as the destination.
type HLSOperation struct {
	// SegmentSeconds is the target segment duration in seconds, from 0.1 to 3600.
	SegmentSeconds float64 `json:"segment_seconds"`
	// Renditions lists the video variants, at least one.
	Renditions []VideoRendition `json:"renditions"`
	// FMP4 uses fragmented MP4 segments instead of MPEG-TS.
	FMP4 bool `json:"fmp4"`
}

// DASHOperation renders a DASH presentation with an .mpd manifest as the destination.
type DASHOperation struct {
	// SegmentSeconds is the target segment duration in seconds, from 0.1 to 3600.
	SegmentSeconds float64 `json:"segment_seconds"`
	// Renditions lists the video representations of the first video stream, at least one.
	Renditions []VideoRendition `json:"renditions"`
	// AudioBitrate is the bitrate in bits per second of an audio representation of the first
	// audio stream. Nil omits audio. When set, it must be positive and no rendition may be
	// named audio.
	AudioBitrate *int `json:"audio_bitrate"`
}

func (EncodeOperation) operationType() string        { return "encode" }
func (TransformOperation) operationType() string     { return "transform" }
func (FrameOperation) operationType() string         { return "frame" }
func (GifOperation) operationType() string           { return "gif" }
func (WaveformOperation) operationType() string      { return "waveform" }
func (WaveformPeaksOperation) operationType() string { return "waveform_peaks" }
func (StoryboardOperation) operationType() string    { return "storyboard" }
func (HLSOperation) operationType() string           { return "hls" }
func (DASHOperation) operationType() string          { return "dash" }

var encodeContainers = map[string]bool{"mp4": true, "m4v": true, "m4a": true, "mov": true, "mkv": true,
	"webm": true, "avi": true, "ts": true, "mpeg": true, "mpg": true, "flv": true, "ogg": true, "ogv": true,
	"oga": true, "opus": true, "mp3": true, "aac": true, "ac3": true, "wav": true, "flac": true}

func positiveSize(size [2]int) bool { return size[0] > 0 && size[1] > 0 }

func validateOperation(op ExportOperation, output DiskPath) error {
	ext := strings.ToLower(output.extension())
	image := ext == "jpg" || ext == "jpeg" || ext == "png"
	var valid bool
	switch op := op.(type) {
	case TransformOperation:
		if op.Recipe == nil {
			return Invalid("A transform operation requires a recipe")
		}
		return validateTransform(op.Recipe, output)
	case EncodeOperation:
		valid = encodeContainers[ext]
	case FrameOperation:
		valid = image && finite(op.At) && op.At >= 0 && (op.Size == nil || positiveSize(*op.Size))
	case GifOperation:
		valid = ext == "gif" && op.Width >= 1 && op.Width <= 65535 && finite(op.FPS) && op.FPS > 0
	case WaveformOperation:
		valid = image && positiveSize(op.Size)
	case WaveformPeaksOperation:
		valid = ext == "json" && op.SamplesPerBucket > 0
	case StoryboardOperation:
		ms := op.Interval * 1000
		valid = ext == "vtt" && finite(ms) && ms >= 1 && math.Abs(ms-math.Round(ms)) <= 0.000001 &&
			positiveSize(op.Grid) && op.Grid[0] <= math.MaxUint32/op.Grid[1] && positiveSize(op.Size)
	case HLSOperation:
		valid = validRenditions(op.SegmentSeconds, op.Renditions, nil) && output.extension() == "m3u8"
	case DASHOperation:
		valid = validRenditions(op.SegmentSeconds, op.Renditions, op.AudioBitrate) && output.extension() == "mpd"
	}
	if !valid {
		return Invalid("Invalid export parameters or destination extension for this operation")
	}
	return nil
}

func validRenditions(seconds float64, renditions []VideoRendition, audioBitrate *int) bool {
	if seconds < 0.1 || seconds > 3600 || len(renditions) == 0 {
		return false
	}
	names := map[string]bool{}
	for _, v := range renditions {
		if v.Name == "" || !isASCIIAlnum(v.Name[0]) || v.Name == "entry" || strings.HasPrefix(v.Name, "rendition-") ||
			names[v.Name] || v.Bitrate <= 0 || (v.Size != nil && !even(v.Size[0], v.Size[1])) {
			return false
		}
		for _, c := range []byte(v.Name) {
			if !isASCIIAlnum(c) && c != '-' && c != '_' {
				return false
			}
		}
		names[v.Name] = true
	}
	return audioBitrate == nil || (*audioBitrate > 0 && !names["audio"])
}

// ExportPlan is a serializable named-disk export. Decoding repeats the constructor's
// validation.
type ExportPlan struct {
	input, output DiskPath
	recipe        *OutputRecipe
	operation     ExportOperation
	videoCodec    *string
	audioCodec    *string
}

// NewExportPlan creates a plain encode from input to output. See [ExportPlanFor] for the
// checks.
func NewExportPlan(input, output DiskPath) (*ExportPlan, error) {
	return ExportPlanFor(input, output, EncodeOperation{})
}

// ExportPlanFor creates a plan that runs operation, checking its parameters against the
// destination extension. It fails when the output replaces the input or an extra input, or
// when an input is a playlist or manifest such as .m3u8 or .mpd.
func ExportPlanFor(input, output DiskPath, operation ExportOperation) (*ExportPlan, error) {
	return (&ExportPlan{input: input, output: output, operation: operation}).validated()
}

// ExportPlanFromRecipe creates an encode that applies the output settings in recipe.
func ExportPlanFromRecipe(input, output DiskPath, recipe *OutputRecipe) (*ExportPlan, error) {
	plan, err := NewExportPlan(input, output)
	if err != nil {
		return nil, err
	}
	return plan.WithRecipe(recipe)
}

// WithRecipe returns a copy of the encode with the output settings in recipe, validated
// again. It fails unless the plan is an [EncodeOperation].
func (p *ExportPlan) WithRecipe(recipe *OutputRecipe) (*ExportPlan, error) {
	copied := *p
	copied.recipe = recipe
	return copied.validated()
}

// WithCodecs returns a copy of the encode with video and audio encoders, such as libx264 and
// aac, which override the recipe's codecs. Nil leaves that stream to the recipe. It fails
// unless the plan is an [EncodeOperation].
func (p *ExportPlan) WithCodecs(video, audio *string) (*ExportPlan, error) {
	copied := *p
	copied.videoCodec, copied.audioCodec = video, audio
	return copied.validated()
}

// Input returns the source location.
func (p *ExportPlan) Input() DiskPath { return p.input }

// Output returns the destination of the entry file, such as the encoded file or master
// playlist.
func (p *ExportPlan) Output() DiskPath { return p.output }

// Operation returns the plan's operation.
func (p *ExportPlan) Operation() ExportOperation { return p.operation }

func (p *ExportPlan) validated() (*ExportPlan, error) {
	if p.operation == nil {
		p.operation = EncodeOperation{}
	}
	if err := p.input.Validate(); err != nil {
		return nil, err
	}
	if err := standalonePath(p.input.Path); err != nil {
		return nil, err
	}
	if err := p.output.Validate(); err != nil {
		return nil, err
	}
	if p.input == p.output {
		return nil, Invalid("The export would replace its own input")
	}
	if err := validateOperation(p.operation, p.output); err != nil {
		return nil, err
	}
	if op, ok := p.operation.(TransformOperation); ok {
		for _, source := range op.Recipe.inputs() {
			if err := source.Validate(); err != nil {
				return nil, err
			}
			if err := standalonePath(source.Path); err != nil {
				return nil, err
			}
			if source == p.output {
				return nil, Invalid("An extra input would be overwritten by the output")
			}
		}
	}
	_, encode := p.operation.(EncodeOperation)
	if !encode && (p.recipe != nil || p.videoCodec != nil || p.audioCodec != nil) {
		return nil, Invalid("Encoder settings require an encode operation")
	}
	if encode {
		if _, err := p.encoder(NewEngine().Open("input")).InspectFor(&p.output.Path); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *ExportPlan) encoder(media *Media) *Output {
	export := media.Export()
	if p.recipe != nil {
		export = export.WithRecipe(p.recipe)
	}
	if p.videoCodec != nil {
		export = export.Video(*p.videoCodec)
	}
	if p.audioCodec != nil {
		export = export.Audio(*p.audioCodec)
	}
	return export
}

func (p *ExportPlan) render(media *Media, extras []*Media, target string) (*ExportResult, error) {
	sized := func(size *[2]int, resize func(w, h int)) {
		if size != nil {
			resize(size[0], size[1])
		}
	}
	switch op := p.operation.(type) {
	case TransformOperation:
		return renderTransform(op.Recipe, media, extras, target)
	case EncodeOperation:
		return p.encoder(media).Save(target)
	case FrameOperation:
		frame := media.Frame(op.At)
		sized(op.Size, func(w, h int) { frame.Resize(w, h) })
		return frame.Save(target)
	case GifOperation:
		return media.Gif(op.Width, op.FPS).Save(target)
	case WaveformOperation:
		return media.Waveform(op.Size[0], op.Size[1]).Save(target)
	case WaveformPeaksOperation:
		result, err := media.WaveformPeaks(op.SamplesPerBucket).Save(target)
		if err != nil {
			return nil, err
		}
		return result.Export, nil
	case StoryboardOperation:
		sheets := filepath.Join(filepath.Dir(target), "sheets-"+str.UUID7())
		return media.Storyboard(op.Interval).Grid(op.Grid[0], op.Grid[1]).Resize(op.Size[0], op.Size[1]).
			VTT(target).Save(filepath.Join(sheets, "sheet-%06d.jpg"))
	case HLSOperation:
		hls := media.HLS(op.SegmentSeconds)
		if op.FMP4 {
			hls.FMP4()
		}
		for _, v := range op.Renditions {
			variant := NewHLSVariant(v.Name, v.Bitrate)
			sized(v.Size, func(w, h int) { variant.Resize(w, h) })
			hls.Variant(variant)
		}
		return hls.Save(target)
	case DASHOperation:
		dash := media.DASH(op.SegmentSeconds)
		for _, v := range op.Renditions {
			rep := VideoRepresentation(v.Name, "video", "0:v:0", v.Bitrate)
			sized(v.Size, func(w, h int) { rep.Resize(w, h) })
			dash.Representation(rep)
		}
		if op.AudioBitrate != nil {
			dash.Representation(AudioRepresentation("audio", "audio", "0:a:0", *op.AudioBitrate))
		}
		result, err := dash.Save(target)
		if err != nil {
			return nil, err
		}
		return result.Files, nil
	}
	return nil, Invalid("Unknown export operation")
}

// Run runs the plan with the [MediaService] of ctx's application.
func (p *ExportPlan) Run(ctx context.Context) (*DiskExportResult, error) {
	return From(ctx).Export(ctx, p)
}

// Queue dispatches the plan with the configured FFmpeg queue settings and returns the job ID
// for [MediaService.Result].
func (p *ExportPlan) Queue(ctx context.Context) (queue.JobID, error) {
	job, err := NewExportJob(ctx, p)
	if err != nil {
		return "", err
	}
	return job.Dispatch(ctx)
}

type planJSON struct {
	Input      DiskPath       `json:"input"`
	Output     DiskPath       `json:"output"`
	Recipe     *OutputRecipe  `json:"recipe"`
	Operation  jsontext.Value `json:"operation"`
	VideoCodec *string        `json:"video_codec"`
	AudioCodec *string        `json:"audio_codec"`
}

// MarshalJSON encodes the plan in the shape the Laravel Rust crate uses, with the operation
// tagged by its type, such as {"type":"frame","at":2,"size":null}.
func (p *ExportPlan) MarshalJSON() ([]byte, error) {
	operation, err := marshalTagged(p.operation.operationType(), p.operation)
	if err != nil {
		return nil, err
	}
	return json.Marshal(planJSON{p.input, p.output, p.recipe, operation, p.videoCodec, p.audioCodec})
}

// UnmarshalJSON decodes a plan and repeats its validation.
func (p *ExportPlan) UnmarshalJSON(data []byte) error {
	var decoded planJSON
	if err := json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	operation, err := unmarshalOperation(decoded.Operation)
	if err != nil {
		return err
	}
	plan, err := (&ExportPlan{decoded.Input, decoded.Output, decoded.Recipe, operation, decoded.VideoCodec, decoded.AudioCodec}).validated()
	if err != nil {
		return err
	}
	*p = *plan
	return nil
}

// marshalTagged encodes value as an object with its type tag first.
func marshalTagged(tag string, value any) (jsontext.Value, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	head := `{"type":"` + tag + `"`
	if string(body) == "{}" {
		return jsontext.Value(head + "}"), nil
	}
	return jsontext.Value(head + "," + string(body[1:])), nil
}

// tagOf reads the type tag of an internally tagged object and returns the object without it.
func tagOf(data jsontext.Value) (string, jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", nil, err
	}
	var tag string
	if err := json.Unmarshal(fields["type"], &tag); err != nil {
		return "", nil, Invalid("Expected a type tag")
	}
	delete(fields, "type")
	rest, err := json.Marshal(fields)
	return tag, rest, err
}

func unmarshalOperation(data jsontext.Value) (ExportOperation, error) {
	if len(data) == 0 || string(data) == "null" {
		return EncodeOperation{}, nil
	}
	tag, rest, err := tagOf(data)
	if err != nil {
		return nil, err
	}
	strict := json.RejectUnknownMembers(true)
	switch tag {
	case "encode":
		var op EncodeOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "transform":
		var raw struct {
			Recipe jsontext.Value `json:"recipe"`
		}
		if err := json.Unmarshal(rest, &raw, strict); err != nil {
			return nil, err
		}
		recipe, err := unmarshalTransform(raw.Recipe)
		return TransformOperation{Recipe: recipe}, err
	case "frame":
		var op FrameOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "gif":
		var op GifOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "waveform":
		var op WaveformOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "waveform_peaks":
		var op WaveformPeaksOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "storyboard":
		var op StoryboardOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "hls":
		var op HLSOperation
		return op, json.Unmarshal(rest, &op, strict)
	case "dash":
		var op DASHOperation
		return op, json.Unmarshal(rest, &op, strict)
	}
	return nil, Invalidf("Unknown export operation %q", tag)
}

// Export runs the plan now and returns its receipt. It dispatches [ExportEvent]s when events
// are enabled and writes no job receipt.
func (s *MediaService) Export(ctx context.Context, plan *ExportPlan) (*DiskExportResult, error) {
	return s.run(ctx, plan, nil)
}

// Queue dispatches the plan to the configured connection and queue. Read its receipt with
// [MediaService.Result].
func (s *MediaService) Queue(ctx context.Context, plan *ExportPlan) (queue.JobID, error) {
	return plan.Queue(ctx)
}

func (s *MediaService) run(ctx context.Context, plan *ExportPlan, attempt *QueuedAttempt) (*DiskExportResult, error) {
	if attempt != nil && s.config.Engine.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, s.config.Engine.Timeout, &Error{Kind: ErrTimeout, Limit: "queued export"})
		defer cancel()
	}
	s.emit(ctx, ExportEvent{Plan: plan, Attempt: attempt, State: ExportStarting})
	result, err := func() (*DiskExportResult, error) {
		var extras []*Media
		if op, ok := plan.operation.(TransformOperation); ok {
			for _, input := range op.Recipe.inputs() {
				staged, err := s.Open(ctx, input)
				if err != nil {
					return nil, deadlineError(ctx, err)
				}
				extras = append(extras, staged.Media)
			}
		}
		progress := func(p Progress) {
			s.emit(ctx, ExportEvent{Plan: plan, Attempt: attempt, State: ExportProgress, Progress: &p})
		}
		result, _, err := s.renderWith(ctx, plan.input, plan.output, layoutEntryDirectory, progress, plan.operation, func(media *Media, target, _ string) (*ExportResult, any, error) {
			for _, extra := range extras {
				extra.Engine = media.Engine
			}
			files, err := plan.render(media, extras, target)
			return files, nil, err
		})
		if err != nil {
			return nil, err
		}
		if attempt != nil {
			if err := s.record(ctx, attempt.JobID, JobResult{Completed: &CompletedJob{Attempt: attempt.Number, Result: *result}}); err != nil {
				receipt := DiskPath{Disk: s.config.ResultsDisk, Path: receiptPath(attempt.JobID)}
				return nil, &DiskPublicationError{Destination: receipt, Published: result.Files, Err: err}
			}
		}
		return result, nil
	}()
	switch {
	case err == nil:
		s.emit(ctx, ExportEvent{Plan: plan, Attempt: attempt, State: ExportCompleted, Result: result})
	case isKind(err, ErrCancelled):
		s.emit(ctx, ExportEvent{Plan: plan, Attempt: attempt, State: ExportCancelled})
	default:
		s.emit(ctx, ExportEvent{Plan: plan, Attempt: attempt, State: ExportFailed, Err: err, Published: PublishedFrom(err)})
	}
	return result, err
}

// deadlineError reports a queued export's own deadline as a timeout.
func deadlineError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && ctx.Err() == context.DeadlineExceeded {
		if e, ok := cause.(*Error); ok && e.Kind == ErrTimeout {
			return cause
		}
	}
	return err
}

// Execute runs a local exporter and publishes its complete inventory to a named disk. The
// render function writes its entry at target and returns every file it references. Use fresh,
// immutable names for children so an existing entry stays playable during the replacement.
func (s *MediaService) Execute(ctx context.Context, input, output DiskPath, render func(media *Media, target string) (*ExportResult, error)) (*DiskExportResult, error) {
	result, _, err := s.renderWith(ctx, input, output, layoutEntryDirectory, nil, nil, func(media *Media, target, _ string) (*ExportResult, any, error) {
		files, err := render(media, target)
		return files, nil, err
	})
	return result, err
}

// layout says how a render stages its files relative to the destination key.
type layout int

const (
	// layoutEntryDirectory stages the entry and its descendants together, as in ordinary
	// single-entry exports.
	layoutEntryDirectory layout = iota
	// layoutDiskKeys reproduces the disk's key hierarchy so references between sibling
	// directories resolve.
	layoutDiskKeys
)

func (l layout) split(key string) (prefix, entry string) {
	if l == layoutEntryDirectory {
		if i := strings.LastIndexByte(key, '/'); i >= 0 {
			return key[:i], key[i+1:]
		}
	}
	return "", key
}

func (s *MediaService) renderWith(ctx context.Context, input, output DiskPath, layout layout, progress func(Progress), operation ExportOperation,
	render func(media *Media, target, root string) (*ExportResult, any, error)) (*DiskExportResult, any, error) {
	if err := output.Validate(); err != nil {
		return nil, nil, err
	}
	if input == output {
		return nil, nil, Invalid("The export would replace its own input")
	}
	destination, err := output.Storage()
	if err != nil {
		return nil, nil, err
	}
	staged, err := s.Open(ctx, input)
	if err != nil {
		return nil, nil, deadlineError(ctx, err)
	}
	defer staged.workspace.Close()
	prefix, entry := layout.split(output.Path)
	media := staged.Media
	if progress != nil && s.config.EnableEvents {
		media.Engine = media.Engine.OnProgress(progress)
	}
	if err := media.Engine.check(); err != nil {
		return nil, nil, deadlineError(ctx, err)
	}
	dir := filepath.Join(filepath.Dir(staged.path), "export")
	target := filepath.Join(dir, entry)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, nil, ioError(err)
	}
	files, value, err := render(media, target, dir)
	if err == nil {
		err = media.Engine.check()
	}
	if err != nil {
		return nil, nil, deadlineError(ctx, err)
	}
	inventory, err := readInventory(dir, target, files)
	if err != nil {
		return nil, nil, err
	}
	var playback *DiskInventory
	if _, hls := operation.(HLSOperation); hls {
		presentation, err := OpenPresentation(target)
		if err != nil {
			return nil, nil, err
		}
		described, err := presentation.Inventory()
		if err != nil {
			return nil, nil, err
		}
		if playback, err = NewDiskInventory(output, described); err != nil {
			return nil, nil, err
		}
	}
	result, err := inventory.uploadUnder(ctx, destination, output, prefix, &input, s.config.ResultsDisk)
	if err != nil {
		return nil, nil, deadlineError(ctx, err)
	}
	result.Playback = playback
	return result, value, nil
}

// Publish publishes an existing local export, such as a finalizer's generated manifest. The
// entry and every file in the inventory must live in the entry's directory or below it.
func (s *MediaService) Publish(ctx context.Context, entry string, files *ExportResult, output DiskPath) (*DiskExportResult, error) {
	destination, err := output.Storage()
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(entry)
	inventory, err := readInventory(parent, entry, files)
	if err != nil {
		return nil, err
	}
	prefix, _ := layoutEntryDirectory.split(output.Path)
	return inventory.uploadUnder(ctx, destination, output, prefix, nil, s.config.ResultsDisk)
}

// inventory lists the files of a local export before any disk object is written. The entry
// comes last, so a reader can resolve every child as soon as the new entry becomes visible.
type inventory struct {
	root     string
	children []Artifact[string]
	entry    Artifact[string]
}

func readInventory(parent, entry string, result *ExportResult) (*inventory, error) {
	root, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, ioError(err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return nil, ioError(err)
	}
	known := map[string]Artifact[string]{}
	for _, file := range result.Artifacts {
		known[file.Path] = file
	}
	inv := &inventory{root: root}
	seen := map[string]bool{}
	found := false
	for _, path := range result.Files {
		relative, err := filepath.Rel(parent, path)
		if err != nil || filepath.IsAbs(relative) || strings.HasPrefix(relative, "..") || (parent == "." && filepath.IsAbs(path)) {
			return nil, Invalid("Artifact outside the export directory")
		}
		key := filepath.ToSlash(relative)
		if err := validateKey(key); err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil, ioError(err)
		}
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			real, err = filepath.Abs(real)
		}
		if err != nil {
			return nil, ioError(err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 || real != filepath.Join(root, key) || seen[key] {
			return nil, Invalid("Expected a distinct nonempty regular file in the export directory")
		}
		seen[key] = true
		object, ok := known[path]
		if !ok {
			object = Artifact[string]{Role: RoleOutput}
		}
		object.Path = key
		object.Bytes = uint64(info.Size())
		// The disk transfer creates a new, owned copy even when the local source was borrowed.
		object.Owned = true
		if path == entry {
			inv.entry, found = object, true
		} else {
			inv.children = append(inv.children, object)
		}
	}
	if !found {
		return nil, Invalid("The export inventory omits its entry")
	}
	return inv, nil
}

func (inv *inventory) uploadUnder(ctx context.Context, target *storage.Disk, output DiskPath, prefix string, input *DiskPath, resultsDisk string) (*DiskExportResult, error) {
	type transfer struct {
		artifact Artifact[string]
		path     string
	}
	var transfers []transfer
	for _, artifact := range inv.children {
		path := artifact.Path
		if prefix != "" {
			path = prefix + "/" + path
		}
		if path == output.Path {
			return nil, Invalid("Child artifact collides with the entry")
		}
		if input != nil && input.Disk == output.Disk && input.Path == path {
			return nil, Invalid("Child artifact would overwrite its input")
		}
		transfers = append(transfers, transfer{artifact, path})
	}
	transfers = append(transfers, transfer{inv.entry, output.Path})
	var bytes uint64
	for _, t := range transfers {
		if output.Disk == resultsDisk && strings.HasPrefix(t.path, "ffmpeg/jobs/") {
			return nil, Invalid("Job receipt paths are reserved on the results disk")
		}
		if bytes+t.artifact.Bytes < bytes {
			return nil, Invalid("The export size exceeds the supported range")
		}
		bytes += t.artifact.Bytes
	}
	source, err := localDisk(ctx, inv.root)
	if err != nil {
		return nil, err
	}
	result := &DiskExportResult{Output: output, Bytes: bytes, Files: []DiskPath{}}
	for _, t := range transfers {
		file := DiskPath{Disk: output.Disk, Path: t.path}
		if err := source.CopyToDisk(ctx, t.artifact.Path, target, file.Path); err != nil {
			return nil, &DiskPublicationError{Destination: file, Published: result.Files, Err: deadlineError(ctx, err)}
		}
		artifact := Artifact[DiskPath]{Path: file, Bytes: t.artifact.Bytes, Role: t.artifact.Role, Owned: t.artifact.Owned, Groups: t.artifact.Groups}
		result.Artifacts = append(result.Artifacts, artifact)
		result.Files = append(result.Files, file)
	}
	return result, nil
}

// ExportJob runs an [ExportPlan] on a queue worker and records its [JobResult] under the job
// ID. The worker retries processing and storage errors with the configured retry policy.
// Configure a shared cache store when workers run in separate processes, so duplicate
// deliveries share the same lock. A completed receipt suppresses later deliveries of the same
// job.
type ExportJob struct {
	// Plan holds the plan encrypted with the application key, so only the encrypted string
	// enters a job, batch, chain or failed-job payload.
	Plan string `json:"plan"`
	// Options holds the retry and timeout settings read when the job was created.
	Options queue.Options `json:"options"`
}

// NewExportJob wraps a plan in a job, encrypting the plan with the application key.
func NewExportJob(ctx context.Context, plan *ExportPlan) (ExportJob, error) {
	sealed, err := seal(ctx, plan)
	if err != nil {
		return ExportJob{}, err
	}
	return ExportJob{Plan: sealed, Options: From(ctx).config.jobOptions()}, nil
}

// JobName names the job in queue payloads.
func (ExportJob) JobName() string { return "laravel-ffmpeg.export.v1" }

// JobOptions returns the retry and timeout settings.
func (j ExportJob) JobOptions() queue.Options { return j.Options }

// Dispatch dispatches the job to the configured FFmpeg connection and queue.
func (j ExportJob) Dispatch(ctx context.Context) (queue.JobID, error) {
	return pending(ctx).Dispatch(ctx, j)
}

// pending places a dispatch on the configured FFmpeg connection and queue.
func pending(ctx context.Context) *queue.PendingDispatch {
	cfg := From(ctx).config
	return queue.OnConnection(cfg.QueueConnection).OnQueue(cfg.Queue)
}

// Handle runs the plan and records the receipt, unless an earlier delivery completed it.
func (j ExportJob) Handle(ctx context.Context) error {
	service := From(ctx)
	attempt := queue.AttemptOf(ctx)
	plan, err := unseal[ExportPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	return withExportLock(ctx, "job:"+string(attempt.ID()), service.config.workerTimeout(), func(ctx context.Context) error {
		if done, err := service.completed(ctx, attempt.ID()); done || err != nil {
			return err
		}
		_, err := service.run(ctx, plan, &QueuedAttempt{JobID: attempt.ID(), Number: attempt.Number()})
		return err
	})
}

// Failed records the failed receipt, unless an earlier delivery completed the job.
func (j ExportJob) Failed(ctx context.Context, failure error) error {
	service := From(ctx)
	attempt := queue.AttemptOf(ctx)
	plan, err := unseal[ExportPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	return service.recordFailure(ctx, attempt, plan.output, failure)
}

func (s *MediaService) recordFailure(ctx context.Context, attempt *queue.Attempt, output DiskPath, failure error) error {
	return withExportLock(ctx, "job:"+string(attempt.ID()), s.config.workerTimeout(), func(ctx context.Context) error {
		if done, err := s.completed(ctx, attempt.ID()); done || err != nil {
			return err
		}
		published := PublishedFrom(failure)
		if published == nil {
			published = []DiskPath{}
		}
		return s.record(ctx, attempt.ID(), JobResult{Failed: &FailedJob{Attempt: attempt.Number(), Output: output, Published: published}})
	})
}

// seal encrypts value's JSON with the application key.
func seal(ctx context.Context, value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return crypt.EncryptString(ctx, string(data))
}

// unseal decrypts and decodes a sealed value, which repeats its validation.
func unseal[T any](ctx context.Context, sealed string) (*T, error) {
	data, err := crypt.DecryptString(ctx, sealed)
	if err != nil {
		return nil, err
	}
	value := new(T)
	if err := json.Unmarshal([]byte(data), value); err != nil {
		return nil, err
	}
	return value, nil
}
