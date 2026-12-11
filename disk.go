package ffmpeg

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"go.laravel.com/queue"
	"go.laravel.com/web"
)

// DiskSource is a named input whose encoder settings are chained before choosing a
// destination. Create it with [MediaService.FromDisk] or [MediaService.FromDefault]. It
// embeds the [Output] settings, so every encoder method is available on it.
type DiskSource struct {
	*Output
	service *MediaService
	input   DiskPath
	err     error
}

// FromDisk begins an export from a named disk without opening the source, which may be
// uploaded after the plan is built.
func (s *MediaService) FromDisk(disk, path string) *DiskSource {
	input, err := NewDiskPath(disk, path)
	return &DiskSource{Output: NewOutput(), service: s, input: input, err: err}
}

// FromDefault begins an export on the application's default disk. The plan captures the
// disk's name now, so a worker uses the same disk later.
func (s *MediaService) FromDefault(ctx context.Context, path string) *DiskSource {
	input, err := onDefault(ctx, path)
	return &DiskSource{Output: NewOutput(), service: s, input: input, err: err}
}

// Encode applies a reusable configuration function to the source's current settings.
func (d *DiskSource) Encode(configure func(*Output) *Output) *DiskSource {
	d.Output = configure(d.Output)
	return d
}

// To finishes the plan under another key on the source disk.
func (d *DiskSource) To(path string) (*DiskExport, error) {
	return d.ToDisk(d.input.Disk, path)
}

// ToDisk validates the complete plan, including the options of the destination's extension.
func (d *DiskSource) ToDisk(disk, path string) (*DiskExport, error) {
	if d.err != nil {
		return nil, d.err
	}
	recipe, err := d.Output.Recipe()
	if err != nil {
		return nil, err
	}
	output, err := NewDiskPath(disk, path)
	if err != nil {
		return nil, err
	}
	plan, err := ExportPlanFromRecipe(d.input, output, recipe)
	if err != nil {
		return nil, err
	}
	return &DiskExport{service: d.service, plan: plan}, nil
}

// DiskExport is a validated single-output export. Processing starts with [DiskExport.Run] or
// on a queue worker.
type DiskExport struct {
	service *MediaService
	plan    *ExportPlan
}

// Plan returns the serializable plan.
func (e *DiskExport) Plan() *ExportPlan { return e.plan }

// Run stages the source, encodes it and publishes the result to the named destination.
func (e *DiskExport) Run(ctx context.Context) (*DiskExportResult, error) {
	return e.service.Export(ctx, e.plan)
}

// Queue dispatches the export with the configured FFmpeg queue settings.
func (e *DiskExport) Queue(ctx context.Context) (queue.JobID, error) {
	return e.plan.Queue(ctx)
}

// Job returns the queue job for custom placement, delays, chains or batches.
func (e *DiskExport) Job(ctx context.Context) (ExportJob, error) {
	return NewExportJob(ctx, e.plan)
}

// OpenDisk stages a file by disk name and key.
func (s *MediaService) OpenDisk(ctx context.Context, disk, path string) (*StagedMedia, error) {
	input, err := NewDiskPath(disk, path)
	if err != nil {
		return nil, err
	}
	return s.Open(ctx, input)
}

// OpenDefault stages a file from the application's default disk.
func (s *MediaService) OpenDefault(ctx context.Context, path string) (*StagedMedia, error) {
	input, err := onDefault(ctx, path)
	if err != nil {
		return nil, err
	}
	return s.Open(ctx, input)
}

// OpenSequence stages only the requested numbered objects of pattern, such as
// frames/frame-%04d.png, from its disk. See [Engine.OpenSequence] for the arguments.
func (s *MediaService) OpenSequence(ctx context.Context, pattern DiskPath, count int, rate string, start int) (*Media, error) {
	if err := pattern.Validate(); err != nil {
		return nil, err
	}
	seq, err := newSequence(pattern.Path, count, rate, start)
	if err != nil {
		return nil, err
	}
	engine := s.scoped(ctx)
	work, err := NewWorkspace(engine)
	if err != nil {
		return nil, err
	}
	staged, err := localDisk(ctx, work.Path())
	if err != nil {
		work.Close()
		return nil, err
	}
	source, err := pattern.Storage()
	if err != nil {
		work.Close()
		return nil, err
	}
	for offset := range count {
		if err := engine.check(); err != nil {
			work.Close()
			return nil, err
		}
		if err := source.CopyToDisk(ctx, filepath.ToSlash(seq.source(offset)), staged, seq.stagedName(offset)); err != nil {
			work.Close()
			return nil, err
		}
	}
	media, err := seq.finish(engine, work)
	if err != nil {
		work.Close()
		return nil, err
	}
	media.origin = &origin{hashOf("disk-sequence", pattern.Disk, media.origin.id), "[image sequence]"}
	return media, nil
}

