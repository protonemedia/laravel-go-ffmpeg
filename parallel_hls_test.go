package ffmpeg_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/queuetest"
	"go.laravel.com/storage"
)

// downstream runs after the export in a chain.
type downstream struct{}

func (downstream) Handle(ctx context.Context) error {
	return storage.Use("receipts").Put(ctx, "downstream", []byte("ran"))
}

// workers builds an application whose jobs wait on the database queue of root. Several
// applications on one root act as separate workers.
func workers(t *testing.T, root string) *laraveltest.Client {
	t.Helper()
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{ffmpeg.New(func(c *ffmpeg.LaravelConfig) {
			c.Engine.TemporaryFilesRoot = root
			c.Engine.Timeout = time.Hour
			c.QueueTries = 3
			c.QueueBackoff = []time.Duration{0}
		})},
		Drivers: []db.Driver{sqlite.Driver},
		Jobs:    []any{downstream{}},
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.Database.URL = "sqlite://" + filepath.Join(root, "queue.sqlite")
			for _, name := range []string{"uploads", "keys", "receipts"} {
				cfg.Filesystems.Disks[name] = config.LocalDisk{Root: filepath.Join(root, name)}
			}
			cfg.Filesystems.Disks["media"] = config.LocalDisk{Root: filepath.Join(root, "media"), Mount: "/media", Public: true}
			cfg.Filesystems.Disks["cdn"] = config.LocalDisk{Root: filepath.Join(root, "cdn"), Public: true}
			cfg.Filesystems.Disks["public-alias"] = config.LocalDisk{Root: filepath.Join(root, "media/hidden")}
		},
	}, laraveltest.Queue("database"), laraveltest.Env(map[string]string{
		"FFMPEG_QUEUE":            "conversions",
		"FFMPEG_QUEUE_CONNECTION": "database",
		"FFMPEG_RESULTS_DISK":     "receipts",
	}))
	return client
}

func parallelSetup(t *testing.T) (*laraveltest.Client, string) {
	t.Helper()
	root := t.TempDir()
	client := workers(t, root)
	must(0, queue.CreateTables(client.Context()))
	must(0, os.MkdirAll(filepath.Join(root, "uploads"), 0o700))
	generate(t, "-f", "lavfi", "-i", "testsrc2=s=96x64:r=12:d=1", "-f", "lavfi", "-i", "sine=frequency=450:sample_rate=48000:duration=1",
		"-c:v", "ffv1", "-c:a", "pcm_s16le", filepath.Join(root, "uploads/lesson.mkv"))
	return client, root
}

func parallelPlan() *ffmpeg.ParallelHLS {
	return ffmpeg.NewParallelHLS(location("uploads", "lesson.mkv"), location("media", "lessons/master.m3u8"), 0.5)
}

func twoGroups() *ffmpeg.ParallelHLS {
	return parallelPlan().Variant(ffmpeg.NewHLSVariant("small", 90000).Resize(48, 32)).Variant(ffmpeg.NewHLSVariant("large", 160000))
}

func work(client *laraveltest.Client, options string) {
	client.Command("queue:work database --queue=conversions --sleep=0 " + options).AssertSuccessful()
}

// duplicateNext redelivers the oldest job, as a broker would after a lost acknowledgement.
func duplicateNext(t *testing.T, client *laraveltest.Client) {
	t.Helper()
	must(db.Exec(client.Context(), `INSERT INTO jobs (queue, payload, attempts, available_at, created_at)
		SELECT queue, payload, 0, available_at, created_at FROM jobs ORDER BY id LIMIT 1`))
}

