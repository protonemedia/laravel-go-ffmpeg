package ffmpeg_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
)

// generate runs FFmpeg to create a test input.
func generate(t *testing.T, args ...string) {
	t.Helper()
	if _, err := ffmpeg.NewEngine().Run(args...); err != nil {
		t.Fatal(err)
	}
}

// fixture writes the 1.5-second 64x48 video with a 450 Hz tone that the transform tests of
// Laravel Rust use as well.
func fixture(t *testing.T) (*ffmpeg.Media, string) {
	t.Helper()
	dir := t.TempDir()
	dest := filepath.Join(dir, "video.mkv")
	generate(t, "-f", "lavfi", "-i", "testsrc2=s=64x48:r=12:d=1.5", "-f", "lavfi", "-i",
		"sine=frequency=450:sample_rate=48000:duration=1.5", "-map", "0:v", "-map", "1:a",
		"-c:v", "ffv1", "-c:a", "pcm_s16le", dest)
	return ffmpeg.NewEngine().Open(dest), dir
}

// must returns value, or panics with err, which fails the running test with its stack.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func probe(t *testing.T, path string) *ffmpeg.ProbeResult {
	t.Helper()
	return must(ffmpeg.NewEngine().Open(path).Probe())
}

func videoSize(t *testing.T, path string) [2]int {
	t.Helper()
	stream, ok := probe(t, path).Video()
	if !ok {
		t.Fatalf("%s has no video", path)
	}
	w, _ := stream.Width()
	h, _ := stream.Height()
	return [2]int{w, h}
}

func duration(t *testing.T, path string) float64 {
	t.Helper()
	d, ok := probe(t, path).Duration()
	if !ok {
		t.Fatalf("%s has no duration", path)
	}
	return d
}

func near(t *testing.T, name string, got, want, tolerance float64) {
	t.Helper()
	if math.Abs(got-want) > tolerance {
		t.Errorf("%s = %v, want %v ± %v", name, got, want, tolerance)
	}
}

func TestJPEGQualityAppliesToDownloadsAndSavedPosters(t *testing.T) {
	video, dir := fixture(t)
	high := must(video.Frame(0).Quality(2).Get())
	compact := must(video.Frame(0).Quality(28).Get())
	if !bytes.HasPrefix(high, []byte{0xff, 0xd8}) || len(high) <= len(compact) {
		t.Fatalf("quality 2 gave %d bytes and quality 28 %d bytes", len(high), len(compact))
	}
	path := filepath.Join(dir, "poster.jpg")
	must(video.Frame(0).Quality(28).Save(path))
	if saved := must(os.ReadFile(path)); !bytes.Equal(saved, compact) {
		t.Error("the saved poster differs from the downloaded bytes")
	}
	for _, invalid := range []int{-1, 32} {
		if _, err := video.Frame(0).Quality(invalid).Inspect(); err == nil {
			t.Errorf("quality %d was accepted", invalid)
		}
	}
	if _, err := video.Frame(0).Quality(3).InspectFor("poster.png"); err == nil {
		t.Error("PNG quality was accepted")
	}
}

func TestScaleDownPreservesSmallerSourcesAndDisplayAspectRatio(t *testing.T) {
	video, dir := fixture(t)
	for _, c := range []struct{ bounds, want [2]int }{{[2]int{128, 128}, [2]int{64, 48}}, {[2]int{32, 30}, [2]int{32, 24}}} {
		path := filepath.Join(dir, fmt.Sprintf("%d.mp4", c.bounds[0]))
		must(video.Export().ScaleDown(c.bounds[0], c.bounds[1]).Video("libx264").Save(path))
		if got := videoSize(t, path); got != c.want {
			t.Errorf("ScaleDown(%v) = %v, want %v", c.bounds, got, c.want)
		}
	}
	anamorphic := filepath.Join(dir, "wide.mkv")
	must(video.Export().VideoFilter("setsar=2/1").Video("ffv1").Save(anamorphic))
	output := filepath.Join(dir, "small.mp4")
	must(video.Engine.Open(anamorphic).Export().ScaleDown(96, 60).Video("libx264").Save(output))
	if got := videoSize(t, output); got != [2]int{96, 36} {
		t.Errorf("anamorphic ScaleDown = %v, want 96x36", got)
	}
	stream, _ := probe(t, output).Video()
	if sar, _ := stream.Get("sample_aspect_ratio"); sar != "1:1" {
		t.Errorf("sample aspect ratio = %v, want 1:1", sar)
	}
	poster := filepath.Join(dir, "poster.png")
	must(video.Frame(0).ScaleDown(48, 48).Save(poster))
	if got := videoSize(t, poster); got != [2]int{48, 36} {
		t.Errorf("poster = %v, want 48x36", got)
	}
	if _, err := video.Frame(0).ScaleDown(0, 100).Inspect(); err == nil {
		t.Error("a zero bound was accepted")
	}
	if _, err := video.Export().ScaleDown(100, 99).Inspect(); err == nil {
		t.Error("an odd bound was accepted")
	}
}