// OpenUpload copies a validated upload into a private workspace, so the media stays usable
// after the request ends and Laravel removes the request's temporary files.
func (e *Engine) OpenUpload(upload *web.Upload) (*Media, error) {
	work, err := NewWorkspace(e)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(work.Path(), "upload")
	err = func() error {
		source, err := upload.Open()
		if err != nil {
			return ioError(err)
		}
		defer source.Close()
		target, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return ioError(err)
		}
		if _, err := io.Copy(target, source); err != nil {
			target.Close()
			return ioError(err)
		}
		if err := target.Close(); err != nil {
			return ioError(err)
		}
		return rejectManifestContent(path)
	}()
	if err != nil {
		work.Close()
		return nil, err
	}
	media := prepared(e, work, path, "[upload]", nil)
	media.origin = &origin{hashOf("upload", upload.Name, path), "[upload]"}
	return media, nil
}

// DiskLoudnessResult holds the loudness measurements with the disk receipt.
type DiskLoudnessResult struct {
	// Export is the receipt of the published audio file.
	Export *DiskExportResult
	// Measurement holds the statistics of the measurement pass.
	Measurement *LoudnessStats
	// Normalization holds the statistics of the normalization pass.
	Normalization *LoudnessStats
	// RequestedMode is linear or dynamic.
	RequestedMode string
	// SampleRate is the sample rate of the normalized audio in hertz.
	SampleRate int
}

// ActualMode returns the normalization mode FFmpeg used, which can be dynamic even when linear
// was requested.
func (r *DiskLoudnessResult) ActualMode() string { return r.Normalization.Mode }

// DiskWaveformPeaksResult holds the decoded peaks with the disk receipt.
type DiskWaveformPeaksResult struct {
	// Export is the receipt of the published JSON file.
	Export *DiskExportResult
	// Peaks holds the peaks written to the JSON file.
	Peaks *WaveformPeaks
}

// NormalizeLoudness normalizes and publishes an audio track. The receipt and the measurements
// come from one render. A nil configure keeps the default targets.
func (s *MediaService) NormalizeLoudness(ctx context.Context, input, output DiskPath, configure func(*Loudness) *Loudness) (*DiskLoudnessResult, error) {
	configure = orUnchanged(configure)
	audio, err := compositionAudioOnly(output.Path)
	if err != nil {
		return nil, err
	}
	if !audio {
		if err := validateOperation(EncodeOperation{}, output); err != nil {
			return nil, err
		}
	}
	export, value, err := s.renderWith(ctx, input, output, layoutEntryDirectory, nil, nil, func(media *Media, target, _ string) (*ExportResult, any, error) {
		result, err := configure(media.NormalizeLoudness()).Save(target)
		if err != nil {
			return nil, nil, err
		}
		return result.Export, result, nil
	})
	if err != nil {
		return nil, err
	}
	local := value.(*LoudnessResult)
	return &DiskLoudnessResult{Export: export, Measurement: local.Measurement, Normalization: local.Normalization,
		RequestedMode: local.RequestedMode, SampleRate: local.SampleRate}, nil
}

// WaveformPeaks publishes the waveform JSON and returns the same decoded peaks. A nil configure
// keeps the default settings.
func (s *MediaService) WaveformPeaks(ctx context.Context, input, output DiskPath, samplesPerBucket uint64, configure func(*Peaks) *Peaks) (*DiskWaveformPeaksResult, error) {
	configure = orUnchanged(configure)
	if err := validateOperation(WaveformPeaksOperation{SamplesPerBucket: samplesPerBucket}, output); err != nil {
		return nil, err
	}
	export, value, err := s.renderWith(ctx, input, output, layoutEntryDirectory, nil, nil, func(media *Media, target, _ string) (*ExportResult, any, error) {
		result, err := configure(media.WaveformPeaks(samplesPerBucket)).Save(target)
		if err != nil {
			return nil, nil, err
		}
		return result.Export, result.Peaks, nil
	})
	if err != nil {
		return nil, err
	}
	return &DiskWaveformPeaksResult{Export: export, Peaks: value.(*WaveformPeaks)}, nil
}

// Storyboard publishes each numbered sheet on the disk of the VTT, then the VTT entry. Use a
// fresh sheet prefix when replacing a storyboard that might still be playing. A nil configure
// keeps the default 5 by 5 grid.
func (s *MediaService) Storyboard(ctx context.Context, input, sheets, vtt DiskPath, every float64, configure func(*Storyboard) *Storyboard) (*DiskExportResult, error) {
	configure = orUnchanged(configure)
	if err := sheets.Validate(); err != nil {
		return nil, err
	}
	if err := vtt.Validate(); err != nil {
		return nil, err
	}
	if sheets.Disk != vtt.Disk || !equalFoldASCII(vtt.extension(), "vtt") {
		return nil, Invalid("Choose a sheet pattern and a .vtt entry on the same disk")
	}
	result, _, err := s.renderWith(ctx, input, vtt, layoutDiskKeys, nil, nil, func(media *Media, target, root string) (*ExportResult, any, error) {
		files, err := configure(media.Storyboard(every)).VTT(target).Save(filepath.Join(root, filepath.FromSlash(sheets.Path)))
		return files, nil, err
	})
	return result, err
}

// orUnchanged returns configure, or a function that returns its argument when configure is nil.
func orUnchanged[T any](configure func(T) T) func(T) T {
	if configure == nil {
		return func(v T) T { return v }
	}
	return configure
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i]|0x20, b[i]|0x20
		if x != y {
			return false
		}
	}
	return true
}
