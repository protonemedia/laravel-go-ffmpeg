package ffmpeg_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/storage"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// application builds a test application with a media disk and a private receipts disk.
func application(t *testing.T, events bool, listeners ...laravel.Listener) *laraveltest.Client {
	t.Helper()
	root := t.TempDir()
	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{ffmpeg.New(func(c *ffmpeg.LaravelConfig) {
			c.Engine.TemporaryFilesRoot = root
			c.EnableEvents = events
		})},
		Configure: func(cfg *config.Config, _ *config.Env) {
			for _, name := range []string{"local", "receipts", "media", "inputs", "audio", "keys"} {
				cfg.Filesystems.Disks[name] = config.LocalDisk{Root: filepath.Join(root, name)}
			}
			cfg.Filesystems.Disks["media"] = config.LocalDisk{Root: filepath.Join(root, "media"), Mount: "/media", Public: true}
		},
		Listeners: listeners,
	}, laraveltest.Env(map[string]string{
		"QUEUE_CONNECTION":    "sync",
		"FFMPEG_QUEUE":        "conversions",
		"FFMPEG_RESULTS_DISK": "receipts",
	}))
}

func location(disk, key string) ffmpeg.DiskPath { return must(ffmpeg.NewDiskPath(disk, key)) }

// upload stores the fixture video on the media disk at key.
func upload(t *testing.T, ctx context.Context, key string) { uploadTo(t, ctx, "media", key) }