func TestParallelHLSGroupsTransitiveRenditionsIntoIndependentJobs(t *testing.T) {
	client := application(t, false)
	ctx := client.Context()
	queued := queuetest.New(client)
	workflow := parallelPlan().
		Variant(ffmpeg.NewHLSVariant("first", 90000).AudioGroup("main")).
		Variant(ffmpeg.NewHLSVariant("second", 140000).SubtitleGroup("captions")).
		Variant(ffmpeg.NewHLSVariant("bridge", 220000).AudioGroup("main").SubtitleGroup("captions")).
		Variant(ffmpeg.NewHLSVariant("separate", 250000).SubtitleGroup("main")).
		Rendition(ffmpeg.AudioRendition("main", "English", "0:a:0")).
		Rendition(ffmpeg.SubtitleRendition("captions", "English", "0:s:0")).
		Rendition(ffmpeg.SubtitleRendition("main", "French", "0:s:1"))
	pending := must(workflow.Pending(ctx))
	if pending.Export().Groups != 2 {
		t.Fatalf("%d groups", pending.Export().Groups)
	}
	must(pending.Dispatch(ctx))
	queued.AssertBatchCount(1)
	queued.AssertBatched(func(batch queue.Batched) bool {
		return len(batch.Jobs) == 2 && batch.Connection == "" && batch.Queue == "conversions"
	})
	if _, err := parallelPlan().Variant(ffmpeg.NewHLSVariant("v", 12000)).Rendition(ffmpeg.AudioRendition("unused", "English", "0:a")).Pending(ctx); err == nil {
		t.Error("accepted an unused rendition group")
	}
	if _, err := parallelPlan().Variant(ffmpeg.NewHLSVariant("v", 12000).SubtitleGroup("unknown")).Pending(ctx); err == nil {
		t.Error("accepted an unknown subtitle group")
	}
}

func TestParallelHLSWorkersEncodeGroupsAndRedeliveryReusesCommittedInventories(t *testing.T) {
	app, root := parallelSetup(t)
	ctx := app.Context()
	pending := must(twoGroups().Encrypt().Pending(ctx))
	export := pending.Export()
	chain := must(pending.Chain(ctx))
	must(chain.Then(downstream{}).Dispatch(ctx))
	other := workers(t, root)

	work(app, "--max-jobs=1 --stop-when-empty") // Start the chain's batch.
	duplicateNext(t, app)
	work(other, "--max-jobs=1 --stop-when-empty")
	work(app, "--max-jobs=1 --stop-when-empty")
	if _, err := os.Stat(filepath.Join(root, "media", export.Master().Path)); err == nil {
		t.Fatal("the master was published before the finalizer")
	}
	must(0, os.Remove(filepath.Join(root, "uploads/lesson.mkv")))
	work(other, "--max-jobs=1 --stop-when-empty") // A duplicate member, with its input already gone.
	if _, err := os.Stat(filepath.Join(root, "receipts/downstream")); err == nil {
		t.Fatal("the chain continued before the finalizer")
	}
	duplicateNext(t, app) // Redeliver the finalizer after it removed the private inventories.
	work(app, "--stop-when-empty")

	result := must(export.Result(other.Context()))
	if result == nil || result.Completed == nil {
		t.Fatalf("result = %+v", result)
	}
	completed := result.Completed
	must(ffmpeg.PlaybackInventoryFromDisk(completed.Playback))
	physical := filepath.Join(root, "media", completed.Master.Path)
	text := string(must(os.ReadFile(physical)))
	if completed.Playback.Master != completed.Master || len(completed.Playback.Locations) != 2 ||
		!strings.Contains(text, `STABLE-VARIANT-ID="small"`) || !strings.Contains(text, `STABLE-VARIANT-ID="large"`) ||
		!strings.Contains(text, "laravel-ffmpeg/queued/") {
		t.Fatalf("master %s, playback %+v", text, completed.Playback)
	}
	for logical, key := range completed.Playback.Locations {
		info := must(os.Stat(filepath.Join(root, key.Disk, key.Path)))
		if key.Disk != "receipts" || !slices.Contains(completed.Files, key) || info.Size() != 16 {
			t.Fatalf("key %s at %+v", logical, key)
		}
		if _, err := os.Stat(filepath.Join(root, "media/lessons", logical)); err == nil {
			t.Fatalf("key %s is on the media disk", logical)
		}
	}
	unique := slices.Clone(completed.Files)
	slices.SortFunc(unique, func(a, b ffmpeg.DiskPath) int { return strings.Compare(a.Disk+"/"+a.Path, b.Disk+"/"+b.Path) })
	if len(slices.Compact(unique)) != len(completed.Files) {
		t.Fatal("the receipt lists a file twice")
	}
	for _, missing := range []string{"media/lessons/master.m3u8", "receipts/laravel-ffmpeg/queued/" + export.ID + "/inventories/0.json"} {
		if _, err := os.Stat(filepath.Join(root, missing)); err == nil {
			t.Fatalf("%s exists", missing)
		}
	}
	app.Disk("receipts").AssertExists("downstream")
	app.AssertDatabaseCount("failed_jobs", 0)
	must(0, result.DeleteFiles(ctx))
	must(0, result.DeleteFiles(ctx))
	if _, err := os.Stat(physical); err == nil {
		t.Fatal("the master survived deletion")
	}
	if again := must(export.Result(ctx)); again == nil || again.Completed == nil || again.Completed.Master != completed.Master {
		t.Fatalf("receipt changed: %+v", again)
	}
	must(0, export.ForgetResult(ctx))
	if must(export.Result(ctx)) != nil {
		t.Fatal("the receipt survived ForgetResult")
	}
}

