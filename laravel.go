package ffmpeg

import (
	"context"
	"errors"
	"io/fs"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	json "encoding/json/v2"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/event"
	"go.laravel.com/queue"
	"go.laravel.com/storage"
)

// LaravelConfig holds the package's settings. [New] reads them from the FFMPEG_* environment
// variables with [LaravelConfigFromEnv], then applies its configure functions.
type LaravelConfig struct {
	// Engine holds the settings of the service's [Engine]: FFMPEG_BINARIES, FFPROBE_BINARIES,
	// FFMPEG_TEMPORARY_FILES_ROOT, FFMPEG_VERIFY_VERSION, FFMPEG_REDACT_CREDENTIALS,
	// FFMPEG_THREADS, FFMPEG_TIMEOUT and FFMPEG_IDLE_TIMEOUT.
	Engine Config
	// EnableEvents dispatches [ExportEvent] and [ParallelHLSFinished] events. Reads
	// FFMPEG_ENABLE_EVENTS and defaults to true. Job receipts are written either way.
	EnableEvents bool
	// ResultsDisk names a private disk shared by workers and the processes that read job
	// results. Reads FFMPEG_RESULTS_DISK and defaults to local.
	ResultsDisk string
	// QueueConnection is the queue connection for export jobs, from FFMPEG_QUEUE_CONNECTION.
	// Empty uses the application's default connection.
	QueueConnection string
	// Queue is the queue name for export jobs, from FFMPEG_QUEUE. Empty uses the connection's
	// default queue.
	Queue string
	// QueueTries is the total number of attempts, including the first, from
	// FFMPEG_QUEUE_TRIES. Defaults to 1.
	QueueTries int
	// QueueBackoff holds the delays between failed attempts, from the comma-separated seconds
	// in FFMPEG_QUEUE_BACKOFF. The final delay repeats. Defaults to no delay.
	QueueBackoff []time.Duration
	// QueueTimeout overrides the worker timeout, which otherwise is the engine's Timeout plus
	// 30 seconds. Reads FFMPEG_QUEUE_TIMEOUT in seconds.
	QueueTimeout time.Duration
}

// LaravelConfigFromEnv builds the settings from FFMPEG_* environment variables, using the
// defaults of [DefaultConfig] for unset engine settings. Timeouts and backoff delays are whole
// seconds.
func LaravelConfigFromEnv(env *config.Env) LaravelConfig {
	engine := configFrom(env.Lookup)
	engine.Threads = env.Int("FFMPEG_THREADS", engine.Threads)
	seconds := func(name string, fallback time.Duration) time.Duration {
		if _, ok := env.Lookup(name); !ok {
			return fallback
		}
		return time.Duration(env.Int(name, int(fallback/time.Second))) * time.Second
	}
	engine.Timeout = seconds("FFMPEG_TIMEOUT", engine.Timeout)
	engine.IdleTimeout = seconds("FFMPEG_IDLE_TIMEOUT", engine.IdleTimeout)
	tries := env.Int("FFMPEG_QUEUE_TRIES", 1)
	if tries < 1 {
		tries = 1
	}
	backoff := []time.Duration{0}
	if text, ok := env.Lookup("FFMPEG_QUEUE_BACKOFF"); ok {
		var delays []time.Duration
		for part := range strings.SplitSeq(text, ",") {
			n, err := strconv.ParseUint(strings.TrimSpace(part), 10, 32)
			if err != nil {
				delays = nil
				break
			}
			delays = append(delays, time.Duration(n)*time.Second)
		}
		if delays != nil {
			backoff = delays
		}
	}
	return LaravelConfig{
		Engine:          engine,
		EnableEvents:    env.Bool("FFMPEG_ENABLE_EVENTS", true),
		ResultsDisk:     env.String("FFMPEG_RESULTS_DISK", "local"),
		QueueConnection: env.String("FFMPEG_QUEUE_CONNECTION", ""),
		Queue:           env.String("FFMPEG_QUEUE", ""),
		QueueTries:      tries,
		QueueBackoff:    backoff,
		QueueTimeout:    seconds("FFMPEG_QUEUE_TIMEOUT", 0),
	}
}

// workerTimeout is the queue timeout of export jobs.
func (c LaravelConfig) workerTimeout() time.Duration {
	if c.QueueTimeout > 0 {
		return c.QueueTimeout
	}
	if c.Engine.Timeout > 0 {
		return c.Engine.Timeout + 30*time.Second
	}
	return 1<<63 - 1
}

func (c LaravelConfig) jobOptions() queue.Options {
	return queue.Options{Tries: c.QueueTries, Backoff: append([]time.Duration(nil), c.QueueBackoff...), Timeout: c.workerTimeout()}
}

// Package installs FFmpeg in a Laravel application. Create it with [New].
type Package struct {
	configure []func(*LaravelConfig)
}