func TestFilterResourcePlaceholdersNeedBothBraces(t *testing.T) {
	export := func(value string) ([]string, error) {
		return ffmpeg.NewEngine().Open("lesson.mp4").Export().
			Resource("look", "look.cube").
			VideoFilter("lut3d=file=" + value).
			Inspect()
	}
	args, err := export("{{look}}")
	if err != nil || !slices.Contains(args, "lut3d=file=resource-0.cube") {
		t.Fatalf("args = %q, err = %v", args, err)
	}
	for _, value := range []string{"look}}", "{{look"} {
		if _, err := export(value); err == nil || err.Error() != "Invalid filter resource placeholder" {
			t.Errorf("%s: err = %v", value, err)
		}
	}
}

func TestCapturesTheFinalFrameUntilTheEndOfItsDisplayInterval(t *testing.T) {
	video, _ := fixture(t)
	// The final frame of the 12 fps clip starts at 17/12 s and remains visible until 1.5 s.
	last := must(video.Frame(17.0 / 12).Get())
	if got := must(video.Frame(1.499).Get()); !bytes.Equal(got, last) {
		t.Error("the frame at 1.499 s differs from the final frame")
	}
	if _, err := video.Frame(1.5).Get(); !errors.Is(err, ffmpeg.ErrInvalid) {
		t.Errorf("a frame at the duration returned %v, want ErrInvalid", err)
	}
}

func TestFramesStoryboardGifStillAndWaveform(t *testing.T) {
	video, dir := fixture(t)
	if jpeg := must(video.Frame(0.5).Get()); !bytes.HasPrefix(jpeg, []byte{0xff, 0xd8}) {
		t.Error("Get did not return a JPEG")
	}
	frame := filepath.Join(dir, "first.png")
	must(video.Frame(0).Resize(32, 24).Save(frame))
	if got := videoSize(t, frame)[0]; got != 32 {
		t.Errorf("frame width = %d, want 32", got)
	}
	frames := must(video.Frames(ffmpeg.FrameCount(4)).Clip(0.25, new(0.5)).Save(filepath.Join(dir, "frame-%03d.jpg")))
	if len(frames.Files) != 4 || filepath.Base(frames.Files[3]) != "frame-004.jpg" {
		t.Errorf("frames = %v, want frame-001.jpg to frame-004.jpg", frames.Files)
	}
	png := filepath.Join(dir, "thumb sheets", "sprite-%02d.png")
	vtt := filepath.Join(dir, "cues", "output.vtt")
	sheets := must(video.Storyboard(0.4).Grid(2, 1).Spacing(1, 2).Resize(16, 12).VTT(vtt).Save(png))
	if len(sheets.Files) != 3 {
		t.Errorf("storyboard published %v, want 2 sheets and the cues", sheets.Files)
	}
	text := string(must(os.ReadFile(vtt)))
	for _, want := range []string{
		"00:00:00.400 --> 00:00:00.800\n../thumb%20sheets/sprite-01.png#xywh=19,1,16,12",
		"00:00:01.200 --> 00:00:01.500",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("cues lack %q:\n%s", want, text)
		}
	}
	gif := filepath.Join(dir, "preview.gif")
	must(video.Gif(31, 8).Loops(2).Clip(0.3, new(0.5)).Save(gif))
	if got := videoSize(t, gif)[0]; got != 31 {
		t.Errorf("GIF width = %d, want 31", got)
	}
	still := filepath.Join(dir, "still.mp4")
	must(video.Engine.Open(frame).Still(0.5, 12).Save(still))
	near(t, "still duration", duration(t, still), 0.5, 0.1)
	waveform := filepath.Join(dir, "wave.png")
	must(video.Waveform(100, 50).Colors("red", "blue").Save(waveform))
	if got := videoSize(t, waveform)[0]; got != 100 {
		t.Errorf("waveform width = %d, want 100", got)
	}
}

func TestSpeedMixAndTranscodedConcatPreserveTiming(t *testing.T) {
	source, dir := fixture(t)
	retimed := filepath.Join(dir, "double.mkv")
	must(source.Speed(2).VideoCodec("ffv1").AudioCodec("pcm_s16le").Save(retimed))
	near(t, "retimed duration", duration(t, retimed), 0.75, 0.12)
	mix := filepath.Join(dir, "mixed.wav")
	must(source.BackgroundMusic(source).At(0.3).AudioCodec("pcm_s16le").Save(mix))
	audio, _ := probe(t, mix).Audio()
	if channels, _ := audio.Channels(); channels != 2 {
		t.Errorf("mix channels = %d, want 2", channels)
	}
	near(t, "mix duration", duration(t, mix), 1.5, 0.001)
	joined := filepath.Join(dir, "joined.mkv")
	must(source.ConcatTranscoded(source).ConformVideo(32, 32, "12", ffmpeg.FitContain).
		ConformAudio(16000, 1, nil).VideoCodec("ffv1").AudioCodec("pcm_s16le").Save(joined))
	near(t, "concat duration", duration(t, joined), 3, 0.01)
	if got := videoSize(t, joined)[1]; got != 32 {
		t.Errorf("concat height = %d, want 32", got)
	}
	audio, _ = probe(t, joined).Audio()
	if rate, _ := audio.SampleRate(); rate != 16000 {
		t.Errorf("concat sample rate = %d, want 16000", rate)
	}
}

