package ffmpeg_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
	"go.laravel.com/queue"
	"go.laravel.com/storage"
)

func TestSpecializedExportsReturnTheMeasurementsOfThePublishedRun(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	upload(t, ctx, "original.mkv")
	service := ffmpeg.From(ctx)
	source := location("media", "original.mkv")

	output := location("media", "data/lesson.json")
	peaks, err := service.WaveformPeaks(ctx, source, output, 256, func(p *ffmpeg.Peaks) *ffmpeg.Peaks {
		return p.Buckets(20).Mono().Clip(0.25, new(0.75))
	})
	if err != nil {
		t.Fatal(err)
	}
	if peaks.Export.Output != output || uint64(must(storage.Use("media").Size(ctx, output.Path))) != peaks.Export.Bytes ||
		peaks.Export.Artifacts[0].Path != output || peaks.Peaks.Frames != 36000 || peaks.Peaks.BucketCount != 20 {
		t.Fatalf("peaks = %+v", peaks.Export)
	}
	stored := must(storage.Use("media").Get(ctx, output.Path))
	if want := must(json.Marshal(peaks.Peaks)); string(stored) != string(want) {
		t.Fatal("the published JSON differs from the returned peaks")
	}

	output = location("media", "audio/normalized.mka")
	loudness, err := service.NormalizeLoudness(ctx, source, output, func(l *ffmpeg.Loudness) *ffmpeg.Loudness {
		return l.Targets(-18, -2, 7).AudioCodec("pcm_s24le")
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(loudness.Export.Files) != 1 || loudness.Export.Files[0] != output || loudness.Measurement.InputIntegrated == nil ||
		loudness.Normalization.OutputIntegrated == nil || math.Abs(*loudness.Normalization.OutputIntegrated+18) > 0.6 ||
		loudness.RequestedMode != "linear" || loudness.ActualMode() != loudness.Normalization.Mode || loudness.ActualMode() == "" || loudness.SampleRate != 48000 {
		t.Fatalf("loudness = %+v", loudness)
	}
	if codec, _ := must2(probeDisk(t, ctx, output).Audio()).Codec(); codec != "pcm_s24le" {
		t.Fatalf("codec = %s", codec)
	}

	// A nil configure keeps the defaults.
	if _, err := service.WaveformPeaks(ctx, source, location("media", "data/default.json"), 256, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := service.NormalizeLoudness(ctx, source, location("media", "audio/default.mka"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Storyboard(ctx, source, location("media", "default/sheet-%d.jpg"), location("media", "default/cues.vtt"), 0.5, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStoryboardsPublishSheetsBeforeTheirCuesAndReportPartialTransfers(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	upload(t, ctx, "source.mkv")
	service := ffmpeg.From(ctx)
	source := location("media", "source.mkv")
	cue := location("audio", "cues/lesson.vtt")
	result, err := service.Storyboard(ctx, source, location("audio", "sheets/lesson-%02d.jpg"), cue, 0.25, func(b *ffmpeg.Storyboard) *ffmpeg.Storyboard {
		return b.Grid(2, 1).Spacing(2, 1).Resize(32, 24)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []ffmpeg.DiskPath{location("audio", "sheets/lesson-01.jpg"), location("audio", "sheets/lesson-02.jpg"), location("audio", "sheets/lesson-03.jpg"), cue}
	if result.Output != cue || !slices.Equal(result.Files, want) || len(result.Artifacts) != len(want) {
		t.Fatalf("files = %v", result.Files)
	}
	for i, artifact := range result.Artifacts {
		if artifact.Path != want[i] || artifact.Bytes != uint64(must(storage.Use("audio").Size(ctx, artifact.Path.Path))) {
			t.Fatalf("artifact %d = %+v", i, artifact)
		}
	}
	text := string(must(storage.Use("audio").Get(ctx, cue.Path)))
	if !strings.Contains(text, "../sheets/lesson-01.jpg#xywh=2,2,32,24") || !strings.Contains(text, "../sheets/lesson-03.jpg#xywh=") {
		t.Fatalf("cues = %s", text)
	}

	blocked := location("audio", "old/lesson.vtt")
	must(0, storage.Use("audio").MakeDirectory(ctx, blocked.Path))
	_, err = service.Storyboard(ctx, source, location("audio", "other/sheet-%d.jpg"), blocked, 0.5, func(b *ffmpeg.Storyboard) *ffmpeg.Storyboard { return b.Grid(1, 1) })
	partial, ok := errors.AsType[*ffmpeg.DiskPublicationError](err)
	written := []ffmpeg.DiskPath{location("audio", "other/sheet-1.jpg"), location("audio", "other/sheet-2.jpg"), location("audio", "other/sheet-3.jpg")}
	if !ok || partial.Destination != blocked || !slices.Equal(partial.Published, written) {
		t.Fatalf("err = %v", err)
	}
	for _, file := range written {
		client.Disk("audio").AssertExists(file.Path)
	}
}

func TestSpecializedExportsRejectCollisionsAndInvalidKeysBeforePublishing(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	// The second sheet would overwrite the source.
	source := location("media", "sheets/2.jpg")
	upload(t, ctx, source.Path)
	before := must(storage.Use("media").Get(ctx, source.Path))
	service := ffmpeg.From(ctx)
	cue := location("media", "cues/lesson.vtt")
	_, err := service.Storyboard(ctx, source, location("media", "sheets/%d.jpg"), cue, 0.5, func(b *ffmpeg.Storyboard) *ffmpeg.Storyboard { return b.Grid(1, 1) })
	if err == nil || !strings.Contains(err.Error(), "overwrite its input") {
		t.Fatalf("err = %v", err)
	}
	if string(must(storage.Use("media").Get(ctx, source.Path))) != string(before) {
		t.Fatal("the source changed")
	}
	client.Disk("media").AssertMissing("sheets/1.jpg").AssertMissing(cue.Path)
	same := func(b *ffmpeg.Storyboard) *ffmpeg.Storyboard { return b }
	if _, err := service.Storyboard(ctx, source, location("audio", "%d.png"), cue, 1, same); err == nil {
		t.Error("accepted sheets on another disk")
	}
	if _, err := service.Storyboard(ctx, source, location("media", "no-placeholder.png"), cue, 1, same); err == nil {
		t.Error("accepted a pattern without a number")
	}
	if _, err := service.WaveformPeaks(ctx, source, location("media", "bad.wav"), 256, func(p *ffmpeg.Peaks) *ffmpeg.Peaks { return p }); err == nil {
		t.Error("accepted peaks in a .wav")
	}
	if _, err := service.NormalizeLoudness(ctx, source, location("media", "bundle.m3u8"), func(l *ffmpeg.Loudness) *ffmpeg.Loudness { return l }); err == nil {
		t.Error("accepted loudness in a playlist")
	}
}

func TestPublicationValidatesEveryPathBeforeReplacingTheEntry(t *testing.T) {
	client := application(t, true)
	ctx := client.Context()
	service := ffmpeg.From(ctx)
	output := location("media", "video/index.m3u8")
	must(0, storage.Use("media").Put(ctx, output.Path, []byte("old")))
	stage := t.TempDir()
	entry, child, outside := filepath.Join(stage, "index.m3u8"), filepath.Join(stage, "child.ts"), filepath.Join(t.TempDir(), "outside.ts")
	for path, text := range map[string]string{entry: "new", child: "segments", outside: "foreign"} {
		must(0, os.WriteFile(path, []byte(text), 0o600))
	}
	for _, paths := range [][]string{{entry, child, outside}, {child}, {entry, entry}} {
		if _, err := service.Publish(ctx, entry, &ffmpeg.ExportResult{Files: paths}, output); err == nil {
			t.Fatalf("published %v", paths)
		}
		client.Disk("media").AssertContents(output.Path, "old").AssertMissing("video/child.ts")
	}
	// A failing child stops the publication before the entry, even when the entry is listed first.
	must(0, os.Mkdir(filepath.Join(stage, "blocked"), 0o700))
	blocked := filepath.Join(stage, "blocked", "child.ts")
	must(0, os.WriteFile(blocked, []byte("blocked segment"), 0o600))
	must(0, storage.Use("media").Put(ctx, "video/blocked", []byte("occupied")))
	if _, err := service.Publish(ctx, entry, &ffmpeg.ExportResult{Files: []string{entry, blocked}}, output); err == nil {
		t.Fatal("published over a file")
	}
	client.Disk("media").AssertContents(output.Path, "old")
	result := must(service.Publish(ctx, entry, &ffmpeg.ExportResult{Files: []string{entry, child}}, output))
	if result.Bytes != 11 || !slices.Equal(result.Files, []ffmpeg.DiskPath{location("media", "video/child.ts"), output}) {
		t.Fatalf("result = %+v", result)
	}
	client.Disk("media").AssertContents(output.Path, "new")

	if size := must(output.Size(ctx)); size != 3 {
		t.Fatalf("size = %d", size)
	}
	if link := must(output.URL(ctx)); !strings.Contains(link, "video/index.m3u8") {
		t.Fatalf("url = %s", link)
	}
	must(0, storage.Use("media").Put(ctx, "video/keep.ts", []byte("unrelated")))
	must(0, result.Delete(ctx))
	client.Disk("media").AssertMissing(output.Path).AssertMissing("video/child.ts").AssertContents("video/keep.ts", "unrelated")
}

func TestGeneratedBundlesPublishPlayableChildrenWithEventsDisabled(t *testing.T) {
	var events int
	client := application(t, false, laravel.Listen(func(context.Context, ffmpeg.ExportEvent) error { events++; return nil }))
	ctx := client.Context()
	upload(t, ctx, "clip.mkv")
	service := ffmpeg.From(ctx)
	low := []ffmpeg.VideoRendition{{Name: "low", Bitrate: 250_000, Size: &[2]int{32, 24}}}
	for key, operation := range map[string]ffmpeg.ExportOperation{
		"hls/master.m3u8":    ffmpeg.HLSOperation{SegmentSeconds: 0.5, Renditions: low},
		"dash/manifest.mpd":  ffmpeg.DASHOperation{SegmentSeconds: 0.5, Renditions: low, AudioBitrate: new(64000)},
		"board/chapters.vtt": ffmpeg.StoryboardOperation{Interval: 0.25, Grid: [2]int{2, 2}, Size: [2]int{16, 12}},
	} {
		entry := location("media", key)
		id := must(service.Queue(ctx, must(ffmpeg.ExportPlanFor(location("media", "clip.mkv"), entry, operation))))
		receipt := must(service.Result(ctx, id))
		if receipt == nil || receipt.Completed == nil {
			t.Fatalf("%s: receipt = %+v", key, receipt)
		}
		result := receipt.Completed.Result
		if len(result.Files) < 2 || result.Files[len(result.Files)-1] != entry {
			t.Fatalf("%s: files = %v", key, result.Files)
		}
		if strings.HasSuffix(key, ".m3u8") {
			variant := must(result.Artifacts.Variant("low"))
			segments := slices.Collect(variant.Segments())
			if len(segments) == 0 || slices.ContainsFunc(segments, func(a ffmpeg.Artifact[ffmpeg.DiskPath]) bool { return !strings.HasSuffix(a.Path.Path, ".ts") }) {
				t.Fatalf("segments = %v", segments)
			}
			if _, err := result.Artifacts.Variant("missing"); err == nil {
				t.Fatal("found a missing variant")
			}
			var total uint64
			for _, file := range result.Artifacts {
				if !file.Owned || uint64(must(file.Path.Size(ctx))) != file.Bytes {
					t.Fatalf("artifact = %+v", file)
				}
				total += file.Bytes
			}
			if total != result.Bytes || result.Playback == nil || result.Playback.Master != entry {
				t.Fatalf("%d bytes, receipt says %d, playback %+v", total, result.Bytes, result.Playback)
			}
			must(ffmpeg.PlaybackInventoryFromDisk(*result.Playback))
		} else if result.Playback != nil {
			t.Fatalf("%s has a playback descriptor", key)
		}
		for _, file := range result.Files {
			client.Disk("media").AssertExists(file.Path)
		}
	}
	if events != 0 {
		t.Fatalf("%d events with events disabled", events)
	}
}

func TestPartialPublicationReachesEventsAndTheFailedReceipt(t *testing.T) {
	var failed []ffmpeg.ExportEvent
	client := application(t, true, laravel.Listen(func(_ context.Context, e ffmpeg.ExportEvent) error {
		if e.State == ffmpeg.ExportFailed {
			failed = append(failed, e)
		}
		return nil
	}))
	ctx := client.Context()
	upload(t, ctx, "clip.mkv")
	// Children can be written beside this directory, but replacing it with a file fails.
	must(0, storage.Use("media").MakeDirectory(ctx, "board/chapters.vtt"))
	output := location("media", "board/chapters.vtt")
	plan := must(ffmpeg.ExportPlanFor(location("media", "clip.mkv"), output, ffmpeg.StoryboardOperation{Interval: 0.25, Grid: [2]int{2, 2}, Size: [2]int{16, 12}}))
	err := queue.DispatchSync(ctx, must(ffmpeg.NewExportJob(ctx, plan)))
	partial, ok := errors.AsType[*ffmpeg.DiskPublicationError](err)
	if !ok || partial.Destination != output || len(partial.Published) == 0 {
		t.Fatalf("err = %v", err)
	}
	for _, child := range partial.Published {
		client.Disk("media").AssertExists(child.Path)
	}
	if len(failed) != 1 || !slices.Equal(failed[0].Published, partial.Published) || failed[0].Attempt == nil {
		t.Fatalf("failed events = %+v", failed)
	}
	receipt := must(ffmpeg.From(ctx).Result(ctx, failed[0].Attempt.JobID))
	if receipt == nil || receipt.Failed == nil || receipt.Failed.Output != output || !slices.Equal(receipt.Failed.Published, partial.Published) {
		t.Fatalf("receipt = %+v", receipt)
	}
}

func TestLegacyReceiptsDeleteTheirRecordedFiles(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	for key, text := range map[string]string{"legacy/master.m3u8": "master", "legacy/part.ts": "segment", "legacy/unrelated.ts": "keep"} {
		must(0, storage.Use("media").Put(ctx, key, []byte(text)))
	}
	var restored ffmpeg.DiskExportResult
	text := `{"output":{"disk":"media","path":"legacy/master.m3u8"},"bytes":13,"files":[{"disk":"media","path":"legacy/part.ts"},{"disk":"media","path":"legacy/master.m3u8"}]}`
	must(0, json.Unmarshal([]byte(text), &restored))
	if !restored.Artifacts.IsEmpty() || len(restored.Files) != 2 {
		t.Fatalf("restored = %+v", restored)
	}
	must(0, restored.Delete(ctx))
	client.Disk("media").AssertMissing("legacy/master.m3u8").AssertMissing("legacy/part.ts").AssertContents("legacy/unrelated.ts", "keep")
}