// New returns the package, which applications list in the Packages of laravel.Options:
//
//	Packages: []laravel.Package{ffmpeg.New()},
//
// The configure functions run after the settings are read from the environment.
func New(configure ...func(*LaravelConfig)) *Package {
	return &Package{configure: configure}
}

// Register reads [LaravelConfig], installs the [MediaService], the queued jobs and the
// ffmpeg:doctor command.
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := LaravelConfigFromEnv(app.Env())
	for _, configure := range p.configure {
		configure(&cfg)
	}
	app.Services(&MediaService{engine: NewEngineWith(cfg.Engine), config: cfg})
	app.Jobs(ExportJob{}, CompositionJob{}, ParallelHLSJob{}, EncodeHLSGroup{}, FinalizeParallelHLS{}, parallelBatchFinished{})
	app.Commands(&doctorCommand{})
	return nil
}

// MediaService stages named-disk inputs, renders them and publishes the results to named
// disks. [Package] registers it, and [From] returns it.
type MediaService struct {
	engine *Engine
	config LaravelConfig
}

// From returns the MediaService installed on ctx's application. It panics when the
// application doesn't install the [Package].
func From(ctx context.Context) *MediaService {
	return laravel.ServicesOf[*MediaService](ctx)
}

// Engine returns the engine built from [LaravelConfig.Engine].
func (s *MediaService) Engine() *Engine { return s.engine }

// Config returns the package's settings.
func (s *MediaService) Config() LaravelConfig { return s.config }

// Doctor inspects both binaries and checks the temporary directory, as the ffmpeg:doctor
// command does.
func (s *MediaService) Doctor(ctx context.Context) (*Capabilities, error) {
	return s.scoped(ctx).Doctor()
}

// scoped returns the engine stopped by ctx's cancellation.
func (s *MediaService) scoped(ctx context.Context) *Engine {
	return s.engine.CancelWhen(func() bool { return ctx.Err() != nil })
}

// DiskPath is a Laravel disk name and a key relative to that disk.
type DiskPath struct {
	// Disk names a disk in the application's filesystems configuration.
	Disk string `json:"disk"`
	// Path is the object key relative to the disk root, such as lessons/encoded.mp4.
	Path string `json:"path"`
}

// NewDiskPath creates a location and checks it with [DiskPath.Validate].
func NewDiskPath(disk, path string) (DiskPath, error) {
	location := DiskPath{Disk: disk, Path: path}
	return location, location.Validate()
}

// onDefault returns the location on the application's default disk.
func onDefault(ctx context.Context, path string) (DiskPath, error) {
	return NewDiskPath(config.From(ctx).Filesystems.Default, path)
}

// Validate checks that the disk name is not blank and that the path is a disk-relative key. A
// key may not contain a URL scheme, a backslash, a control character, or an empty, ., .. or
// .laravel-storage-* segment.
func (p DiskPath) Validate() error {
	if strings.TrimSpace(p.Disk) == "" || strings.ContainsFunc(p.Disk, unicode.IsControl) {
		return Invalid("A named storage disk is required")
	}
	return validateKey(p.Path)
}

// UnmarshalJSON decodes a location and rejects unknown fields.
func (p *DiskPath) UnmarshalJSON(data []byte) error {
	type plain DiskPath
	return json.Unmarshal(data, (*plain)(p), json.RejectUnknownMembers(true))
}

// Storage returns the location's disk after validating the location.
func (p DiskPath) Storage() (*storage.Disk, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return storage.Use(p.Disk), nil
}

// Size returns the object's size in bytes.
func (p DiskPath) Size(ctx context.Context) (int64, error) {
	disk, err := p.Storage()
	if err != nil {
		return 0, err
	}
	return disk.Size(ctx, p.Path)
}

// ReadStream opens the object for a streaming read.
func (p DiskPath) ReadStream(ctx context.Context) (*storage.File, error) {
	disk, err := p.Storage()
	if err != nil {
		return nil, err
	}
	return disk.ReadStream(ctx, p.Path)
}

// URL returns the URL the disk reports for the object.
func (p DiskPath) URL(ctx context.Context) (string, error) {
	disk, err := p.Storage()
	if err != nil {
		return "", err
	}
	return disk.URL(ctx, p.Path)
}

// TemporaryURL returns the disk's temporary URL for the object, valid for lifetime.
func (p DiskPath) TemporaryURL(ctx context.Context, lifetime time.Duration) (string, error) {
	disk, err := p.Storage()
	if err != nil {
		return "", err
	}
	return disk.TemporaryURL(ctx, p.Path, lifetime)
}

// Delete deletes the object from its disk.
func (p DiskPath) Delete(ctx context.Context) error {
	disk, err := p.Storage()
	if err != nil {
		return err
	}
	return disk.Delete(ctx, p.Path)
}