func TestPeaksRetainSignedChannelExtremaAndBucketBoundaries(t *testing.T) {
	dir := t.TempDir()
	pcm, wav := filepath.Join(dir, "in.raw"), filepath.Join(dir, "test.wav")
	samples := []int16{100, -100, 200, -200, -300, 300, 120, 128, 1000, 0, -2000, 0}
	var raw []byte
	for _, s := range samples {
		raw = binary.LittleEndian.AppendUint16(raw, uint16(s))
	}
	if err := os.WriteFile(pcm, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	generate(t, "-f", "s16le", "-ar", "8000", "-ac", "2", "-i", pcm, wav)
	source := ffmpeg.NewEngine().Open(wav)
	path := filepath.Join(dir, "peaks.json")
	result := must(source.WaveformPeaks(3).Save(path))
	want := [][][2]int16{{{-300, 200}, {-2000, 1000}}, {{-200, 300}, {0, 128}}}
	if !slices.EqualFunc(result.Peaks.Channels, want, slices.Equal) {
		t.Errorf("channels = %v, want %v", result.Peaks.Channels, want)
	}
	var data map[string]any
	if err := json.Unmarshal(must(os.ReadFile(path)), &data); err != nil {
		t.Fatal(err)
	}
	if data["encoding"] != "signed-16-bit" || fmt.Sprint(data["bucketFrames"]) != "[3 3]" || data["samplesPerBucket"] != 3.0 {
		t.Errorf("unexpected JSON %v", data)
	}
	mono := must(source.WaveformPeaks(3).Mono().Buckets(4).Get())
	if !slices.Equal(mono.BucketFrames, []uint64{2, 2, 1, 1}) || mono.SamplesPerBucket != nil {
		t.Errorf("mono buckets = %v, samples per bucket %v", mono.BucketFrames, mono.SamplesPerBucket)
	}
	if want := [][2]int16{{0, 0}, {0, 124}, {500, 500}, {-1000, -1000}}; !slices.Equal(mono.Channels[0], want) {
		t.Errorf("mono channel = %v, want %v", mono.Channels[0], want)
	}
}

func TestTwoPassLoudnessReportsAndVolumeAnalysis(t *testing.T) {
	source, dir := fixture(t)
	normalized := filepath.Join(dir, "normalized.wav")
	result := must(source.NormalizeLoudness().AudioCodec("pcm_s16le").SampleRate(24000).Save(normalized))
	if result.Measurement.InputIntegrated == nil || result.Normalization.OutputIntegrated == nil {
		t.Errorf("missing loudness statistics: %+v", result)
	}
	audio, _ := probe(t, normalized).Audio()
	if rate, _ := audio.SampleRate(); rate != 24000 {
		t.Errorf("sample rate = %d, want 24000", rate)
	}
	if out := must(source.VolumeDetect(0)); !strings.Contains(out.Stderr, "mean_volume:") {
		t.Error("volumedetect wrote no mean volume")
	}
}

func TestInvalidInputsPreserveExistingDestinations(t *testing.T) {
	source, dir := fixture(t)
	destination := filepath.Join(dir, "old.jpg")
	if err := os.WriteFile(destination, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Frame(4).Save(destination); err == nil {
		t.Error("a frame beyond the duration was saved")
	}
	if _, err := source.Frames(ffmpeg.EverySeconds(0.1)).Save(destination); err == nil {
		t.Error("a pattern without a placeholder was accepted")
	}
	if _, err := source.Speed(math.NaN()).Save(destination); err == nil {
		t.Error("a NaN speed was accepted")
	}
	_, err := source.Storyboard(0.25).Grid(1, 1).VTT(filepath.Join(dir, "out.vtt")).
		SheetURL(func(string, int) (string, error) { return "invalid#fragment", nil }).
		Save(filepath.Join(dir, "sheet-%d.png"))
	if err == nil {
		t.Error("a sheet URL with a fragment was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "sheet-1.png")); err == nil {
		t.Error("a sheet was published before the cues failed")
	}
	if got := must(os.ReadFile(destination)); string(got) != "existing" {
		t.Errorf("destination = %q, want it unchanged", got)
	}
}

func TestCompositionRefusesToReplaceASource(t *testing.T) {
	original, _ := fixture(t)
	path, _ := original.LocalPath()
	before := must(os.ReadFile(path))
	if _, err := original.MixAudio(original).Save(path); err == nil {
		t.Error("a mix replaced its source")
	}
	if _, err := original.ConcatTranscoded(original).ConformVideo(32, 32, "12", ffmpeg.FitCover).WithoutAudio().Save(path); err == nil {
		t.Error("a concat replaced its source")
	}
	if after := must(os.ReadFile(path)); !bytes.Equal(after, before) {
		t.Error("the source changed")
	}
}

func TestRTSPFrameOpensOneCameraSessionAndOnlyProbesTheCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the camera stand-in is a shell script")
	}
	dir := t.TempDir()
	// The local stand-in requires the camera arguments and uses a color source for its frame.
	camera := filepath.Join(dir, "camera-ffmpeg")
	script := `#!/bin/sh
set -eu
transport=; timeout=; source=; frame_count=; previous=
for arg do
    case "$previous" in
        -rtsp_transport) transport="$arg";;
        -timeout) timeout="$arg";;
        -i) source="$arg";;
        -frames:v) frame_count="$arg";;
    esac
    previous="$arg"
done
test "$transport" = tcp
test "$timeout" = 2000000
test "$source" = rtsp://camera.invalid/test
test "$frame_count" = 1
exec ffmpeg -hide_banner -loglevel error -nostdin -y -f lavfi -i color=size=32x32 -frames:v 1 -update 1 "$arg"
`
	prober := filepath.Join(dir, "camera-ffprobe")
	probeScript := `#!/bin/sh
set -eu
for arg do
    case "$arg" in rtsp:*) exit 42;; esac
done
exec ffprobe "$@"
`
	for path, content := range map[string]string{camera: script, prober: probeScript} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	config := ffmpeg.DefaultConfig()
	config.FFmpeg, config.FFprobe, config.VerifyVersion = camera, prober, false
	media := must(ffmpeg.NewEngineWith(config).OpenRTSP("rtsp://camera.invalid/test", "tcp", 2*time.Second))
	output := filepath.Join(dir, "capture.png")
	must(media.Frame(0).Save(output))
	if data := must(os.ReadFile(output)); !bytes.HasPrefix(data, []byte("\x89PNG")) {
		t.Error("the capture is not a PNG")
	}
	if _, err := media.Frame(1).Get(); err == nil {
		t.Error("an RTSP frame after time zero was accepted")
	}
}

func TestFrameSequencePublicationFailureReportsSavedFrames(t *testing.T) {
	source, dir := fixture(t)
	first := filepath.Join(dir, "frame-1.png")
	if err := os.Mkdir(filepath.Join(dir, "frame-2.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := source.Frames(ffmpeg.FrameCount(3)).Save(filepath.Join(dir, "frame-%d.png"))
	var failure *ffmpeg.Error
	if !errors.As(err, &failure) || failure.Kind != ffmpeg.ErrPublication || !slices.Equal(failure.Published, []string{first}) {
		t.Fatalf("Save returned %v, want a publication error after %s", err, first)
	}
	if _, err := os.Stat(first); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "frame-3.png")); err == nil {
		t.Error("a frame after the failure was published")
	}
}

func TestShortClipsAndSilenceRetainTheirBoundaries(t *testing.T) {
	source, dir := fixture(t)
	vtt := filepath.Join(dir, "cues.vtt")
	must(source.Storyboard(1).Clip(0.1, new(0.1)).Grid(2, 2).VTT(vtt).Save(filepath.Join(dir, "short-%d.jpg")))
	if text := string(must(os.ReadFile(vtt))); !strings.Contains(text, "00:00:00.000 --> 00:00:00.100") {
		t.Errorf("cues lack the clipped interval:\n%s", text)
	}
	silent := filepath.Join(dir, "silent.wav")
	generate(t, "-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono", "-t", "1", "-c:a", "pcm_s16le", silent)
	result := must(source.Engine.Open(silent).NormalizeLoudness().AudioCodec("pcm_s16le").Save(filepath.Join(dir, "normalized.wav")))
	if !result.Measurement.Silent() || !result.Normalization.Silent() {
		t.Errorf("silence was not reported: %+v %+v", result.Measurement, result.Normalization)
	}
}

func TestNormalizationReopensOnlyThePreparedSnapshot(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "varying.wav")
	generate(t, "-f", "lavfi", "-i", "aevalsrc=(0.2+0.1*sin(2*PI*t/10))*sin(2*PI*1000*t):s=48000:d=30", "-c:a", "pcm_f64le", original)
	var replaced atomic.Bool
	engine := ffmpeg.NewEngine().OnProgress(func(p ffmpeg.Progress) {
		if p.Finished && !replaced.Swap(true) {
			if err := os.WriteFile(original, []byte("source replaced after preparation"), 0o600); err != nil {
				panic(err)
			}
		}
	})
	dest := filepath.Join(dir, "linear.wav")
	result := must(engine.Open(original).NormalizeLoudness().Targets(-18, -2, 7).AudioCodec("pcm_s24le").Save(dest))
	if !replaced.Load() {
		t.Fatal("the source was never replaced")
	}
	if result.RequestedMode != "linear" || result.ActualMode() != "linear" || !result.Measurement.Finite() {
		t.Errorf("modes %s/%s, finite %v", result.RequestedMode, result.ActualMode(), result.Measurement.Finite())
	}
	measure := must(ffmpeg.NewEngine().Open(dest).AnalyzeAudio("loudnorm=print_format=json", 0)).Stderr
	var report map[string]string
	if err := json.Unmarshal([]byte(measure[strings.LastIndex(measure, "{"):strings.LastIndex(measure, "}")+1]), &report); err != nil {
		t.Fatal(err)
	}
	near(t, "independent integrated loudness", must(strconv.ParseFloat(report["input_i"], 64)), -18, 0.4)
}

