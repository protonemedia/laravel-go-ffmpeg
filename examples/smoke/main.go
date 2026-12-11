// Command smoke is a minimal Laravel Go application that installs the package the way an
// application does. smoke_test.go builds it, runs its server and a queue worker, and drives
// the main integration scenarios over HTTP.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/session"
	"go.laravel.com/storage"
	"go.laravel.com/web"
)

func main() {
	laravel.Run(options())
}

func options() laravel.Options {
	return laravel.Options{
		Packages:  []laravel.Package{ffmpeg.New()},
		Configure: configure,
		Routes:    laravel.Routes{Web: routes, Health: "/up"},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[User]{})
		},
		Drivers:    []db.Driver{sqlite.Driver},
		Migrations: []db.Migration{{Name: "0001_create_tables", Run: migrate}},
		Seeders:    []laravel.Seeder{{Name: "database", Run: seed}},
		Listeners:  []laravel.Listener{laravel.Listen(storeQueuedPlayback)},
		Jobs:       []any{MarkThumbnailReady{}},
	}
}

func configure(cfg *config.Config, _ *config.Env) {
	cfg.Filesystems.Disks["uploads"] = config.LocalDisk{Root: "storage/app/uploads"}
	cfg.Filesystems.Disks["assets"] = config.LocalDisk{Root: "storage/app/assets"}
	cfg.Filesystems.Disks["media"] = config.LocalDisk{Root: "storage/app/media"}
	cfg.Filesystems.Disks["streams"] = config.LocalDisk{Root: "storage/app/streams"}
	cfg.Filesystems.Disks["keys"] = config.LocalDisk{Root: "storage/app/keys"}
}

