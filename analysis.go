package ffmpeg

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	json "encoding/json/v2"
)

// Waveform renders the first audio track as a single waveform image with FFmpeg's
// showwavespic filter. [Media.Waveform] creates it.
type Waveform struct {
	Geometry[*Waveform]
	media        *Media
	width        int
	height       int
	colors       []string
	processing   processing
	videoFilters filterList
}

// Waveform starts a [Waveform] image of width by height pixels, drawn in blue unless
// [Waveform.Colors] changes it.
func (m *Media) Waveform(width, height int) *Waveform {
	w := &Waveform{media: m, width: width, height: height, colors: []string{"blue"}}
	w.Geometry = newGeometry(w, &w.videoFilters)
	return w
}

// Colors replaces the drawing colors, which default to blue. showwavespic uses one color
// per channel; each is a name or an RGB or RGBA hex value with a # or 0x prefix.
func (w *Waveform) Colors(colors ...string) *Waveform { w.colors = colors; return w }

// Clip draws only duration seconds of audio from start seconds; nil continues to the end.
func (w *Waveform) Clip(start float64, duration *float64) *Waveform {
	w.processing.clip = &clip{start, duration}
	return w
}

// AudioFilter appends an FFmpeg audio filter. Audio filters run before the clip, so their
// timestamps are source times.
func (w *Waveform) AudioFilter(expression string) *Waveform {
	w.processing.filters.push(expression)
	return w
}

// VideoFilter appends an FFmpeg video filter that processes the rendered waveform image.
// Geometry methods add to the same chain in call order.
func (w *Waveform) VideoFilter(expression string) *Waveform {
	w.videoFilters.push(expression)
	return w
}

// Inspect describes the FFmpeg pass for a PNG without accessing files or running processes.
func (w *Waveform) Inspect() (*TransformInspection, error) { return w.InspectFor("waveform.png") }

// InspectFor describes the FFmpeg pass for saving to dest without accessing files or
// running processes. The extension of dest selects PNG or JPEG encoding.
func (w *Waveform) InspectFor(dest string) (*TransformInspection, error) {
	pass, err := w.command(files{}, dest)
	if err != nil {
		return nil, err
	}
	return describe(w.media, []TransformPass{pass}), nil
}

func (w *Waveform) command(fs files, dest string) (TransformPass, error) {
	encoder, err := imageCodec(dest)
	if err != nil {
		return TransformPass{}, err
	}
	valid := w.width > 0 && w.height > 0 && len(w.colors) > 0
	for _, color := range w.colors {
		valid = valid && validColor(color)
	}
	if !valid {
		return TransformPass{}, Invalid("Waveform images require positive dimensions and valid colors")
	}
	audio, err := w.processing.filters.checked()
	if err != nil {
		return TransformPass{}, err
	}
	chain := append([]string{}, audio...)
	if c := w.processing.clip; c != nil {
		filter, err := c.filter(true)
		if err != nil {
			return TransformPass{}, err
		}
		chain = append(chain, filter)
	}
	chain = append(chain, fmt.Sprintf("showwavespic=s=%dx%d:colors=%s", w.width, w.height, strings.Join(w.colors, "|")))
	video, err := w.videoFilters.checked()
	if err != nil {
		return TransformPass{}, err
	}
	chain = append(chain, video...)
	args, err := fs.input(w.media, 0)
	if err != nil {
		return TransformPass{}, err
	}
	args = append(args, "-filter_complex", "[0:a:0]"+strings.Join(chain, ",")+"[waveform]", "-map", "[waveform]",
		"-frames:v", "1", "-update", "1")
	args = append(args, imageArgs(encoder)...)
	out, err := fs.output(dest)
	if err != nil {
		return TransformPass{}, err
	}
	return TransformPass{PhaseEncoding, append(args, out)}, nil
}