func TestMultichannelPeaksPreserveLayoutEnforceAggregateCapAndRetainEmptyClips(t *testing.T) {
	dir := t.TempDir()
	for n, layout := range []string{"quad", "FL+FR+LFE+BC"} {
		path := filepath.Join(dir, fmt.Sprintf("layout-%d.wav", n))
		generate(t, "-f", "lavfi", "-i", "aevalsrc=0.1|0.2|0.3|0.4:c="+layout+":s=8000:d=4", "-c:a", "pcm_s16le", path)
		media := ffmpeg.NewEngine().Open(path)
		if _, err := media.WaveformPeaks(1).Get(); err == nil {
			t.Error("128000 channel buckets were accepted")
		}
		peaks := must(media.WaveformPeaks(1).Buckets(1).Get())
		want := [][][2]int16{{{3277, 3277}}, {{6554, 6554}}, {{9830, 9830}}, {{13107, 13107}}}
		if !slices.EqualFunc(peaks.Channels, want, slices.Equal) || peaks.Frames != 32000 {
			t.Errorf("%s: channels %v, frames %d", layout, peaks.Channels, peaks.Frames)
		}
		empty := must(media.WaveformPeaks(256).Clip(9, nil).Get())
		if empty.Frames != 0 || len(empty.Channels) != 4 || slices.ContainsFunc(empty.Channels, func(c [][2]int16) bool { return len(c) > 0 }) {
			t.Errorf("%s: empty clip returned %+v", layout, empty)
		}
	}
}