// extension returns the key's ASCII alphanumeric extension, or "".
func (p DiskPath) extension() string {
	base := p.Path[strings.LastIndexByte(p.Path, '/')+1:]
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 {
		return ""
	}
	ext := base[dot+1:]
	for _, c := range []byte(ext) {
		if !isASCIIAlnum(c) {
			return ""
		}
	}
	return ext
}

func isASCIIAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func validateKey(path string) error {
	scheme := false
	if prefix, _, ok := strings.Cut(path, ":"); ok && prefix != "" {
		first := prefix[0]
		scheme = first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z'
		for _, c := range []byte(prefix) {
			if !isASCIIAlnum(c) && c != '+' && c != '.' && c != '-' {
				scheme = false
			}
		}
	}
	bad := scheme || strings.Contains(path, `\`) || strings.ContainsFunc(path, unicode.IsControl)
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".laravel-storage-") {
			bad = true
		}
	}
	if bad {
		return Invalid("Expected a disk-relative object key")
	}
	return nil
}

// StagedMedia keeps a downloaded input alive and exposes its [Media] for probing and
// processing.
type StagedMedia struct {
	// Media is the input opened from its local copy. It keeps the copy alive.
	*Media
	path string
}

// Path returns the path of the downloaded copy in the private workspace. The copy lives until
// Close, or until the staged media becomes unreachable, so keep it while the path is in use.
func (m *StagedMedia) Path() string { return m.path }

// Close removes the downloaded copy. The media and copies of it can't be used afterwards.
func (m *StagedMedia) Close() error { return m.workspace.Close() }

// Open downloads a standalone input through Laravel's storage and opens it. The returned
// media keeps its downloaded copy alive.
func (s *MediaService) Open(ctx context.Context, input DiskPath) (*StagedMedia, error) {
	source, err := input.Storage()
	if err != nil {
		return nil, err
	}
	if err := standalonePath(input.Path); err != nil {
		return nil, err
	}
	engine := s.scoped(ctx)
	work, err := NewWorkspace(engine)
	if err != nil {
		return nil, err
	}
	key := "input"
	if ext := input.extension(); ext != "" {
		key += "." + ext
	}
	local, err := localDisk(ctx, work.Path())
	if err == nil {
		err = source.CopyToDisk(ctx, input.Path, local, key)
	}
	path := work.Path() + "/" + key
	if err == nil {
		err = rejectManifestContent(path)
	}
	if err != nil {
		work.Close()
		return nil, err
	}
	media := prepared(engine, work, path, input.Path, nil)
	media.origin = &origin{hashOf("disk", input.Disk, input.Path), input.Path}
	return &StagedMedia{Media: media, path: path}, nil
}

func localDisk(ctx context.Context, root string) (*storage.Disk, error) {
	return storage.Build(ctx, config.LocalDisk{Root: root})
}

// DiskExportResult is the receipt for the files an export published to named disks.
type DiskExportResult struct {
	// Artifacts holds per-file metadata. Receipts written without it decode with an empty
	// inventory.
	Artifacts ArtifactInventory[DiskPath] `json:"artifacts,omitempty"`
	// Output is the entry file, such as the encoded file or master playlist. For a
	// composition, the first output.
	Output DiskPath `json:"output"`
	// Bytes is the total size of the published files.
	Bytes uint64 `json:"bytes"`
	// Files lists every published location in upload order. Single-entry exports upload the
	// entry last.
	Files []DiskPath `json:"files"`
	// Playback is the protected playback descriptor of an export made with an HLS plan.
	Playback *DiskInventory `json:"playback,omitempty"`
}

// Delete deletes only this recorded inventory, starting with the entry. Call it before reusing
// its keys.
func (r *DiskExportResult) Delete(ctx context.Context) error {
	if !r.Artifacts.IsEmpty() {
		for i := len(r.Artifacts) - 1; i >= 0; i-- {
			if file := r.Artifacts[i]; file.Owned {
				if err := file.Path.Delete(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// Older receipts only recorded the paths this export created.
	for i := len(r.Files) - 1; i >= 0; i-- {
		if err := r.Files[i].Delete(ctx); err != nil {
			return err
		}
	}
	return nil
}

// DiskPublicationError reports a disk write that failed after zero or more inventory entries
// were already stored.
type DiskPublicationError struct {
	// Destination is the location whose write failed.
	Destination DiskPath
	// Published lists the locations written before the failure. They stay on their disks
	// until the application deletes them.
	Published []DiskPath
	// Err is the storage error.
	Err error
}

// Error describes the failed write.
func (e *DiskPublicationError) Error() string {
	return "Could not publish " + e.Destination.Disk + ":" + e.Destination.Path + ": " + e.Err.Error()
}

// Unwrap returns the storage error.
func (e *DiskPublicationError) Unwrap() error { return e.Err }

// PublishedFrom returns the published locations when err wraps a [DiskPublicationError], or
// nil for any other error.
func PublishedFrom(err error) []DiskPath {
	if publication, ok := errors.AsType[*DiskPublicationError](err); ok {
		return publication.Published
	}
	return nil
}

// QueuedAttempt identifies one worker attempt of a queued export.
type QueuedAttempt struct {
	// JobID is the ID of the queued job, which also names its receipt.
	JobID queue.JobID
	// Number is the attempt number, starting at 1.
	Number int
}

// ExportState is the stage an [ExportEvent] reports.
type ExportState string

const (
	// ExportStarting means the export is about to stage its input.
	ExportStarting ExportState = "starting"
	// ExportProgress means the encoder reported progress. Updates may be combined, and the
	// percentage may be unknown.
	ExportProgress ExportState = "progress"
	// ExportCompleted means every file was published.
	ExportCompleted ExportState = "completed"
	// ExportFailed means the export failed.
	ExportFailed ExportState = "failed"
	// ExportCancelled means the export stopped with [ErrCancelled].
	ExportCancelled ExportState = "cancelled"
)

// ExportEvent is dispatched to Laravel listeners for direct exports and for each worker
// attempt.
type ExportEvent struct {
	// Plan is the plan being run.
	Plan *ExportPlan
	// Attempt is the worker attempt of a queued export, or nil for [MediaService.Export].
	Attempt *QueuedAttempt
	// State is the stage the export reached.
	State ExportState
	// Progress holds the encoder's progress for [ExportProgress].
	Progress *Progress
	// Result holds the receipt for [ExportCompleted].
	Result *DiskExportResult
	// Err holds the error for [ExportFailed].
	Err error
	// Published lists the locations written before an [ExportFailed] failure. They remain on
	// their disks.
	Published []DiskPath
}

// JobResult is a durable receipt on the results disk. A manually retried failure can become a
// success. Exactly one of Completed and Failed is set.
type JobResult struct {
	// Completed is set when the job published every file.
	Completed *CompletedJob `json:"Completed,omitempty"`
	// Failed is set when Laravel marked the job as failed.
	Failed *FailedJob `json:"Failed,omitempty"`
}

// CompletedJob is the receipt of a job that published every file.
type CompletedJob struct {
	// Attempt is the number of the attempt that completed, starting at 1.
	Attempt int `json:"attempt"`
	// Result is the receipt for the published files.
	Result DiskExportResult `json:"result"`
}

// FailedJob is the receipt of a job that Laravel marked as failed.
type FailedJob struct {
	// Attempt is the number of the attempt that failed last.
	Attempt int `json:"attempt"`
	// Output is the planned entry destination. For a composition, its first output.
	Output DiskPath `json:"output"`
	// Published lists the locations written before the failure.
	Published []DiskPath `json:"published"`
}

func receiptPath(id queue.JobID) string { return "ffmpeg/jobs/" + string(id) + ".json" }

// Result reads the receipt of a queued export or composition from ffmpeg/jobs/{id}.json on the
// results disk. It returns nil until the job completes or fails.
func (s *MediaService) Result(ctx context.Context, id queue.JobID) (*JobResult, error) {
	result, err := storage.Use(s.config.ResultsDisk).JSON[JobResult](ctx, receiptPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (s *MediaService) completed(ctx context.Context, id queue.JobID) (bool, error) {
	result, err := s.Result(ctx, id)
	return result != nil && result.Completed != nil, err
}

func (s *MediaService) record(ctx context.Context, id queue.JobID, result JobResult) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return storage.Use(s.config.ResultsDisk).Put(ctx, receiptPath(id), data)
}

func (s *MediaService) emit(ctx context.Context, ev ExportEvent) {
	if !s.config.EnableEvents {
		return
	}
	// An observer failure must not repeat a completed disk write.
	if err := event.Dispatch(ctx, ev); err != nil {
		laravel.Report(ctx, err)
	}
}

// withExportLock keeps the worker's lease alive during long encodes and stops publication when
// it loses ownership. Workers on different machines need a shared cache store and a shared
// results disk.
func withExportLock(ctx context.Context, key string, wait time.Duration, work func(ctx context.Context) error) error {
	lock := cache.Lock("laravel-ffmpeg:"+key, 2*time.Minute)
	return lock.BlockRun(ctx, wait, func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var lost atomic.Bool
		done := make(chan struct{})
		defer close(done)
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					if owned, err := lock.Refresh(ctx); err != nil || !owned {
						lost.Store(true)
						cancel()
						return
					}
				}
			}
		}()
		err := work(ctx)
		if lost.Load() {
			return Invalid("Lost export publication lock")
		}
		return err
	})
}