type User struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	Email         string    `json:"email"`
	Password      string    `json:"-"`
	RememberToken *string   `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (u User) AuthIdentifier() string { return strconv.FormatInt(u.ID, 10) }
func (u User) AuthPassword() string   { return u.Password }
func (u User) AuthRememberToken() string {
	if u.RememberToken == nil {
		return ""
	}
	return *u.RememberToken
}

type Lesson struct {
	ID             int64                            `json:"id"`
	OwnerID        int64                            `json:"owner_id"`
	Source         string                           `json:"source"`
	Thumbnail      *string                          `json:"thumbnail"`
	HLSJob         *string                          `json:"-"`
	ParallelTicket *db.JSON[*ffmpeg.ParallelExport] `json:"-"`
	HLSPlayback    *db.JSON[*ffmpeg.DiskInventory]  `json:"-"`
	CreatedAt      time.Time                        `json:"created_at"`
	UpdatedAt      time.Time                        `json:"updated_at"`
}

// AuthorizePlayback lets only the owner stream the lesson.
func (l Lesson) AuthorizePlayback(r *web.Request) error {
	return auth.Authorize(r, func(_ context.Context, user *User) error {
		return auth.Allow(user.ID == l.OwnerID)
	})
}

func (l Lesson) PlaybackInventory() *ffmpeg.DiskInventory {
	if l.HLSPlayback == nil {
		return nil
	}
	return l.HLSPlayback.V
}

func migrate(ctx context.Context) error {
	err := schema.Create(ctx, "users", func(table *schema.Blueprint) {
		table.ID()
		table.String("name")
		table.String("email").Unique()
		table.String("password")
		table.RememberToken()
		table.Timestamps()
	})
	if err != nil {
		return err
	}
	err = schema.Create(ctx, "lessons", func(table *schema.Blueprint) {
		table.ID()
		table.ForeignID("owner_id")
		table.String("source")
		table.String("thumbnail").Nullable()
		table.String("hls_job").Nullable()
		table.JSON("parallel_ticket").Nullable()
		table.JSON("hls_playback").Nullable()
		table.Timestamps()
	})
	if err != nil {
		return err
	}
	return errors.Join(session.CreateTable(ctx), cache.CreateTables(ctx), queue.CreateTables(ctx))
}

func seed(ctx context.Context) error {
	for _, name := range []string{"Owner", "Other"} {
		user := User{Name: name, Email: name + "@example.com", Password: "-"}
		if err := model.Create(ctx, &user); err != nil {
			return err
		}
	}
	return nil
}

// storeQueuedPlayback saves the inventory of a queued HLS plan on its lesson.
func storeQueuedPlayback(ctx context.Context, event ffmpeg.ExportEvent) error {
	if event.State != ffmpeg.ExportCompleted || event.Attempt == nil || event.Result.Playback == nil {
		return nil
	}
	lesson, err := model.Query[Lesson]().Where("hls_job", "=", string(event.Attempt.JobID)).First(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return model.Update(ctx, &lesson, db.Values{"hls_job": nil, "hls_playback": db.NewJSON(event.Result.Playback)})
}

// MarkThumbnailReady runs after the queued frame capture in the same chain.
type MarkThumbnailReady struct {
	LessonID int64  `json:"lesson_id"`
	Path     string `json:"path"`
}

func (j MarkThumbnailReady) Handle(ctx context.Context) error {
	lesson, err := model.Find[Lesson](ctx, j.LessonID)
	if err != nil {
		return err
	}
	return model.Update(ctx, &lesson, db.Values{"thumbnail": j.Path})
}

func routes(route *routing.Router, _ *config.Config) {
	route.Get("/login/{user}", login)
	ffmpeg.PlaybackRoutes(route, "/lessons/{lesson}/hls",
		ffmpeg.ModelPlayback(model.FromRoute[Lesson], "lesson"),
	).Name("lessons.hls")

	route.Middleware(auth.Authenticate{}).Group(func(route *routing.Router) {
		route.Post("/lessons", store).Limits(web.Limits{Uploads: 32 << 20})
		route.Get("/lessons/{lesson}", show)
		route.Post("/lessons/{lesson}/encode", encode)
		route.Post("/lessons/{lesson}/watermark", watermark)
		route.Post("/lessons/{lesson}/thumbnail", thumbnail)
		route.Post("/lessons/{lesson}/hls", queueHLS)
		route.Post("/lessons/{lesson}/parallel-hls", queueParallelHLS)
	})
}

func login(r *web.Request) *web.Response {
	user, err := model.FromRoute[User](r, "user")
	if err != nil {
		return web.Fail(err)
	}
	if err := auth.Login(r, &user, false); err != nil {
		return web.Fail(err)
	}
	return web.JSON(user)
}

type storeLesson struct {
	Video *web.Upload `json:"video" validate:"required"`
}

// store probes the upload, keeps it on the uploads disk and creates the lesson.
func store(r *web.Request) *web.Response {
	form, err := r.Validate[storeLesson]()
	if err != nil {
		return web.Fail(err)
	}
	media, err := ffmpeg.From(r).Engine().OpenUpload(form.Video)
	if err != nil {
		return web.Fail(err)
	}
	metadata, err := media.Probe()
	if err != nil {
		return web.Abortf(http.StatusUnprocessableEntity, "This file isn't a video we can read.")
	}
	duration, _ := metadata.Duration()
	path, err := form.Video.Store(r, storage.Use("uploads"), "lessons")
	if err != nil {
		return web.Fail(err)
	}
	lesson := Lesson{OwnerID: auth.User[User](r).ID, Source: path}
	if err := model.Create(r, &lesson); err != nil {
		return web.Fail(err)
	}
	return web.JSON(map[string]any{"id": lesson.ID, "duration": duration})
}

func find(r *web.Request) (*Lesson, error) {
	lesson, err := model.FromRoute[Lesson](r, "lesson")
	if err != nil {
		return nil, err
	}
	err = auth.Authorize(r, func(_ context.Context, user *User) error { return auth.Allow(user.ID == lesson.OwnerID) })
	return &lesson, err
}

func paths(lesson *Lesson, name string) (ffmpeg.DiskPath, ffmpeg.DiskPath, error) {
	input, err := ffmpeg.NewDiskPath("uploads", lesson.Source)
	if err != nil {
		return input, input, err
	}
	output, err := ffmpeg.NewDiskPath("media", fmt.Sprintf("lessons/%d/%s", lesson.ID, name))
	return input, output, err
}

// show collects a finished parallel export and signs the playback URL.
func show(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	if lesson.ParallelTicket != nil && lesson.ParallelTicket.V != nil {
		result, err := lesson.ParallelTicket.V.Result(r)
		if err != nil {
			return web.Fail(err)
		}
		if result != nil && result.Completed != nil {
			playback := result.Completed.Playback
			if err := model.Update(r, lesson, db.Values{"parallel_ticket": nil, "hls_playback": db.NewJSON(&playback)}); err != nil {
				return web.Fail(err)
			}
		}
	}
	var playback *string
	if lesson.PlaybackInventory() != nil {
		url, err := ffmpeg.PlaybackURL(r, "lessons.hls", date.Now(r).Add(10*time.Minute), map[string]string{
			"lesson": strconv.FormatInt(lesson.ID, 10),
		})
		if err != nil {
			return web.Fail(err)
		}
		playback = &url
	}
	return web.JSON(map[string]any{"lesson": lesson, "playback": playback})
}

func encode(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	export, err := ffmpeg.From(r).FromDisk("uploads", lesson.Source).
		Encode(func(o *ffmpeg.Output) *ffmpeg.Output {
			return o.Video("libx264").Preset("veryfast").Width(320).Audio("aac")
		}).
		ToDisk("media", fmt.Sprintf("lessons/%d/encoded.mp4", lesson.ID))
	if err != nil {
		return web.Fail(err)
	}
	result, err := export.Run(r)
	if err != nil {
		return web.Fail(err)
	}
	return web.JSON(result)
}

// watermark draws the logo, scaled to 16 pixels wide, 8 pixels from the top-right corner.
func watermark(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	input, output, err := paths(lesson, "branded.mp4")
	if err != nil {
		return web.Fail(err)
	}
	logo, err := ffmpeg.NewDiskPath("assets", "logo.png")
	if err != nil {
		return web.Fail(err)
	}
	branded, err := ffmpeg.NewOutput().Video("libx264").Preset("veryfast").Audio("aac").ToDisk(output.Disk, output.Path)
	if err != nil {
		return web.Fail(err)
	}
	overlay := ffmpeg.NewOverlay(logo).ScaledTo(16, 0)
	overlay.Vertical = ffmpeg.Near(8)
	overlay.Horizontal = ffmpeg.Far(8)
	result, err := ffmpeg.NewCompositionPlan(input).Watermark(overlay).Output(branded).Run(r)
	if err != nil {
		return web.Fail(err)
	}
	return web.JSON(result)
}

// thumbnail chains a queued frame capture with the application's own job.
func thumbnail(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	input, output, err := paths(lesson, "poster.jpg")
	if err != nil {
		return web.Fail(err)
	}
	plan, err := ffmpeg.ExportPlanFor(input, output, ffmpeg.FrameOperation{At: 1})
	if err != nil {
		return web.Fail(err)
	}
	job, err := ffmpeg.NewExportJob(r, plan)
	if err != nil {
		return web.Fail(err)
	}
	if _, err := queue.NewChain(job, MarkThumbnailReady{LessonID: lesson.ID, Path: output.Path}).Dispatch(r); err != nil {
		return web.Fail(err)
	}
	return web.NoContent()
}

// queueHLS queues an HLS plan. storeQueuedPlayback stores its inventory.
func queueHLS(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	input, output, err := paths(lesson, "hls/master.m3u8")
	if err != nil {
		return web.Fail(err)
	}
	plan, err := ffmpeg.ExportPlanFor(input, output, ffmpeg.HLSOperation{
		SegmentSeconds: 1,
		Renditions: []ffmpeg.VideoRendition{
			{Name: "low", Bitrate: 200_000, Size: &[2]int{160, 90}},
			{Name: "high", Bitrate: 400_000, Size: &[2]int{320, 180}},
		},
	})
	if err != nil {
		return web.Fail(err)
	}
	id, err := plan.Queue(r)
	if err != nil {
		return web.Fail(err)
	}
	job := string(id)
	if err := model.Update(r, lesson, db.Values{"hls_job": &job}); err != nil {
		return web.Fail(err)
	}
	return web.NoContent()
}

// queueParallelHLS encodes encrypted variants as a batch, with keys on a separate disk.
func queueParallelHLS(r *web.Request) *web.Response {
	lesson, err := find(r)
	if err != nil {
		return web.Fail(err)
	}
	input, err := ffmpeg.NewDiskPath("uploads", lesson.Source)
	if err != nil {
		return web.Fail(err)
	}
	output, err := ffmpeg.NewDiskPath("streams", fmt.Sprintf("lessons/%d/master.m3u8", lesson.ID))
	if err != nil {
		return web.Fail(err)
	}
	dispatched, err := ffmpeg.NewParallelHLS(input, output, 1).
		Variant(ffmpeg.NewHLSVariant("small", 200_000).Width(160).Preset("veryfast")).
		Variant(ffmpeg.NewHLSVariant("large", 400_000).Width(320).Preset("veryfast")).
		Encrypt().
		KeyDisk("keys").
		RotateKeys(2).
		Dispatch(r)
	if err != nil {
		return web.Fail(err)
	}
	if err := model.Update(r, lesson, db.Values{"parallel_ticket": db.NewJSON(&dispatched.Export)}); err != nil {
		return web.Fail(err)
	}
	return web.NoContent()
}