func TestParallelHLSKeysOnlyReachAPrivateDisk(t *testing.T) {
	client, _ := parallelSetup(t)
	ctx := client.Context()
	for _, disk := range []string{"media", "public-alias", "cdn"} {
		if _, err := twoGroups().Encrypt().KeyDisk(disk).Pending(ctx); err == nil {
			t.Errorf("stored keys on %s", disk)
		}
	}
	must(twoGroups().Encrypt().KeyDisk("keys").Pending(ctx))
}

func TestParallelHLSCancellationKeepsTheWrittenFiles(t *testing.T) {
	app, _ := parallelSetup(t)
	ctx := app.Context()
	dispatched := must(twoGroups().Dispatch(ctx))
	work(app, "--max-jobs=1 --stop-when-empty")
	must(0, dispatched.Cancel(ctx))
	work(app, "--stop-when-empty")
	result := must(dispatched.Export.Result(ctx))
	if result == nil || result.Cancelled == nil || len(result.Cancelled.Files) == 0 {
		t.Fatalf("result = %+v", result)
	}
	for _, file := range result.Files() {
		app.Disk(file.Disk).AssertExists(file.Path)
	}
	app.Disk("media").AssertMissing(dispatched.Export.Master().Path)
	must(0, result.DeleteFiles(ctx))
	for _, file := range result.Files() {
		app.Disk(file.Disk).AssertMissing(file.Path)
	}
}

func TestParallelHLSFailedGroupBlocksTheMasterAndReportsItsFiles(t *testing.T) {
	app, _ := parallelSetup(t)
	ctx := app.Context()
	// The large group maps a stream the input lacks.
	dispatched := must(parallelPlan().Variant(ffmpeg.NewHLSVariant("small", 90000).Resize(48, 32)).
		Variant(ffmpeg.NewHLSVariant("broken", 160000).AudioGroup("missing")).
		Rendition(ffmpeg.AudioRendition("missing", "Missing", "0:a:7")).Dispatch(ctx))
	work(app, "--stop-when-empty")
	result := must(dispatched.Export.Result(ctx))
	if result == nil || result.Failed == nil {
		t.Fatalf("result = %+v", result)
	}
	app.Disk("media").AssertMissing(dispatched.Export.Master().Path)
	for _, file := range result.Files() {
		app.Disk(file.Disk).AssertExists(file.Path)
	}
}

func TestParallelHLSSingleGroupRunsInOneJob(t *testing.T) {
	app, root := parallelSetup(t)
	ctx := app.Context()
	dispatched := must(parallelPlan().
		Variant(ffmpeg.NewHLSVariant("small", 90000).Resize(48, 32).AudioGroup("main")).
		Variant(ffmpeg.NewHLSVariant("large", 160000).AudioGroup("main")).
		Rendition(ffmpeg.AudioRendition("main", "English", "0:a:0")).Dispatch(ctx))
	if dispatched.First == "" {
		t.Fatal("a single group was batched")
	}
	app.AssertDatabaseCount("jobs", 1)
	work(app, "--stop-when-empty")
	result := must(dispatched.Export.Result(ctx))
	if result == nil || result.Completed == nil {
		t.Fatalf("result = %+v", result)
	}
	master := string(must(os.ReadFile(filepath.Join(root, "media", result.Completed.Master.Path))))
	if !strings.Contains(master, `TYPE=AUDIO,GROUP-ID="main"`) || strings.Count(master, "#EXT-X-STREAM-INF") != 2 {
		t.Fatalf("master = %s", master)
	}
}