// Save renders the waveform and publishes it at destination, which needs a .png, .jpg or
// .jpeg extension. The image format and dimensions are checked before publication.
func (w *Waveform) Save(destination string) (*ExportResult, error) {
	work, err := stage(w.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	pass, err := w.command(files{work}, destination)
	if err != nil {
		return nil, err
	}
	// showwavespic emits a single timestamp irrespective of the source length.
	if _, err := pass.run(w.media, 0, 1, 1); err != nil {
		return nil, err
	}
	if err := w.media.Engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	encoder, _ := imageCodec(destination)
	if _, _, err := imageDimensions(w.media, staged, encoder); err != nil {
		return nil, err
	}
	return publish(w.media, work, staged, destination)
}

// WaveformPeaks is version 1 waveform data, compatible with the JSON of Laravel PHP and
// Laravel Rust. Each channel contains one signed [minimum, maximum] pair per bucket.
type WaveformPeaks struct {
	// Version is the format version, always 1.
	Version int `json:"version"`
	// Encoding is the sample encoding of the extrema, always signed-16-bit.
	Encoding string `json:"encoding"`
	// SampleRate is the sample rate of the decoded audio track in hertz.
	SampleRate int `json:"sampleRate"`
	// InputChannels is the number of channels in the audio track before any mono downmix.
	InputChannels int `json:"inputChannels"`
	// AudioTrack is the zero-based index of the analyzed track among the audio streams.
	AudioTrack int `json:"audioTrack"`
	// ChannelMode is mono when the channels were mixed into one, or separate when each
	// channel keeps its own extrema.
	ChannelMode string `json:"channelMode"`
	// Frames is the number of decoded sample frames, after clipping and filters.
	Frames uint64 `json:"frames"`
	// Duration is the length of the decoded audio in seconds, computed from Frames and
	// SampleRate.
	Duration float64 `json:"duration"`
	// SamplesPerBucket is the fixed number of sample frames per bucket, or nil when
	// [Peaks.Buckets] requested a bucket count instead.
	SamplesPerBucket *uint64 `json:"samplesPerBucket"`
	// BucketCount is the number of buckets in each channel.
	BucketCount int `json:"bucketCount"`
	// BucketFrames holds the number of sample frames in each bucket.
	BucketFrames []uint64 `json:"bucketFrames"`
	// BucketDurations holds the length of each bucket in seconds.
	BucketDurations []float64 `json:"bucketDurations"`
	// Channels holds the extrema grouped by channel, then by bucket, as signed 16-bit
	// [minimum, maximum] pairs.
	Channels [][][2]int16 `json:"channels"`
}

// Peaks decodes one audio track to signed 16-bit PCM and reports the minimum and maximum
// sample of each bucket. [Media.WaveformPeaks] creates it.
type Peaks struct {
	media      *Media
	width      uint64
	target     *int
	mono       bool
	track      int
	processing processing
}

// WaveformPeaksResult holds waveform peaks together with the receipt of their published
// JSON file.
type WaveformPeaksResult struct {
	// Export is the receipt of the JSON file.
	Export *ExportResult
	// Peaks holds the peaks written to the JSON file.
	Peaks *WaveformPeaks
}

type pcmFormat struct {
	rate, channels int
	layout         string
}

// WaveformPeaks starts a [Peaks] builder that reads the first audio track in buckets of
// samplesPerBucket sample frames, keeping the channels separate.
func (m *Media) WaveformPeaks(samplesPerBucket uint64) *Peaks {
	return &Peaks{media: m, width: samplesPerBucket}
}

// AudioTrack selects the audio track by its zero-based index among the audio streams.
// Defaults to the first audio track.
func (p *Peaks) AudioTrack(track int) *Peaks { p.track = track; return p }

// Mono mixes all channels into one with equal weights, using FFmpeg's pan filter. Off by
// default, which keeps separate extrema for each channel.
func (p *Peaks) Mono(enable ...bool) *Peaks { p.mono = enabled(enable); return p }

// Buckets splits the audio into this many buckets of nearly equal length instead of a fixed
// number of samples per bucket. It accepts 1 to 100,000; audio with fewer frames than count
// returns one bucket per frame.
func (p *Peaks) Buckets(count int) *Peaks { p.target = &count; return p }

// Clip analyzes only duration seconds from start seconds; nil continues to the end.
func (p *Peaks) Clip(start float64, duration *float64) *Peaks {
	p.processing.clip = &clip{start, duration}
	return p
}

// AudioFilter appends an FFmpeg audio filter. Audio filters run before the clip and the
// mono downmix, so their timestamps are source times.
func (p *Peaks) AudioFilter(expression string) *Peaks {
	p.processing.filters.push(expression)
	return p
}

func (p *Peaks) validateSettings() error {
	if p.width == 0 || p.track < 0 || (p.target != nil && (*p.target <= 0 || *p.target > 100_000)) {
		return Invalid("Peaks require positive samples per bucket and at most 100000 buckets")
	}
	if _, err := p.processing.filters.checked(); err != nil {
		return err
	}
	if c := p.processing.clip; c != nil {
		return c.validate()
	}
	return nil
}

// Inspect describes the PCM decode pass without probing the source or running FFmpeg.
func (p *Peaks) Inspect() (*TransformInspection, error) { return p.InspectFor("peaks.json") }

// InspectFor describes the PCM decode pass without probing the source or running FFmpeg.
// The sample rate, channel count and mono weights appear as placeholders; the destination
// is unused.
func (p *Peaks) InspectFor(string) (*TransformInspection, error) {
	if err := p.validateSettings(); err != nil {
		return nil, err
	}
	pass, err := p.command(files{}, nil)
	if err != nil {
		return nil, err
	}
	return describe(p.media, []TransformPass{pass}), nil
}

// AnalyzeFor resolves the selected audio track's sample rate, layout and downmix
// coefficients with FFprobe, then describes the decode pass.
func (p *Peaks) AnalyzeFor(string) (*TransformInspection, error) {
	if err := p.validateSettings(); err != nil {
		return nil, err
	}
	metadata, err := probeSource(p.media)
	if err != nil {
		return nil, err
	}
	format, err := p.pcmFormat(metadata)
	if err != nil {
		return nil, err
	}
	pass, err := p.command(files{}, format)
	if err != nil {
		return nil, err
	}
	return describe(p.media, []TransformPass{pass}), nil
}

func (p *Peaks) command(fs files, format *pcmFormat) (TransformPass, error) {
	chain := append([]string{}, p.processing.filters.entries...)
	args, err := fs.input(p.media, 0)
	if err != nil {
		return TransformPass{}, err
	}
	if p.mono {
		terms := "[channel-weights]"
		if format != nil {
			coeff := formatFloat(1 / float64(format.channels))
			parts := make([]string, format.channels)
			for n := range parts {
				parts[n] = fmt.Sprintf("%s*c%d", coeff, n)
			}
			terms = strings.Join(parts, "+")
		}
		chain = append(chain, "pan=mono|c0="+terms)
	}
	if len(chain) > 0 {
		args = append(args, "-af", strings.Join(chain, ","))
	}
	rate := "[sample-rate]"
	if format != nil {
		rate = strconv.Itoa(format.rate)
	}
	args = append(args, "-map", fmt.Sprintf("0:a:%d", p.track), "-vn", "-sn", "-dn", "-c:a", "pcm_s16le", "-ar", rate)
	if format != nil && format.layout != "" && !p.mono {
		args = append(args, "-ch_layout", format.layout)
	} else {
		channels := "[channels]"
		switch {
		case p.mono:
			channels = "1"
		case format != nil:
			channels = strconv.Itoa(format.channels)
		}
		args = append(args, "-ac", channels)
	}
	if c := p.processing.clip; c != nil {
		if args, err = c.outputArgs(args); err != nil {
			return TransformPass{}, err
		}
	}
	args = append(args, "-f", "s16le", fs.artifact("decoded.s16le", "[decoded-pcm]"))
	return TransformPass{PhaseAnalysis, args}, nil
}

func (p *Peaks) pcmFormat(metadata *ProbeResult) (*pcmFormat, error) {
	streams := metadata.AudioStreams()
	if p.track >= len(streams) {
		return nil, Invalid("The selected audio track does not exist")
	}
	stream := streams[p.track]
	rate, ok := stream.SampleRate()
	if !ok {
		return nil, Invalid("The audio track requires a known sample rate")
	}
	channels, ok := stream.Channels()
	if !ok || channels < 1 || channels > 64 {
		return nil, Invalid("Audio tracks must have between 1 and 64 channels")
	}
	layout, _ := stream.text("channel_layout")
	if layout == "unknown" {
		layout = ""
	}
	if _, inner, ok := strings.Cut(layout, " channels ("); ok && strings.HasSuffix(inner, ")") {
		layout = strings.TrimSuffix(inner, ")")
	}
	return &pcmFormat{rate, channels, layout}, nil
}

// Get decodes the selected track and returns the peaks in memory without writing a file.
// It fails when the result would exceed 100,000 buckets across all channels.
func (p *Peaks) Get() (*WaveformPeaks, error) {
	work, err := stage(p.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	if err := p.validateSettings(); err != nil {
		return nil, err
	}
	metadata, err := probeSource(p.media)
	if err != nil {
		return nil, err
	}
	format, err := p.pcmFormat(metadata)
	if err != nil {
		return nil, err
	}
	channels := format.channels
	if p.mono {
		channels = 1
	}
	pass, err := p.command(files{work}, format)
	if err != nil {
		return nil, err
	}
	var duration float64
	if d, ok := metadata.Duration(); ok && len(p.processing.filters.entries) == 0 {
		duration = p.processing.estimate(d)
	}
	if _, err := pass.run(p.media, duration, 1, 1); err != nil {
		return nil, err
	}
	if err := p.media.Engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	pcm := filepath.Join(work.Path(), "decoded.s16le")
	info, err := os.Stat(pcm)
	if err != nil {
		return nil, ioError(err)
	}
	frameBytes := uint64(channels * 2)
	if uint64(info.Size())%frameBytes != 0 {
		return nil, Invalid("The PCM stream has an incomplete frame")
	}
	frames := uint64(info.Size()) / frameBytes
	count := ceilDivZero(frames, p.width)
	if p.target != nil {
		count = min(frames, uint64(*p.target))
	}
	if count > uint64(100_000/channels) {
		return nil, Invalid("Peaks exceed 100000 channel buckets; request fewer buckets")
	}
	file, err := os.Open(pcm)
	if err != nil {
		return nil, ioError(err)
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 32768)
	data := make([][][2]int16, channels)
	lengths := make([]uint64, 0, count)
	buffer := make([]byte, 32768/frameBytes*frameBytes)
	for i := range count {
		length := min(p.width, frames-i*p.width)
		if p.target != nil {
			length = frames / count
			if i < frames%count {
				length++
			}
		}
		lengths = append(lengths, length)
		extrema := make([][2]int16, channels)
		for ch := range extrema {
			extrema[ch] = [2]int16{math.MaxInt16, math.MinInt16}
		}
		for remaining := length; remaining > 0; {
			if err := p.media.Engine.check(); err != nil {
				return nil, err
			}
			read := min(remaining, uint64(len(buffer))/frameBytes)
			chunk := buffer[:read*frameBytes]
			if _, err := io.ReadFull(reader, chunk); err != nil {
				return nil, ioError(err)
			}
			for offset := 0; offset < len(chunk); offset += 2 {
				ch := offset / 2 % channels
				value := int16(binary.LittleEndian.Uint16(chunk[offset:]))
				extrema[ch][0] = min(extrema[ch][0], value)
				extrema[ch][1] = max(extrema[ch][1], value)
			}
			remaining -= read
		}
		for ch, peak := range extrema {
			data[ch] = append(data[ch], peak)
		}
	}
	durations := make([]float64, len(lengths))
	for i, n := range lengths {
		durations[i] = float64(n) / float64(format.rate)
	}
	peaks := &WaveformPeaks{
		Version:         1,
		Encoding:        "signed-16-bit",
		SampleRate:      format.rate,
		InputChannels:   format.channels,
		AudioTrack:      p.track,
		ChannelMode:     "separate",
		Frames:          frames,
		Duration:        float64(frames) / float64(format.rate),
		BucketCount:     int(count),
		BucketFrames:    lengths,
		BucketDurations: durations,
		Channels:        data,
	}
	if p.mono {
		peaks.ChannelMode = "mono"
	}
	if p.target == nil {
		peaks.SamplesPerBucket = new(p.width)
	}
	return peaks, nil
}

func ceilDivZero(a, b uint64) uint64 {
	if a == 0 {
		return 0
	}
	return ceilDiv(a, b)
}

// Save computes the peaks, publishes them as version 1 JSON at destination and returns them
// with the file receipt.
func (p *Peaks) Save(destination string) (*WaveformPeaksResult, error) {
	peaks, err := p.Get()
	if err != nil {
		return nil, err
	}
	work, err := NewWorkspace(p.media.Engine)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	data, err := json.Marshal(peaks)
	if err != nil {
		return nil, Invalid(err.Error())
	}
	staged := filepath.Join(work.Path(), "peaks.json")
	if err := os.WriteFile(staged, data, 0o600); err != nil {
		return nil, ioError(err)
	}
	result, err := publish(p.media, work, staged, destination)
	if err != nil {
		return nil, err
	}
	return &WaveformPeaksResult{Export: result, Peaks: peaks}, nil
}

// LoudnessStats holds the statistics from one run of FFmpeg's loudnorm filter. Values that
// FFmpeg reports as infinite or NaN, as it can for silence, are nil.
type LoudnessStats struct {
	// InputIntegrated is the integrated loudness of the input in LUFS (input_i).
	InputIntegrated *float64
	// InputTruePeak is the true peak of the input in dBTP (input_tp).
	InputTruePeak *float64
	// InputRange is the loudness range of the input in LU (input_lra).
	InputRange *float64
	// InputThreshold is the gating threshold of the input in LUFS (input_thresh).
	InputThreshold *float64
	// OutputIntegrated is the integrated loudness of the output in LUFS (output_i).
	OutputIntegrated *float64
	// OutputTruePeak is the true peak of the output in dBTP (output_tp).
	OutputTruePeak *float64
	// OutputRange is the loudness range of the output in LU (output_lra).
	OutputRange *float64
	// OutputThreshold is the gating threshold of the output in LUFS (output_thresh).
	OutputThreshold *float64
	// TargetOffset is the gain offset in LU that loudnorm suggests for a second pass
	// (target_offset). The normalization pass feeds it back as the offset option.
	TargetOffset *float64
	// Mode is the normalization type FFmpeg used: linear or dynamic.
	Mode string
}

func loudnessStats(text string) (*LoudnessStats, error) {
	// FFmpeg writes diagnostics around a standalone JSON report to stderr.
	start, end := strings.LastIndex(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < 0 || start >= end {
		return nil, Invalid("Missing loudness report")
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(text[start:end+1]), &report); err != nil {
		return nil, Invalid("Invalid loudness report")
	}
	var failure error
	read := func(key string) *float64 {
		value, ok := report[key]
		if !ok {
			failure = cmpOr(failure, Invalid("Missing loudness statistic "+key))
			return nil
		}
		if s, ok := value.(string); ok && listed("-inf +inf inf nan", strings.ToLower(s)) {
			return nil
		}
		n, ok := fieldNumber(value, true)
		if !ok {
			failure = cmpOr(failure, Invalid("Invalid loudness statistic "+key))
			return nil
		}
		return &n
	}
	stats := &LoudnessStats{
		InputIntegrated:  read("input_i"),
		InputTruePeak:    read("input_tp"),
		InputRange:       read("input_lra"),
		InputThreshold:   read("input_thresh"),
		OutputIntegrated: read("output_i"),
		OutputTruePeak:   read("output_tp"),
		OutputRange:      read("output_lra"),
		OutputThreshold:  read("output_thresh"),
		TargetOffset:     read("target_offset"),
	}
	if failure != nil {
		return nil, failure
	}
	mode, _ := report["normalization_type"].(string)
	if mode != "linear" && mode != "dynamic" {
		return nil, Invalid("Invalid loudness normalization mode")
	}
	stats.Mode = mode
	return stats, nil
}

func cmpOr(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

// Silent reports whether the input has neither a finite integrated loudness nor a finite
// true peak, as FFmpeg reports for silence.
func (s *LoudnessStats) Silent() bool { return s.InputIntegrated == nil && s.InputTruePeak == nil }

// Finite reports whether the input integrated loudness, true peak, loudness range,
// threshold and target offset are all finite.
func (s *LoudnessStats) Finite() bool {
	return s.InputIntegrated != nil && s.InputTruePeak != nil && s.InputRange != nil &&
		s.InputThreshold != nil && s.TargetOffset != nil
}

func (s *LoudnessStats) measurements() string {
	if !s.Finite() {
		return ""
	}
	i, tp, lra, thresh, offset := *s.InputIntegrated, *s.InputTruePeak, *s.InputRange, *s.InputThreshold, *s.TargetOffset
	if i < -99 || i > 0 || tp < -99 || tp > 99 || lra < 0 || lra > 99 || thresh < -99 || thresh > 0 || math.Abs(offset) > 99 {
		return ""
	}
	return fmt.Sprintf(":measured_I=%s:measured_TP=%s:measured_LRA=%s:measured_thresh=%s:offset=%s",
		formatFloat(i), formatFloat(tp), formatFloat(lra), formatFloat(thresh), formatFloat(offset))
}

// Loudness normalizes one audio track to a loudness target with FFmpeg's loudnorm filter. A
// measurement pass and a normalization pass read the same private lossless decode.
// [Media.NormalizeLoudness] creates it.
type Loudness struct {
	media      *Media
	integrated float64
	truePeak   float64
	lra        float64
	linear     bool
	rate       int
	track      int
	encoder    Track
	processing processing
}

// LoudnessResult holds the receipt of a normalized audio file and the loudnorm statistics
// of both passes.
type LoudnessResult struct {
	// Export is the receipt of the audio file.
	Export *ExportResult
	// Measurement holds the statistics of the measurement pass, which describe the prepared
	// input.
	Measurement *LoudnessStats
	// Normalization holds the statistics of the normalization pass, including the output
	// loudness and the mode FFmpeg used.
	Normalization *LoudnessStats
	// RequestedMode is linear or dynamic, as requested with [Loudness.Linear].
	RequestedMode string
	// SampleRate is the sample rate of the normalized audio in hertz.
	SampleRate int
}

// ActualMode returns the normalization mode FFmpeg used. It can be dynamic even when linear
// was requested, because FFmpeg may fall back to dynamic normalization.
func (r *LoudnessResult) ActualMode() string { return r.Normalization.Mode }

// NormalizeLoudness starts a [Loudness] builder for the first audio track with targets of
// -23 LUFS, -2 dBTP and 7 LU, linear mode, 48 kHz output and AAC encoding.
func (m *Media) NormalizeLoudness() *Loudness {
	l := &Loudness{media: m, integrated: -23, truePeak: -2, lra: 7, linear: true, rate: 48000}
	l.encoder.Codec("aac")
	return l
}

// Targets sets the integrated loudness target in LUFS (-70 to -5), the true-peak ceiling in
// dBTP (-9 to 0) and the loudness range target in LU (1 to 50). Defaults to -23, -2 and 7.
func (l *Loudness) Targets(integrated, truePeak, loudnessRange float64) *Loudness {
	l.integrated, l.truePeak, l.lra = integrated, truePeak, loudnessRange
	return l
}

// Linear requests linear normalization, which applies one gain to the whole track, instead
// of dynamic normalization. Enabled by default; Linear(false) requests dynamic.
func (l *Loudness) Linear(enable ...bool) *Loudness { l.linear = enabled(enable); return l }

// SampleRate sets the sample rate in hertz for the prepared decode and the output, from
// 8,000 to 192,000. Defaults to 48,000.
func (l *Loudness) SampleRate(hertz int) *Loudness { l.rate = hertz; return l }

// AudioTrack selects the audio track by its zero-based index among the audio streams.
// Defaults to the first audio track.
func (l *Loudness) AudioTrack(track int) *Loudness { l.track = track; return l }

// AudioCodec sets the output audio encoder, such as pcm_s24le. Defaults to aac; stream copy
// is rejected because the audio is always filtered.
func (l *Loudness) AudioCodec(codec string) *Loudness { l.encoder.Codec(codec); return l }

// AudioSettings replaces the output encoder settings, including the default aac codec.
// Settings for the sample rate or channels are rejected; use [Loudness.SampleRate] and an
// audio filter instead.
func (l *Loudness) AudioSettings(settings *Track) *Loudness { l.encoder = settings.clone(); return l }

// AudioFilter appends an FFmpeg audio filter, such as a pan downmix, that runs before
// measurement. Audio filters run after the clip, so their timestamps are relative to the
// clip start.
func (l *Loudness) AudioFilter(expression string) *Loudness {
	l.processing.filters.push(expression)
	return l
}

// Clip normalizes only duration seconds from start seconds; nil continues to the end.
func (l *Loudness) Clip(start float64, duration *float64) *Loudness {
	l.processing.clip = &clip{start, duration}
	return l
}

// Inspect describes the passes for a WAV file without running FFmpeg.
func (l *Loudness) Inspect() (*TransformInspection, error) { return l.InspectFor("inspection.wav") }

// InspectFor describes the decode, measurement and normalization passes without running
// FFmpeg. Placeholders such as [measured_I] stand in for the values the measurement
// supplies.
func (l *Loudness) InspectFor(dest string) (*TransformInspection, error) {
	prepare, err := l.prepare(files{})
	if err != nil {
		return nil, err
	}
	normalize, err := l.normalize(files{}, dest, ":measured_I=[measured_I]:measured_TP=[measured_TP]:measured_LRA=[measured_LRA]:measured_thresh=[measured_thresh]:offset=[offset]")
	if err != nil {
		return nil, err
	}
	return describe(l.media, []TransformPass{prepare, l.measure(files{}), normalize}), nil
}

func (l *Loudness) encoderArgs() ([]string, error) {
	if l.integrated < -70 || l.integrated > -5 || l.truePeak < -9 || l.truePeak > 0 || l.lra < 1 || l.lra > 50 ||
		l.rate < 8000 || l.rate > 192000 || !finite(l.integrated) || !finite(l.truePeak) || !finite(l.lra) {
		return nil, Invalid("Unsupported loudness targets, sample rate or audio codec")
	}
	args, err := encoderArgs(&l.encoder, "a", true)
	if err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(args); i += 2 {
		if listed("-ar:a -ac:a -channel_layout:a", args[i]) {
			return nil, Invalid("Set SampleRate on the loudness builder and use AudioFilter for channel processing")
		}
	}
	return args, nil
}

func (l *Loudness) prepare(fs files) (TransformPass, error) {
	if l.track < 0 {
		return TransformPass{}, Invalid("The selected audio track does not exist")
	}
	filters, err := l.processing.chain(true)
	if err != nil {
		return TransformPass{}, err
	}
	filters = append(filters, "aresample="+strconv.Itoa(l.rate))
	args, err := fs.input(l.media, 0)
	if err != nil {
		return TransformPass{}, err
	}
	args = append(args, "-map", fmt.Sprintf("0:a:%d", l.track), "-vn", "-af", strings.Join(filters, ","),
		"-map_metadata", "0", "-c:a", "pcm_f64le", "-f", "nut", fs.artifact("prepared.nut", "[prepared-audio]"))
	return TransformPass{PhaseAnalysis, args}, nil
}

func (l *Loudness) filter() string {
	return fmt.Sprintf("loudnorm=I=%s:TP=%s:LRA=%s:linear=%t:print_format=json",
		formatFloat(l.integrated), formatFloat(l.truePeak), formatFloat(l.lra), l.linear)
}

func (l *Loudness) measure(fs files) TransformPass {
	return TransformPass{PhaseAnalysis, []string{"-loglevel", "info", "-i", fs.artifact("prepared.nut", "[prepared-audio]"),
		"-af", l.filter(), "-f", "null", "-"}}
}

func (l *Loudness) normalize(fs files, dest, measurements string) (TransformPass, error) {
	args := []string{"-loglevel", "info", "-i", fs.artifact("prepared.nut", "[prepared-audio]"), "-map", "0:a:0", "-vn",
		"-af", l.filter() + measurements, "-ar", strconv.Itoa(l.rate)}
	encoder, err := l.encoderArgs()
	if err != nil {
		return TransformPass{}, err
	}
	out, err := fs.output(dest)
	if err != nil {
		return TransformPass{}, err
	}
	return TransformPass{PhaseEncoding, append(append(args, encoder...), out)}, nil
}

// Save runs the decode, measurement and normalization passes, publishes the audio-only
// result at destination and returns it with both loudnorm reports.
func (l *Loudness) Save(destination string) (*LoudnessResult, error) {
	work, err := stage(l.media)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	fs := files{work}
	staged, err := outputPath(work, destination)
	if err != nil {
		return nil, err
	}
	if _, err := l.encoderArgs(); err != nil {
		return nil, err
	}
	prepare, err := l.prepare(fs)
	if err != nil {
		return nil, err
	}
	var duration float64
	if len(l.processing.filters.entries) == 0 {
		d, err := sourceDuration(l.media)
		if err != nil {
			return nil, err
		}
		duration = l.processing.estimate(d)
	}
	if _, err := prepare.run(l.media, duration, 1, 3); err != nil {
		return nil, err
	}
	if err := validateOutput(filepath.Join(work.Path(), "prepared.nut")); err != nil {
		return nil, err
	}
	report, err := l.measure(fs).run(l.media, duration, 2, 3)
	if err != nil {
		return nil, err
	}
	measurement, err := loudnessStats(report.Stderr)
	if err != nil {
		return nil, err
	}
	pass, err := l.normalize(fs, destination, measurement.measurements())
	if err != nil {
		return nil, err
	}
	output, err := pass.run(l.media, duration, 3, 3)
	if err != nil {
		return nil, err
	}
	normalization, err := loudnessStats(output.Stderr)
	if err != nil {
		return nil, err
	}
	export, err := publishMedia(l.media, work, staged, destination, false, true)
	if err != nil {
		return nil, err
	}
	mode := "dynamic"
	if l.linear {
		mode = "linear"
	}
	return &LoudnessResult{export, measurement, normalization, mode, l.rate}, nil
}

// AnalyzeAudio runs an FFmpeg audio filter, such as volumedetect, over the audio track with
// the given zero-based index and discards the audio. The filter's report is in the returned
// Stderr.
func (m *Media) AnalyzeAudio(filter string, track int) (*ProcessOutput, error) {
	if err := validateFilter(filter); err != nil {
		return nil, err
	}
	if track < 0 {
		return nil, Invalid("The selected audio track does not exist")
	}
	if err := m.Engine.reportPhase(PhaseStaging); err != nil {
		return nil, err
	}
	args, err := m.InputArgs()
	if err != nil {
		return nil, err
	}
	args = append(args, "-loglevel", "info", "-map", fmt.Sprintf("0:a:%d", track), "-vn", "-sn", "-dn",
		"-af", filter, "-f", "null", "-")
	return m.Engine.runPass(args, PhaseAnalysis, 0, 1, 1)
}

// VolumeDetect measures the audio track with the given zero-based index using FFmpeg's
// volumedetect filter. The mean and maximum volume in decibels are in the returned Stderr.
func (m *Media) VolumeDetect(track int) (*ProcessOutput, error) {
	return m.AnalyzeAudio("volumedetect", track)
}