func TestRetimingPreservesDelayedAudioSourceFrameCountAndSelectionOrder(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "tracks.mkv")
	generate(t, "-f", "lavfi", "-i", "testsrc2=s=64x48:r=25:d=2", "-f", "lavfi", "-i",
		"sine=frequency=350:sample_rate=48000:duration=2", "-itsoffset", "0.6", "-f", "lavfi", "-i",
		"sine=frequency=900:sample_rate=48000:duration=1.4", "-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-c:a", "pcm_s16le", source)
	dest := filepath.Join(dir, "retimed.mkv")
	engine := ffmpeg.NewEngine()
	must(engine.Open(source).Speed(2).MapAudio(1).MapVideo(0).AudioCodec("pcm_s16le").VideoCodec("ffv1").Save(dest))
	p := probe(t, dest)
	first, _ := p.Streams()[0].CodecType()
	second, _ := p.Streams()[1].CodecType()
	if first != "audio" || second != "video" {
		t.Errorf("stream order = %s, %s, want audio, video", first, second)
	}
	audio, _ := p.Audio()
	start, _ := audio.Get("start_time")
	near(t, "audio start", must(strconv.ParseFloat(start.(string), 64)), 0.3, 0.025)
	out := must(engine.RunProbe("-v", "error", "-select_streams", "v:0", "-show_entries",
		"frame=best_effort_timestamp_time", "-of", "csv=p=0", dest))
	var times []float64
	for row := range strings.Lines(string(out.Stdout)) {
		if v, err := strconv.ParseFloat(strings.TrimSpace(row), 64); err == nil {
			times = append(times, v)
		}
	}
	if len(times) != 50 {
		t.Fatalf("%d frames, want 50", len(times))
	}
	for i := 1; i < len(times); i++ {
		if times[i] <= times[i-1] {
			t.Fatalf("frame %d at %v does not follow %v", i, times[i], times[i-1])
		}
	}
	near(t, "last frame", times[49], 0.98, 0.01)
}

func TestSpecializedGeometryUsesRegularExportOrderAndValidation(t *testing.T) {
	source, dir := fixture(t)
	jpeg := filepath.Join(dir, "frame.jpg")
	must(source.Frame(0).Resize(32, 0).Crop(16, 24, new(0), new(0)).Rotate(90).Save(jpeg))
	if got := videoSize(t, jpeg); got != [2]int{24, 16} {
		t.Errorf("frame = %v, want 24x16", got)
	}
	out := filepath.Join(dir, "still.mp4")
	must(source.Engine.Open(jpeg).Still(0.5, 12).Resize(0, 32).Save(out))
	if got := videoSize(t, out)[1]; got != 32 {
		t.Errorf("still height = %d, want 32", got)
	}
	if _, err := source.Still(1, 12).Save(out); err == nil {
		t.Error("a video was accepted as a still image")
	}
	if _, err := source.Frame(0).Resize(0, 0).Get(); err == nil {
		t.Error("an empty resize was accepted")
	}
}

