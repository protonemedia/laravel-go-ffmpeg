package ffmpeg_test

import (
	"encoding/json/v2"
	"errors"
	"math"
	"strings"
	"testing"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	"go.laravel.com/storage"
)

func TestCompositionsEncodeTwoInputsToIndependentDisks(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	uploadTo(t, ctx, "inputs", "recording.mkv")
	uploadTo(t, ctx, "inputs", "other.mkv")
	video := location("media", "exports/same-name.mkv")
	audio := location("audio", "exports/same-name.mkv")
	plan := ffmpeg.NewCompositionPlan(location("inputs", "recording.mkv")).
		Input(location("inputs", "other.mkv")).
		FilterComplex("[0:v][1:v]hstack=inputs=2[wide]").
		Output(ffmpeg.NewCompositionOutput(video, must(ffmpeg.NewOutputRecipe(func(o *ffmpeg.Output) *ffmpeg.Output {
			return o.Video("ffv1").WithoutMetadata(true)
		}))).Map("[wide]")).
		Output(ffmpeg.NewCompositionOutput(audio, must(ffmpeg.NewOutputRecipe(func(o *ffmpeg.Output) *ffmpeg.Output {
			return o.Audio("pcm_s16le")
		}))).Map("1:a:0"))

	job := must(ffmpeg.NewCompositionJob(ctx, plan))
	frozen := must(json.Marshal(job))
	if strings.Contains(string(frozen), "recording.mkv") {
		t.Fatal("the queued payload holds the plan in plain text")
	}
	service := ffmpeg.From(ctx)
	id := must(service.QueueComposition(ctx, plan))
	receipt := must(service.Result(ctx, id))
	if receipt == nil || receipt.Completed == nil {
		t.Fatalf("receipt = %+v", receipt)
	}
	result := receipt.Completed.Result
	if result.Output != video || len(result.Files) != 2 || result.Files[1] != audio {
		t.Fatalf("result = %+v", result)
	}
	v, a := probeDisk(t, ctx, video), probeDisk(t, ctx, audio)
	if w, _ := must2(v.Video()).Width(); w != 128 || len(v.Streams()) != 1 {
		t.Fatalf("video width %d, %d streams", w, len(v.Streams()))
	}
	if !a.HasAudio() || a.HasVideo() {
		t.Fatal("the audio output should hold only audio")
	}
}

func must2[T any](value T, ok bool) T {
	if !ok {
		panic("missing value")
	}
	return value
}

func TestPartialCompositionPublicationReportsTheWrittenFiles(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	source := location("inputs", "original.mkv")
	uploadTo(t, ctx, "inputs", source.Path)
	lut := location("inputs", "color.cube")
	must(0, storage.Use("inputs").Put(ctx, lut.Path, []byte("LUT_3D_SIZE 2\n0 0 0\n1 0 0\n0 1 0\n1 1 0\n0 0 1\n1 0 1\n0 1 1\n1 1 1\n")))
	// A file where the second output needs a directory makes its write fail.
	must(0, storage.Use("media").Put(ctx, "blocked", []byte("existing object")))
	video := location("media", "output/lesson.mkv")
	second := location("media", "blocked/audio.flac")
	plan := ffmpeg.NewCompositionPlan(source).Resource("look", ffmpeg.FileResource(lut)).
		Output(must(ffmpeg.NewOutput().Video("ffv1").Audio("copy").To(video)).Filter(ffmpeg.LUT3DFilter("look"))).
		Output(must(ffmpeg.NewOutput().Audio("flac").To(second)))
	_, err := plan.Run(ctx)
	publication, ok := errors.AsType[*ffmpeg.DiskPublicationError](err)
	if !ok || publication.Destination != second || len(publication.Published) != 1 || publication.Published[0] != video {
		t.Fatalf("err = %v", err)
	}
	client.Disk("media").AssertExists(video.Path)
	sameInput := ffmpeg.NewCompositionPlan(source).Output(must(ffmpeg.NewOutput().Video("ffv1").To(source)))
	if sameInput.Validate() == nil {
		t.Fatal("a composition may not replace its input")
	}
}