// uploadTo stores the fixture video on disk at key.
func uploadTo(t *testing.T, ctx context.Context, disk, key string) {
	t.Helper()
	_, dir := fixture(t)
	data, err := os.ReadFile(filepath.Join(dir, "video.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Use(disk).Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
}

// probeDisk stages a published file and probes it.
func probeDisk(t *testing.T, ctx context.Context, at ffmpeg.DiskPath) *ffmpeg.ProbeResult {
	t.Helper()
	staged, err := ffmpeg.From(ctx).Open(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	return must(staged.Probe())
}

func TestPackageReadsTheEnvironmentAndAppliesOverrides(t *testing.T) {
	env := config.NewEnv(map[string]string{
		"FFMPEG_TIMEOUT": "90", "FFMPEG_QUEUE_TRIES": "3", "FFMPEG_QUEUE_BACKOFF": "5, 30",
		"FFMPEG_ENABLE_EVENTS": "false", "FFMPEG_THREADS": "2",
	})
	cfg := ffmpeg.LaravelConfigFromEnv(env)
	if cfg.Engine.Timeout != 90*time.Second || cfg.QueueTries != 3 || cfg.EnableEvents || cfg.Engine.Threads != 2 ||
		len(cfg.QueueBackoff) != 2 || cfg.QueueBackoff[1] != 30*time.Second || cfg.ResultsDisk != "local" {
		t.Fatalf("unexpected settings: %+v", cfg)
	}
	// An invalid backoff list keeps the default rather than half of the list.
	if got := ffmpeg.LaravelConfigFromEnv(config.NewEnv(map[string]string{"FFMPEG_QUEUE_BACKOFF": "5,x"})).QueueBackoff; len(got) != 1 || got[0] != 0 {
		t.Fatalf("backoff = %v", got)
	}

	client := application(t, true)
	service := ffmpeg.From(client.Context())
	if service.Config().ResultsDisk != "receipts" || service.Config().Queue != "conversions" || service.Config().EnableEvents != true {
		t.Fatalf("package settings: %+v", service.Config())
	}
	client.Command("ffmpeg:doctor --encoder=libx264").AssertSuccessful().AssertOutputContains("FFmpeg 9.")
	client.Command("ffmpeg:doctor --json --encoder=missing-encoder").AssertExitCode(1).AssertOutputContains(`"missing-encoder"`)
	client.Command("ffmpeg:doctor --require=nonsense").AssertFailed()
}

func TestDiskPathsRejectKeysOutsideTheDisk(t *testing.T) {
	for _, key := range []string{"", "a//b", "../x.mp4", "a/./b", "https://example.com/x.mp4", "s3:bucket.mp4", `a\b`, "a/.laravel-storage-tmp/x", "a\nb"} {
		if _, err := ffmpeg.NewDiskPath("media", key); err == nil {
			t.Errorf("%q was accepted", key)
		}
	}
	if _, err := ffmpeg.NewDiskPath(" ", "x.mp4"); err == nil {
		t.Error("a blank disk was accepted")
	}
	if _, err := ffmpeg.NewDiskPath("media", "lessons/c:3.mp4"); err != nil {
		t.Errorf("a colon after a slash is a key, not a scheme: %v", err)
	}
}

func TestExportsRunDirectlyAndOnTheQueueWithReceipts(t *testing.T) {
	var states []ffmpeg.ExportState
	client := application(t, true, laravel.Listen(func(_ context.Context, e ffmpeg.ExportEvent) error {
		states = append(states, e.State)
		return nil
	}))
	ctx := client.Context()
	upload(t, ctx, "uploads/lesson.mkv")
	service := ffmpeg.From(ctx)

	export, err := service.FromDisk("media", "uploads/lesson.mkv").Encode(func(o *ffmpeg.Output) *ffmpeg.Output {
		return o.Video("libx264").Audio("aac").Resize(32, 24)
	}).To("encoded/lesson.mp4")
	if err != nil {
		t.Fatal(err)
	}
	result, err := export.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Output != location("media", "encoded/lesson.mp4") || len(result.Files) != 1 || result.Bytes == 0 {
		t.Fatalf("receipt = %+v", result)
	}
	if states[0] != ffmpeg.ExportStarting || states[len(states)-1] != ffmpeg.ExportCompleted {
		t.Fatalf("events = %v", states)
	}
	client.Disk("media").AssertExists("encoded/lesson.mp4")

	frame := must(ffmpeg.ExportPlanFor(location("media", "uploads/lesson.mkv"), location("media", "posters/lesson.jpg"), ffmpeg.FrameOperation{At: 0.5, Size: &[2]int{32, 24}}))
	id, err := frame.Queue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Result(ctx, id)
	if err != nil || receipt == nil || receipt.Completed == nil || receipt.Completed.Attempt != 1 ||
		receipt.Completed.Result.Output != location("media", "posters/lesson.jpg") {
		t.Fatalf("receipt = %+v, %v", receipt, err)
	}
	client.Disk("receipts").AssertExists("ffmpeg/jobs/" + string(id) + ".json")
	if missing, err := service.Result(ctx, "unknown"); missing != nil || err != nil {
		t.Fatalf("unknown job = %+v, %v", missing, err)
	}

	if err := result.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	client.Disk("media").AssertMissing("encoded/lesson.mp4").AssertExists("uploads/lesson.mkv")
}

func png(t *testing.T) []byte {
	t.Helper()
	return must(ffmpeg.NewEngine().Run("-f", "lavfi", "-i", "color=size=48x32", "-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1")).Stdout
}

func TestSequencesStageTheExactRangeOfImagesFromADisk(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	image := png(t)
	for _, key := range []string{"lesson/shot-0003.png", "lesson/shot-0004.png", "lesson/shot-0005.png"} {
		must(0, storage.Use("media").Put(ctx, key, image))
	}
	service := ffmpeg.From(ctx)
	pattern := location("media", "lesson/shot-%04d.png")
	sequence := must(service.OpenSequence(ctx, pattern, 2, "5", 4))
	if must(service.OpenSequence(ctx, pattern, 2, "5", 4)).Identity() != sequence.Identity() {
		t.Fatal("the same range has two identities")
	}
	a, b := must(service.Open(ctx, location("media", "lesson/shot-0004.png"))), must(service.Open(ctx, location("media", "lesson/shot-0004.png")))
	if a.Identity() != b.Identity() || b.Label() != "lesson/shot-0004.png" {
		t.Fatalf("identity %d/%d, label %s", a.Identity(), b.Identity(), b.Label())
	}
	must(0, a.Close())
	if _, err := os.Stat(a.Path()); err == nil {
		t.Fatal("Close kept the downloaded copy")
	}
	metadata := must(sequence.Probe())
	if width, _ := must2(metadata.Video()).Width(); width != 48 {
		t.Fatalf("width = %d", width)
	}
	if duration, _ := metadata.Duration(); duration != 0.4 {
		t.Fatalf("duration = %v", duration)
	}
	if _, err := service.OpenSequence(ctx, pattern, 3, "5", 4); err == nil {
		t.Fatal("opened a range with a missing image")
	}
	must(0, storage.Use("local").Put(ctx, "file.png", image))
	if !must(service.OpenDefault(ctx, "file.png")).IsValid() {
		t.Fatal("the default disk image is invalid")
	}
}

type imageForm struct {
	Image *web.Upload `json:"image"`
}

func (f *imageForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Image, rule.Required))
}

func TestUploadsOutliveTheirRequestForm(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{Bare: func(router *routing.Router, _ *config.Config) {
		router.Post("/size", func(r *web.Request) *web.Response {
			form, err := r.Validate[imageForm]()
			if err != nil {
				return web.Fail(err)
			}
			media, err := ffmpeg.NewEngine().OpenUpload(form.Image)
			if err != nil {
				return web.Fail(err)
			}
			// The request's temporary copy disappears before FFmpeg reads the media.
			must(0, os.Remove(form.Image.Path()))
			metadata, err := media.Probe()
			if err != nil {
				return web.Fail(err)
			}
			width, _ := must2(metadata.Video()).Width()
			return web.Text(strconv.Itoa(width))
		})
	}}})
	client.Upload("/size", nil, webtest.File{Field: "image", Name: "untrusted-name.png", Content: png(t)}).AssertOK().AssertSee("48")
}