func TestMixedVolumeIsAppliedAfterBothBranchesAndDelaysAreBounded(t *testing.T) {
	dir := t.TempDir()
	primary, other := filepath.Join(dir, "primary.wav"), filepath.Join(dir, "added.wav")
	generate(t, "-f", "lavfi", "-i", "aevalsrc=0.2|0.2:s=48000:d=1", "-c:a", "pcm_f64le", primary)
	generate(t, "-f", "lavfi", "-i", "aevalsrc=0.4|0.4:s=48000:d=0.2", "-c:a", "pcm_f64le", other)
	engine := ffmpeg.NewEngine()
	out := filepath.Join(dir, "result.wav")
	must(engine.Open(primary).MixAudio(engine.Open(other)).AddedVolume(0.5).OriginalVolume(0.5).Volume(0.5).
		At(0.25).Repeat().AudioSettings(ffmpeg.NewTrack().Codec("pcm_f64le")).Save(out))
	decoded := must(engine.Run("-i", out, "-f", "f64le", "-c:a", "pcm_f64le", "pipe:1")).Stdout
	if len(decoded) != 48000*16 {
		t.Fatalf("%d bytes, want 48000 stereo frames", len(decoded))
	}
	for _, c := range []struct {
		frame int
		want  float64
	}{{4000, 0.05}, {12005, 0.15}, {40000, 0.15}} {
		v := math.Float64frombits(binary.LittleEndian.Uint64(decoded[c.frame*16:]))
		near(t, fmt.Sprintf("frame %d", c.frame), v, c.want, 0.0001)
	}
}

func TestConformedConcatPreservesDelayAndSelectsTheRequestedChannel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "delayed.mkv")
	generate(t, "-f", "lavfi", "-i", "color=size=48x32:rate=20:duration=1", "-itsoffset", "0.25", "-f", "lavfi",
		"-i", "aevalsrc=0.1|0.3:c=stereo:s=16000:d=0.75", "-map", "0:v", "-map", "1:a", "-c:v", "ffv1",
		"-c:a", "pcm_f64le", path)
	engine := ffmpeg.NewEngine()
	src := engine.Open(path)
	joined := filepath.Join(dir, "joined.mkv")
	must(src.ConcatTranscoded(src).ConformVideo(32, 32, "20/1", ffmpeg.FitCover).ConformAudio(16000, 1, new(1)).
		AudioCodec("pcm_f64le").VideoCodec("ffv1").Save(joined))
	audio := must(engine.Run("-i", joined, "-map", "0:a:0", "-c:a", "pcm_f64le", "-f", "f64le", "pipe:1")).Stdout
	if len(audio) != 32000*8 {
		t.Fatalf("%d bytes, want 32000 mono samples", len(audio))
	}
	for _, c := range []struct {
		frame int
		want  float64
	}{{1000, 0}, {8000, 0.3}, {17000, 0}, {20032, 0.3}} {
		v := math.Float64frombits(binary.LittleEndian.Uint64(audio[c.frame*8:]))
		near(t, fmt.Sprintf("sample %d", c.frame), v, c.want, 0.0001)
	}
}