func TestCompositionPlansRestoreAndValidate(t *testing.T) {
	out := must(ffmpeg.NewOutput().Video("libx264").To(location("media", "preview.mp4")))
	src := location("inputs", "lesson.mkv")
	plan := ffmpeg.NewCompositionPlan(src).Output(out)
	data := must(json.Marshal(plan))
	var restored ffmpeg.CompositionPlan
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(data), `"lesson.mkv"`, `"../private"`, 1)
	if json.Unmarshal([]byte(bad), &restored) == nil {
		t.Fatal("restored a path outside the disk")
	}
	if ffmpeg.NewCompositionPlan(src).Output(out).FilterComplex("movie=worker-local.mp4").Validate() == nil {
		t.Fatal("accepted a graph that reads a worker-local file")
	}
	if ffmpeg.NewCompositionPlan(src).Output(out).Output(out).Validate() == nil {
		t.Fatal("accepted duplicate outputs")
	}
	if err := ffmpeg.NewCompositionPlan(src).Output(out).Watermark(ffmpeg.NewOverlay(location("inputs", "logo.png"))).Validate(); err != nil {
		t.Fatal(err)
	}
	scaled := ffmpeg.NewOverlay(location("inputs", "logo.png")).ScaledTo(16, 0)
	if size := must(json.Marshal(scaled.Size)); string(size) != "[16,null]" {
		t.Fatalf("size = %s", size)
	}
	if err := ffmpeg.NewCompositionPlan(src).Output(out).Watermark(scaled).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{0, 0}, {-16, 9}} {
		bad := ffmpeg.NewOverlay(location("inputs", "logo.png")).ScaledTo(size[0], size[1])
		if ffmpeg.NewCompositionPlan(src).Output(out).Watermark(bad).Validate() == nil {
			t.Fatalf("accepted an overlay scaled to %v", size)
		}
	}
	song := must(ffmpeg.NewOutput().To(location("media", "song.mp3")))
	if err := ffmpeg.NewCompositionPlan(src).CoverArt(location("inputs", "art.jpg")).Output(song).Validate(); err != nil {
		t.Fatal(err)
	}
	if ffmpeg.NewCompositionPlan(src).CoverArt(location("inputs", "a.jpg")).CoverArt(location("inputs", "b.jpg")).Output(song).Validate() == nil {
		t.Fatal("accepted two covers")
	}
}

func TestQueuedResourceFiltersKeepTheirOrderAroundTheRecipe(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	uploadTo(t, ctx, "inputs", "source.mkv")
	plan := ffmpeg.NewCompositionPlan(location("inputs", "source.mkv"))
	for _, lut := range [][2]string{{"blue", "0 0 1"}, {"red", "1 0 0"}} {
		path := location("inputs", lut[0]+".cube")
		must(0, storage.Use("inputs").Put(ctx, path.Path, []byte("LUT_3D_SIZE 2\n"+strings.Repeat(lut[1]+"\n", 8))))
		plan.Resource(lut[0], ffmpeg.FileResource(path))
	}
	output := func(name string) *ffmpeg.CompositionOutput {
		return must(ffmpeg.NewOutput().Video("ffv1").Grayscale().WithoutAudio().ToDisk("media", name))
	}
	legacy := output("after.mkv").Filter(ffmpeg.LUT3DFilter("red"))
	saved := must(json.Marshal(legacy))
	if strings.Contains(string(saved), "before_filters") {
		t.Fatalf("an output without leading filters stores them: %s", saved)
	}
	var restored ffmpeg.CompositionOutput
	if err := json.Unmarshal(saved, &restored); err != nil {
		t.Fatal(err)
	}
	plan.Output(output("before.mkv").BeforeFilters(ffmpeg.LUT3DFilter("blue")).BeforeFilters(ffmpeg.LUT3DFilter("red"))).Output(&restored)
	service := ffmpeg.From(ctx)
	id := must(service.QueueComposition(ctx, plan))
	if receipt := must(service.Result(ctx, id)); receipt == nil || receipt.Completed == nil {
		t.Fatalf("receipt = %+v", receipt)
	}
	// Gray after the LUTs comes from the recipe's grayscale running last; red comes from the
	// LUT running after it.
	for name, expected := range map[string][3]int{"before.mkv": {76, 76, 76}, "after.mkv": {255, 0, 0}} {
		staged := must(service.Open(ctx, location("media", name)))
		rgb := must(ffmpeg.NewEngine().Run("-i", staged.Path(), "-map", "0:v:0", "-frames:v", "1", "-vf", "scale=1:1,format=rgb24", "-f", "rawvideo", "-")).Stdout
		must(0, staged.Close())
		if len(rgb) != 3 {
			t.Fatalf("%s: %v", name, rgb)
		}
		for i, want := range expected {
			if math.Abs(float64(int(rgb[i])-want)) > 3 {
				t.Fatalf("%s: %v, want %v", name, rgb, expected)
			}
		}
	}
}

func transformPlan(input, output ffmpeg.DiskPath, recipe ffmpeg.TransformRecipe) (*ffmpeg.ExportPlan, error) {
	return ffmpeg.ExportPlanFor(input, output, ffmpeg.TransformOperation{Recipe: recipe})
}

func TestRecipesRestoreDecimalScalarsAndClipPairs(t *testing.T) {
	var plan ffmpeg.ExportPlan
	text := `{"input":{"disk":"s3","path":"a.mkv"},"output":{"disk":"s3","path":"b.wav"},"recipe":null,` +
		`"operation":{"type":"transform","recipe":{"type":"loudness","settings":{"integrated":-18.250,"clip":[1.25e-1,2.50]}}},"video_codec":null,"audio_codec":null}`
	if err := json.Unmarshal([]byte(text), &plan); err != nil {
		t.Fatal(err)
	}
	loudness := plan.Operation().(ffmpeg.TransformOperation).Recipe.(*ffmpeg.LoudnessTransform)
	if loudness.Settings.Integrated != -18.25 || loudness.Settings.Clip.Start != 0.125 || *loudness.Settings.Clip.Duration != 2.5 ||
		loudness.Settings.TruePeak != -2 {
		t.Fatalf("settings = %+v", loudness.Settings)
	}
}

func TestInvalidRestoredTransformsFailBeforeDispatch(t *testing.T) {
	source := location("s3", "source.mkv")
	output := location("public", "out.mp4")
	valid := string(must(json.Marshal(must(transformPlan(source, output, ffmpeg.NewSpeedTransform(2))))))
	speed := `{"type":"speed","factor":2,"maps":[],"without_video":false,"without_audio":false,"two_pass":false,"video":{"params":{},"filters":[]},"audio":{"params":{},"filters":[]}}`
	if !strings.Contains(valid, speed) {
		t.Fatalf("unexpected shape: %s", valid)
	}
	for _, recipe := range []string{
		`{"type":"still","duration":-1.0,"frame_rate":30}`,
		`{"type":"speed","factor":0.0}`,
		`{"type":"speed","factor":1.5,"two_pass":true}`,
		`{"type":"speed","factor":1.5,"without_audio":true,"without_video":true}`,
		`{"type":"speed","factor":1.5,"without_audio":true,"maps":[{"video":0}]}`,
		`{"type":"speed","factor":2,"video":{"params":{"c":"copy"},"filters":["scale=2:2"]}}`,
		`{"type":"speed","factor":2,"video":{"params":{},"filters":["movie=/host/data.mp4"]}}`,
		`{"type":"loudness","settings":{"sample_rate":100}}`,
		`{"type":"loudness","settings":{"encoder":{"params":{"ac":"4"},"filters":[]}}}`,
		`{"type":"concat","following":[]}`,
		`{"type":"concat_transcoded","following":[{"disk":"s3","path":"source.mkv"}],"size":[3,4],"frame_rate":"30/1","fit":"contain"}`,
		`{"type":"audio_mix","audio":{"disk":"s3","path":"../other.wav"}}`,
		`{"type":"background_music","music":{"disk":"s3","path":"stream.m3u8"}}`,
		`{"type":"background_music","music":{"disk":"public","path":"out.mp4"}}`,
		`{"type":"background_music","music":{"disk":"s3","path":"source.mkv"},"settings":{"offset":-1.0}}`,
		`{"type":"unknown"}`,
	} {
		var plan ffmpeg.ExportPlan
		if json.Unmarshal([]byte(strings.Replace(valid, speed, recipe, 1)), &plan) == nil {
			t.Errorf("accepted %s", recipe)
		}
	}
	if _, err := transformPlan(source, location("public", "image.png"), ffmpeg.NewSpeedTransform(2)); err == nil {
		t.Fatal("accepted an image destination for a speed change")
	}
}