// hasRun reports whether args contains run as consecutive arguments.
func hasRun(args []string, run ...string) bool {
	for i := range args {
		if i+len(run) <= len(args) && slices.Equal(args[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

func TestOptionHelpersCompileToTheirFFmpegArguments(t *testing.T) {
	media := ffmpeg.NewEngine().Open("lesson.mp4")
	args := must(media.Export().Video("libx264").Subtitle("webvtt").Subtitle("mov_text").
		PixelFormat("yuv420p").PixelFormat("yuv420p10le").AudioChannels(6).AudioChannels(2).
		FastStart().FastStart().KeyframeInterval(24).KeyframeInterval(48).
		VideoStream(1, ffmpeg.NewTrack().PixelFormat("yuv444p").KeyframeInterval(12)).
		AudioStream(0, ffmpeg.NewTrack().Channels(1)).Inspect())
	for _, run := range [][]string{{"-c:s", "mov_text"}, {"-pix_fmt:v", "yuv420p10le"}, {"-ac:a", "2"},
		{"-movflags", "+faststart"}, {"-g:v", "48", "-keyint_min:v", "48"}, {"-sc_threshold:v", "0"},
		{"-g:v:1", "12", "-keyint_min:v:1", "12", "-pix_fmt:v:1", "yuv444p", "-sc_threshold:v:1", "0"}, {"-ac:a:0", "1"}} {
		if !hasRun(args, run...) {
			t.Errorf("%q is missing from %q", run, args)
		}
	}
	for _, replaced := range []string{"webvtt", "yuv420p", "6", "24"} {
		if slices.Contains(args, replaced) {
			t.Errorf("the replaced value %s remains in %q", replaced, args)
		}
	}
	if n := count(args, func(a string) bool { return a == "-movflags" || a == "-c:s" }); n != 2 {
		t.Errorf("%d -movflags and -c:s options, want one each", n)
	}
	if hasRun(args, "-pix_fmt:v", "yuv420p") || hasRun(args, "-pix_fmt:v:1", "yuv420p") {
		t.Error("the libx264 default pixel format was added next to an explicit one")
	}

	devices := must(media.Export().
		HardwareDevice(ffmpeg.NewHardwareDevice("vaapi", "base").Path("/dev/dri/renderD128")).
		HardwareDevice(ffmpeg.NewHardwareDevice("qsv", "derived").DerivedFrom("base")).
		HardwareDevice(ffmpeg.NewHardwareDevice("cuda", "gpu").Path("0").ForFilters()).
		HardwareDevice(ffmpeg.NewHardwareDevice("qsv", "derived").DerivedFrom("base").ForFilters()).Inspect())
	want := []string{"-init_hw_device", "vaapi=base:/dev/dri/renderD128", "-init_hw_device", "qsv=derived@base",
		"-init_hw_device", "cuda=gpu:0", "-filter_hw_device", "derived", "-protocol_whitelist"}
	if !slices.Equal(devices[:len(want)], want) {
		t.Errorf("devices = %q, want %q first", devices, want)
	}

	decoded := must(media.HardwareDecoding(ffmpeg.NewHardwareDecoding("cuda").Device("0").OutputFormat("cuda")))
	if got := must(decoded.InspectInputArgs(0)); !hasRun(got, "-hwaccel", "cuda", "-hwaccel_device", "0",
		"-hwaccel_output_format", "cuda", "-i") {
		t.Errorf("input args = %q", got)
	}
	again := must(must(decoded.WithInputOptions("-probesize", "5000000")).HardwareDecoding(ffmpeg.NewHardwareDecoding("vaapi")))
	if got := must(again.InspectInputArgs(0)); !slices.Equal(got, []string{"-protocol_whitelist", "file",
		"-probesize", "5000000", "-hwaccel", "vaapi", "-i", "[input:0]"}) {
		t.Errorf("replaced input args = %q", got)
	}
	if decoded.HasInputOptions() == media.HasInputOptions() {
		t.Error("hardware decoding changed the original media")
	}
}

func TestOptionHelpersRejectInvalidValues(t *testing.T) {
	unrestricted := ffmpeg.DefaultConfig()
	unrestricted.RestrictOptions = false
	// The helpers validate their values even when the engine accepts any raw option.
	for _, engine := range []*ffmpeg.Engine{ffmpeg.NewEngine(), ffmpeg.NewEngineWith(unrestricted)} {
		rejectInvalidHelperValues(t, engine.Open("lesson.mp4"), engine.Config.RestrictOptions)
	}
	media := ffmpeg.NewEngine().Open("lesson.mp4")
	both := media.Export().HardwareDevice(ffmpeg.NewHardwareDevice("vaapi", "base").Path("/dev/dri/renderD128")).
		HardwareDevice(ffmpeg.NewHardwareDevice("qsv", "q").Path("0").DerivedFrom("base"))
	if _, err := both.Inspect(); err == nil || err.Error() != "A hardware device has either a path or a parent device" {
		t.Errorf("a device with a path and a parent: err = %v", err)
	}
	for _, path := range []string{"movie.mp4", "movie.M4V", "audio.m4a", "movie.mov", "phone.3gp"} {
		if _, err := media.Export().FastStart().InspectFor(&path); err != nil {
			t.Errorf("fast start to %s: %v", path, err)
		}
	}
	for _, path := range []string{"movie.mkv", "movie.webm", "audio.mp3"} {
		if _, err := media.Export().FastStart().InspectFor(&path); err == nil || !strings.Contains(err.Error(), "Fast start") {
			t.Errorf("fast start to %s: err = %v", path, err)
		}
	}
	// Only the helper is limited to MP4-family destinations; the raw option keeps working.
	mkv := "movie.mkv"
	if args, err := media.Export().OutputOptions("-movflags", "+faststart").InspectFor(&mkv); err != nil ||
		!hasRun(args, "-movflags", "+faststart") {
		t.Errorf("raw fast start to mkv: args = %q, err = %v", args, err)
	}
	args := must(media.Export().OutputOptions("-movflags", "+faststart").FastStart().Inspect())
	if n := count(args, func(a string) bool { return a == "-movflags" }); n != 1 {
		t.Errorf("FastStart after the raw option gave %d -movflags in %q", n, args)
	}
	if _, err := media.Export().OutputOptions("-movflags", "+faststart").FastStart().InspectFor(&mkv); err == nil {
		t.Error("FastStart after the raw option was accepted for mkv")
	}
	recipe := must(ffmpeg.NewOutputRecipe(func(o *ffmpeg.Output) *ffmpeg.Output { return o.FastStart() }))
	encoded := must(json.Marshal(recipe))
	if !strings.Contains(string(encoded), `"fast_start":true`) {
		t.Errorf("recipe JSON %s lacks the fast start flag", encoded)
	}
	if plain := must(json.Marshal(must(ffmpeg.NewOutputRecipe(func(o *ffmpeg.Output) *ffmpeg.Output {
		return o.OutputOptions("-movflags", "+faststart")
	})))); strings.Contains(string(plain), "fast_start") {
		t.Errorf("recipe JSON without the helper writes the flag: %s", plain)
	}
	var restored ffmpeg.OutputRecipe
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if args := must(media.Export().WithRecipe(&restored).Inspect()); !hasRun(args, "-movflags", "+faststart") {
		t.Errorf("restored recipe args = %q", args)
	}
	if _, err := media.Export().WithRecipe(&restored).InspectFor(&mkv); err == nil || !strings.Contains(err.Error(), "Fast start") {
		t.Errorf("the restored recipe lost the fast start flag: err = %v", err)
	}
	dash := media.DASH(2).Representation(ffmpeg.VideoRepresentation("720p", "video", "0:v:0", 2000000).
		Settings(ffmpeg.NewTrack().KeyframeInterval(48)))
	if _, err := dash.Inspect(); err == nil || !strings.Contains(err.Error(), "DASH owns") {
		t.Errorf("DASH accepted a keyframe interval: %v", err)
	}
}

func rejectInvalidHelperValues(t *testing.T, media *ffmpeg.Media, restricted bool) {
	t.Helper()
	for name, output := range map[string]*ffmpeg.Output{
		"a zero keyframe interval":     media.Export().KeyframeInterval(0),
		"a negative keyframe interval": media.Export().KeyframeInterval(-1),
		"a negative track interval":    media.Export().VideoStream(0, ffmpeg.NewTrack().KeyframeInterval(-2)),
		"zero audio channels":          media.Export().AudioChannels(0),
		"an invalid subtitle codec":    media.Export().Subtitle("mov text"),
		"an invalid pixel format":      media.Export().PixelFormat("yuv420p;rm"),
		"an undeclared parent device":  media.Export().HardwareDevice(ffmpeg.NewHardwareDevice("qsv", "derived").DerivedFrom("base")),
		"an unsupported device type":   media.Export().HardwareDevice(ffmpeg.NewHardwareDevice("opencl", "gpu")),
		"a nil device":                 media.Export().HardwareDevice(nil),
	} {
		if _, err := output.Inspect(); !errors.Is(err, ffmpeg.ErrInvalid) {
			t.Errorf("%s (restricted %v): err = %v", name, restricted, err)
		}
	}
	for name, decoding := range map[string]*ffmpeg.HardwareDecoding{
		"an unsupported accelerator": ffmpeg.NewHardwareDecoding("opencl"),
		"an invalid device":          ffmpeg.NewHardwareDecoding("cuda").Device("-1x"),
		"an invalid output format":   ffmpeg.NewHardwareDecoding("cuda").OutputFormat("cu da"),
		"no settings":                nil,
	} {
		if _, err := media.HardwareDecoding(decoding); !errors.Is(err, ffmpeg.ErrInvalid) {
			t.Errorf("%s (restricted %v): err = %v", name, restricted, err)
		}
	}
}

func TestOptionHelpersShapeTheEncodedFile(t *testing.T) {
	video, dir := fixture(t)
	path := filepath.Join(dir, "fast.mp4")
	must(video.Export().Video("libx264").Audio("aac").PixelFormat("yuv444p").AudioChannels(1).
		KeyframeInterval(4).FastStart().Save(path))
	stream, _ := probe(t, path).Video()
	if format, _ := stream.Get("pix_fmt"); format != "yuv444p" {
		t.Errorf("pixel format = %v, want yuv444p", format)
	}
	audio, _ := probe(t, path).Audio()
	if channels, _ := audio.Get("channels"); fmt.Sprint(channels) != "1" {
		t.Errorf("channels = %v, want 1", channels)
	}
	data := must(os.ReadFile(path))
	if moov, mdat := bytes.Index(data, []byte("moov")), bytes.Index(data, []byte("mdat")); moov < 0 || moov > mdat {
		t.Errorf("moov at %d and mdat at %d, want the index first", moov, mdat)
	}
	packets := must(exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=flags",
		"-of", "csv=p=0", path).Output())
	var keys []int
	for i, flags := range strings.Fields(string(packets)) {
		if strings.HasPrefix(flags, "K") {
			keys = append(keys, i)
		}
	}
	if !slices.Equal(keys, []int{0, 4, 8, 12, 16}) {
		t.Errorf("keyframes at packets %v, want every 4th of 18", keys)
	}
}