func TestRestoredTransformsRunOnWorkersWithIndependentDisks(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	uploadTo(t, ctx, "inputs", "clip.mkv")
	uploadTo(t, ctx, "media", "other.mkv")
	media, _ := fixture(t)
	must(0, storage.Use("media").Put(ctx, "still.jpg", must(media.Frame(0).Get())))
	service := ffmpeg.From(ctx)
	clip, other := location("inputs", "clip.mkv"), location("media", "other.mkv")

	loudness := ffmpeg.NewLoudnessTransform()
	loudness.Settings.Clip = &ffmpeg.LoudnessClip{Start: 0.25, Duration: new(1.0)}
	loudness.Settings.Encoder = *ffmpeg.NewTrack().Codec("pcm_s24le")
	mix := ffmpeg.NewAudioMixTransform(other)
	mix.Settings.AddedVolume, mix.Settings.WithoutVideo = new(0.5), true
	mix.Settings.Audio = *ffmpeg.NewTrack().Codec("pcm_s16le").Filter("volume=0.5")
	speed := ffmpeg.NewSpeedTransform(2)
	speed.TwoPass, speed.Video = true, *ffmpeg.NewTrack().Codec("libx264").Bitrate("128k")

	for _, c := range []struct {
		input        ffmpeg.DiskPath
		recipe       ffmpeg.TransformRecipe
		name         string
		video, audio bool
		duration     float64
	}{
		{location("media", "still.jpg"), ffmpeg.NewStillTransform(0.5, 12), "still.mp4", true, false, 0.5},
		{clip, speed, "speed.mp4", true, true, 0.75},
		{clip, loudness, "normalized.wav", false, true, 1.0},
		{clip, ffmpeg.NewConcatTransform(other), "concat.mkv", true, true, 3.0},
		{clip, ffmpeg.NewConcatTranscodedTransform(32, 32, "12/1", other), "conformed.mkv", true, true, 3.0},
		{clip, mix, "mix.wav", false, true, 1.5},
		{clip, ffmpeg.NewBackgroundMusicTransform(other), "music.mp4", true, true, 1.5},
	} {
		target := location("audio", c.name)
		var restored ffmpeg.ExportPlan
		if err := json.Unmarshal(must(json.Marshal(must(transformPlan(c.input, target, c.recipe)))), &restored); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		id := must(service.Queue(ctx, &restored))
		receipt := must(service.Result(ctx, id))
		if receipt == nil || receipt.Completed == nil || len(receipt.Completed.Result.Files) != 1 || receipt.Completed.Result.Files[0] != target {
			t.Fatalf("%s: receipt = %+v", c.name, receipt)
		}
		if size := must(storage.Use("audio").Size(ctx, c.name)); uint64(size) != receipt.Completed.Result.Bytes {
			t.Fatalf("%s: %d bytes on disk, receipt says %d", c.name, size, receipt.Completed.Result.Bytes)
		}
		probe := probeDisk(t, ctx, target)
		if probe.HasVideo() != c.video || probe.HasAudio() != c.audio {
			t.Fatalf("%s: video %v audio %v", c.name, probe.HasVideo(), probe.HasAudio())
		}
		near(t, c.name, must2(probe.Duration()), c.duration, 0.15)
	}
}
