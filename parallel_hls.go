package ffmpeg

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	json "encoding/json/v2"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/event"
	"go.laravel.com/queue"
	"go.laravel.com/storage"
	"go.laravel.com/str"
)

// The JSON forms of variants and renditions use the Laravel Rust crate's field names.

type hlsPathsJSON struct {
	Playlist *string `json:"playlist"`
	Segments *string `json:"segments"`
	Init     *string `json:"init"`
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (p HLSPaths) toJSON() hlsPathsJSON {
	return hlsPathsJSON{optional(p.Playlist), optional(p.Segments), optional(p.Init)}
}

func (p hlsPathsJSON) paths() HLSPaths {
	return HLSPaths{Playlist: deref(p.Playlist), Segments: deref(p.Segments), Init: deref(p.Init)}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type variantJSON struct {
	VideoSettings Track        `json:"video_settings"`
	AudioSettings Track        `json:"audio_settings"`
	Paths         hlsPathsJSON `json:"paths"`
	Name          string       `json:"name"`
	VideoCodec    *string      `json:"video_codec"`
	VideoBitrate  int          `json:"video_bitrate"`
	AudioCodec    *string      `json:"audio_codec"`
	AudioBitrate  int          `json:"audio_bitrate"`
	Width         *int         `json:"width"`
	Height        *int         `json:"height"`
	VideoMap      string       `json:"video_map"`
	AudioMap      string       `json:"audio_map"`
	AudioGroup    *string      `json:"audio_group"`
	SubtitleGroup *string      `json:"subtitle_group"`
	VideoFilters  []string     `json:"video_filters"`
	AudioFilters  []string     `json:"audio_filters"`
}

// MarshalJSON encodes the variant for a queued export. It fails for a variant with an invalid
// setting.
func (v *HLSVariant) MarshalJSON() ([]byte, error) {
	if v.invalid != "" {
		return nil, Invalid(v.invalid)
	}
	return json.Marshal(variantJSON{v.videoSettings, v.audioSettings, v.paths.toJSON(), v.name, v.videoCodec, v.videoBitrate,
		v.audioCodec, v.audioBitrate, v.width, v.height, v.videoMap, v.audioMap, v.audioGroup, v.subtitleGroup,
		nonNil(v.videoFilters), nonNil(v.audioFilters)})
}

// UnmarshalJSON decodes a variant of a queued export.
func (v *HLSVariant) UnmarshalJSON(data []byte) error {
	var d variantJSON
	if err := json.Unmarshal(data, &d, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	*v = HLSVariant{videoSettings: d.VideoSettings, audioSettings: d.AudioSettings, paths: d.Paths.paths(), name: d.Name,
		videoCodec: d.VideoCodec, videoBitrate: d.VideoBitrate, audioCodec: d.AudioCodec, audioBitrate: d.AudioBitrate,
		width: d.Width, height: d.Height, videoMap: d.VideoMap, audioMap: d.AudioMap, audioGroup: d.AudioGroup,
		subtitleGroup: d.SubtitleGroup, videoFilters: d.VideoFilters, audioFilters: d.AudioFilters}
	return nil
}

type renditionJSON struct {
	Paths        hlsPathsJSON `json:"paths"`
	Track        string       `json:"track"`
	Group        string       `json:"group"`
	Name         string       `json:"name"`
	Map          string       `json:"map"`
	Language     *string      `json:"language"`
	Default      bool         `json:"default"`
	Autoselect   bool         `json:"autoselect"`
	Forced       bool         `json:"forced"`
	Channels     *string      `json:"channels"`
	AudioBitrate int          `json:"audio_bitrate"`
}

// MarshalJSON encodes the rendition for a queued export.
func (r *Rendition) MarshalJSON() ([]byte, error) {
	track := "Audio"
	if r.subtitles {
		track = "Subtitles"
	}
	return json.Marshal(renditionJSON{r.paths.toJSON(), track, r.group, r.name, r.spec, optional(r.language),
		r.isDefault, r.autoselect, r.forced, r.channels, r.bitrate})
}

// UnmarshalJSON decodes a rendition of a queued export.
func (r *Rendition) UnmarshalJSON(data []byte) error {
	var d renditionJSON
	if err := json.Unmarshal(data, &d, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if d.Track != "Audio" && d.Track != "Subtitles" {
		return Invalidf("Unknown rendition track %q", d.Track)
	}
	*r = Rendition{paths: d.Paths.paths(), subtitles: d.Track == "Subtitles", group: d.Group, name: d.Name, spec: d.Map,
		language: deref(d.Language), isDefault: d.Default, autoselect: d.Autoselect, forced: d.Forced, channels: d.Channels, bitrate: d.AudioBitrate}
	return nil
}

type hlsEncoding struct {
	Inputs     []DiskPath `json:"inputs"`
	Seconds    float64    `json:"seconds"`
	Fragmented bool       `json:"fragmented"`
	TwoPass    bool       `json:"two_pass"`
	// Encryption is nil without encryption, 0 for a fresh key per group, and positive to
	// rotate keys.
	Encryption *int        `json:"encryption"`
	Clip       *[2]float64 `json:"clip"`
}

type hlsGroup struct {
	Variants   []*HLSVariant `json:"variants"`
	Renditions []*Rendition  `json:"renditions"`
}

// ParallelHLS queues an adaptive VOD presentation on Laravel workers, encoding groups of
// variants in a batch and merging them into one master. Enable the database queue driver and
// migrate the batch tables. Workers share the input, output and results disks, a lock-capable
// cache store, and the application key that encrypts the job payloads.
//
// Encrypted presentations store their keys on a separate private disk, which defaults to the
// results disk. The media playlists refer to logical key IDs. Serve them with signed playback
// from the completion receipt's descriptor.
type ParallelHLS struct {
	encoding   hlsEncoding
	output     DiskPath
	tracks     hlsGroup
	keyDisk    string
	connection string
	queue      string
}

// NewParallelHLS starts an export of input with segments of segmentSeconds, from 0.1 to
// 3600. output names the .m3u8 master; the finalizer publishes a versioned copy beside it.
func NewParallelHLS(input, output DiskPath, segmentSeconds float64) *ParallelHLS {
	return &ParallelHLS{encoding: hlsEncoding{Inputs: []DiskPath{input}, Seconds: segmentSeconds}, output: output}
}

// Variant adds a variant. Variants that share an audio or subtitle group are encoded in the
// same job.
func (p *ParallelHLS) Variant(variant *HLSVariant) *ParallelHLS {
	p.tracks.Variants = append(p.tracks.Variants, variant)
	return p
}

// Rendition adds an alternate audio or subtitle rendition. A variant must reference its group.
func (p *ParallelHLS) Rendition(rendition *Rendition) *ParallelHLS {
	p.tracks.Renditions = append(p.tracks.Renditions, rendition)
	return p
}

// AddInput adds another input after the primary one. Every job stages all inputs.
func (p *ParallelHLS) AddInput(input DiskPath) *ParallelHLS {
	p.encoding.Inputs = append(p.encoding.Inputs, input)
	return p
}

// FMP4 uses fragmented MP4 segments. It can't be combined with encryption.
func (p *ParallelHLS) FMP4() *ParallelHLS { p.encoding.Fragmented = true; return p }

// TwoPass encodes each group's variants in two passes.
func (p *ParallelHLS) TwoPass() *ParallelHLS { p.encoding.TwoPass = true; return p }

// Clip exports duration seconds starting at start seconds. Both must be finite, start
// nonnegative and duration positive.
func (p *ParallelHLS) Clip(start, duration float64) *ParallelHLS {
	p.encoding.Clip = &[2]float64{start, duration}
	return p
}

// Encrypt encrypts segments with AES-128. Each job generates a random key and stores it on the
// key disk.
func (p *ParallelHLS) Encrypt() *ParallelHLS { p.encoding.Encryption = new(0); return p }

// KeyDisk stores the AES keys on a dedicated private disk. Defaults to the results disk.
func (p *ParallelHLS) KeyDisk(disk string) *ParallelHLS { p.keyDisk = disk; return p }

// RotateKeys encrypts segments with AES-128 and switches to a new random key every segments
// segments, which must be positive.
func (p *ParallelHLS) RotateKeys(segments int) *ParallelHLS {
	p.encoding.Encryption = &segments
	return p
}

// OnConnection selects the queue connection. Defaults to [LaravelConfig.QueueConnection].
func (p *ParallelHLS) OnConnection(connection string) *ParallelHLS {
	p.connection = connection
	return p
}

// OnQueue selects the queue. Defaults to [LaravelConfig.Queue].
func (p *ParallelHLS) OnQueue(name string) *ParallelHLS { p.queue = name; return p }

// Pending validates the export and groups the variants into jobs without dispatching them. It
// fails for a destination other than .m3u8, an invalid segment duration or clip, fMP4 with
// encryption, duplicate variants, unmatched rendition groups, or a key disk that could expose
// its keys.
func (p *ParallelHLS) Pending(ctx context.Context) (*PendingParallelHLS, error) {
	for _, location := range append(slices.Clone(p.encoding.Inputs), p.output) {
		if err := location.Validate(); err != nil {
			return nil, err
		}
	}
	e := p.encoding
	if filepath.Ext(p.output.Path) != ".m3u8" || e.Seconds < 0.1 || e.Seconds > 3600 || (e.Fragmented && e.Encryption != nil) ||
		(e.Encryption != nil && *e.Encryption < 0) ||
		(e.Clip != nil && (!finite(e.Clip[0]) || e.Clip[0] < 0 || !finite(e.Clip[1]) || e.Clip[1] <= 0)) {
		return nil, Invalid("Invalid parallel HLS destination, segment duration, clip or encryption")
	}
	groups, err := partition(p.tracks)
	if err != nil {
		return nil, err
	}
	cfg := From(ctx).config
	keyDisk := ""
	if e.Encryption != nil {
		keyDisk = cmp.Or(p.keyDisk, cfg.ResultsDisk)
		if err := validateKeyDisk(ctx, keyDisk, p.output.Disk); err != nil {
			return nil, err
		}
	}
	export := ParallelExport{ID: str.UUID7(), Output: p.output, ResultsDisk: cfg.ResultsDisk, KeyDisk: optional(keyDisk), Groups: len(groups)}
	return &PendingParallelHLS{plan: parallelPlan{Export: export, Groups: groups, Encoding: e},
		connection: cmp.Or(p.connection, cfg.QueueConnection), queue: cmp.Or(p.queue, cfg.Queue)}, nil
}

// Dispatch validates the export with [ParallelHLS.Pending] and dispatches its chain.
func (p *ParallelHLS) Dispatch(ctx context.Context) (*DispatchedParallelHLS, error) {
	pending, err := p.Pending(ctx)
	if err != nil {
		return nil, err
	}
	return pending.Dispatch(ctx)
}

// validateKeyDisk checks that HLS keys can't be read through public media storage. A
// read-through disk can expose its fallback, so the backing stores are checked as well as
// their names.
func validateKeyDisk(ctx context.Context, keys, media string) error {
	cfg := config.From(ctx)
	stores := func(name string) ([]config.Disk, error) {
		pending := []string{name}
		visited := map[string]bool{}
		var out []config.Disk
		for len(pending) > 0 {
			name := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if visited[name] {
				continue
			}
			visited[name] = true
			disk, ok := cfg.Filesystems.Disks[name]
			if !ok {
				return nil, Invalidf("Unknown HLS disk %s", name)
			}
			if through, ok := disk.(config.ReadThroughDisk); ok {
				pending = append(pending, through.Primary, through.Fallback)
				continue
			}
			out = append(out, disk)
		}
		return out, nil
	}
	public := func(d config.Disk) bool {
		switch d := d.(type) {
		case config.LocalDisk:
			return d.Public
		case config.S3Disk:
			return d.URL != ""
		case config.CloudDisk:
			return d.URL != ""
		}
		return false
	}
	bucket := func(d config.Disk) string {
		switch d := d.(type) {
		case config.S3Disk:
			return d.Bucket
		case config.CloudDisk:
			return d.Bucket
		}
		return ""
	}
	// A configured disk root may be created lazily on the first write.
	local := func(path string) string {
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.App.BasePath, path)
		}
		path = filepath.Clean(path)
		for ancestor := path; ; ancestor = filepath.Dir(ancestor) {
			if real, err := filepath.EvalSymlinks(ancestor); err == nil {
				rest, _ := filepath.Rel(ancestor, path)
				return filepath.Join(real, rest)
			}
			if ancestor == filepath.Dir(ancestor) {
				return path
			}
		}
	}
	within := func(path, root string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}
	exposed, err := stores(media)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(mapsKeys(cfg.Filesystems.Disks)) {
		if d := cfg.Filesystems.Disks[name]; public(d) {
			exposed = append(exposed, d)
		}
	}
	invalid := Invalid("HLS keys require a separate private disk outside public media storage")
	stage := local(From(ctx).config.Engine.TemporaryFilesRoot)
	publicRoot := local(filepath.Join(cfg.App.BasePath, "public"))
	if within(stage, publicRoot) {
		return Invalid("HLS encoding needs private temporary storage")
	}
	for _, store := range exposed {
		if d, ok := store.(config.LocalDisk); ok && within(stage, local(d.Root)) {
			return Invalid("HLS encoding needs temporary storage outside the media disk")
		}
	}
	keyStores, err := stores(keys)
	if err != nil {
		return err
	}
	if len(keyStores) == 0 {
		return invalid
	}
	for _, key := range keyStores {
		if public(key) {
			return invalid
		}
		for _, other := range exposed {
			k, kLocal := key.(config.LocalDisk)
			m, mLocal := other.(config.LocalDisk)
			overlaps := bucket(key) != "" && bucket(key) == bucket(other)
			if kLocal && mLocal {
				kr, mr := local(k.Root), local(m.Root)
				overlaps = within(kr, mr) || within(mr, kr)
			}
			if overlaps {
				return invalid
			}
		}
		if k, ok := key.(config.LocalDisk); ok && within(local(k.Root), publicRoot) {
			return invalid
		}
	}
	return nil
}

type groupRef struct {
	audio bool
	group string
}

func references(v *HLSVariant) []groupRef {
	var out []groupRef
	if v.audioGroup != nil {
		out = append(out, groupRef{true, *v.audioGroup})
	}
	if v.subtitleGroup != nil {
		out = append(out, groupRef{false, *v.subtitleGroup})
	}
	return out
}

// partition groups variants that share a rendition group, directly or through other variants.
func partition(tracks hlsGroup) ([]hlsGroup, error) {
	if len(tracks.Variants) == 0 {
		return nil, Invalid("HLS needs at least one variant")
	}
	names := map[string]bool{}
	components := make([]int, len(tracks.Variants))
	for i := range components {
		components[i] = i
	}
	members := map[groupRef]int{}
	renditions := map[groupRef]bool{}
	for _, r := range tracks.Renditions {
		renditions[groupRef{r.IsAudio(), r.group}] = true
	}
	for i, v := range tracks.Variants {
		if names[v.name] {
			return nil, Invalid("Duplicate HLS variant")
		}
		names[v.name] = true
		for _, ref := range references(v) {
			if !renditions[ref] {
				return nil, Invalid("Unknown HLS rendition group")
			}
			j, ok := members[ref]
			if !ok {
				members[ref] = i
				continue
			}
			from, to := max(components[i], components[j]), min(components[i], components[j])
			for k, id := range components {
				if id == from {
					components[k] = to
				}
			}
		}
	}
	groups := map[int]*hlsGroup{}
	group := func(component int) *hlsGroup {
		if groups[component] == nil {
			groups[component] = &hlsGroup{}
		}
		return groups[component]
	}
	for _, r := range tracks.Renditions {
		i, ok := members[groupRef{r.IsAudio(), r.group}]
		if !ok {
			return nil, Invalid("Unreferenced HLS rendition group")
		}
		g := group(components[i])
		g.Renditions = append(g.Renditions, r)
	}
	for i, v := range tracks.Variants {
		g := group(components[i])
		g.Variants = append(g.Variants, v)
	}
	var out []hlsGroup
	for _, component := range slices.Sorted(func(yield func(int) bool) {
		for k := range groups {
			if !yield(k) {
				return
			}
		}
	}) {
		g := groups[component]
		g.Renditions = nonNil(g.Renditions)
		out = append(out, *g)
	}
	return out, nil
}

// ParallelExport is the durable ticket of a parallel HLS export. Persist it before queuing a
// larger chain that contains the export.
type ParallelExport struct {
	// ID is the export's UUIDv7, which also versions the master playlist.
	ID string `json:"id"`
	// Output is the requested master destination.
	Output DiskPath `json:"output"`
	// ResultsDisk holds the receipt and the private control records.
	ResultsDisk string `json:"results_disk"`
	// KeyDisk holds the encryption keys, or nil without encryption.
	KeyDisk *string `json:"key_disk"`
	// Groups is the number of group jobs.
	Groups int `json:"groups"`
}

// UnmarshalJSON decodes a ticket and checks its master destination.
func (e *ParallelExport) UnmarshalJSON(data []byte) error {
	type plain ParallelExport
	if err := json.Unmarshal(data, (*plain)(e), json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if err := e.Output.Validate(); err != nil {
		return err
	}
	if filepath.Ext(e.Output.Path) != ".m3u8" {
		return Invalid("Expected a master playlist destination")
	}
	return nil
}

// Master returns the versioned master the finalizer publishes, <name>.<id>.m3u8 beside the
// requested destination.
func (e ParallelExport) Master() DiskPath {
	return DiskPath{Disk: e.Output.Disk, Path: strings.TrimSuffix(e.Output.Path, ".m3u8") + "." + e.ID + ".m3u8"}
}

func (e ParallelExport) prefix() string { return "laravel-ffmpeg/queued/" + e.ID }

func (e ParallelExport) key(relative string) string {
	if parent, _ := layoutEntryDirectory.split(e.Output.Path); parent != "" {
		return parent + "/" + relative
	}
	return relative
}

func (e ParallelExport) parts() string     { return e.prefix() + "/parts" }
func (e ParallelExport) part(i int) string { return fmt.Sprintf("%s/%d", e.parts(), i) }
func (e ParallelExport) inventory(i int) string {
	return fmt.Sprintf("%s/inventories/%d.json", e.prefix(), i)
}
func (e ParallelExport) keys() string               { return e.prefix() + "/keys" }
func (e ParallelExport) receipt() string            { return e.prefix() + "/result.json" }
func (e ParallelExport) cancelKey() string          { return e.prefix() + "/cancelled" }
func (e ParallelExport) batchKey() string           { return e.prefix() + "/batch.json" }
func (e ParallelExport) private() *storage.Disk     { return storage.Use(e.ResultsDisk) }
func (e ParallelExport) destination() *storage.Disk { return storage.Use(e.Output.Disk) }

func (e ParallelExport) location(index int, name string, kind ResourceKind) (DiskPath, error) {
	if _, err := NewDiskPath(e.Output.Disk, name); err != nil {
		return DiskPath{}, err
	}
	if kind == ResourceKey {
		if e.KeyDisk == nil {
			return DiskPath{}, Invalid("HLS key needs a private disk")
		}
		return NewDiskPath(*e.KeyDisk, fmt.Sprintf("%s/%d/%s", e.keys(), index, name))
	}
	return NewDiskPath(e.Output.Disk, e.key(e.part(index)+"/"+name))
}

// ParallelHLSResult is the terminal receipt of a parallel HLS export. Every listed path
// belongs to the export, including encryption keys. Exactly one field is set.
type ParallelHLSResult struct {
	// Completed is set when every group was encoded and the versioned master was published.
	Completed *ParallelHLSCompleted `json:"Completed,omitempty"`
	// Failed is set when a group job or the finalizer failed.
	Failed *ParallelHLSFiles `json:"Failed,omitempty"`
	// Cancelled is set when the export was cancelled.
	Cancelled *ParallelHLSFiles `json:"Cancelled,omitempty"`
}

// ParallelHLSCompleted is the receipt of a completed parallel HLS export.
type ParallelHLSCompleted struct {
	// Master is the published versioned master playlist.
	Master DiskPath `json:"master"`
	// Files lists every file the export owns, including the master and the keys.
	Files []DiskPath `json:"files"`
	// Playback is the descriptor to pass to [PlaybackInventoryFromDisk].
	Playback DiskInventory `json:"playback"`
}

// ParallelHLSFiles lists the parts, keys, private part inventories and any master written
// before a failure or cancellation. They remain until deleted.
type ParallelHLSFiles struct {
	// Files lists the written files.
	Files []DiskPath `json:"files"`
}

// Artifacts returns the HLS roles, sizes and variant membership of a completed export, or nil.
func (r *ParallelHLSResult) Artifacts() ArtifactInventory[DiskPath] {
	if r.Completed != nil {
		return r.Completed.Playback.Artifacts
	}
	return nil
}

// Files returns the files listed in the receipt.
func (r *ParallelHLSResult) Files() []DiskPath {
	switch {
	case r.Completed != nil:
		return r.Completed.Files
	case r.Failed != nil:
		return r.Failed.Files
	case r.Cancelled != nil:
		return r.Cancelled.Files
	}
	return nil
}

// DeleteFiles deletes every listed file in order and stops at the first storage error.
// Authorize the deletion against the application's record first.
func (r *ParallelHLSResult) DeleteFiles(ctx context.Context) error {
	for _, location := range r.Files() {
		if err := location.Delete(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ParallelHLSFinished is dispatched to Laravel listeners when a parallel HLS export completes,
// fails or is cancelled. [LaravelConfig.EnableEvents] turns it off.
type ParallelHLSFinished struct {
	// Export is the ticket of the finished export.
	Export ParallelExport
	// Result is the terminal receipt, also stored on the results disk.
	Result ParallelHLSResult
}

// Result reads the receipt from the results disk. It returns nil until the export completes,
// fails or is cancelled.
func (e ParallelExport) Result(ctx context.Context) (*ParallelHLSResult, error) {
	result, err := e.private().JSON[ParallelHLSResult](ctx, e.receipt())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (e ParallelExport) completed(ctx context.Context) (bool, error) {
	result, err := e.Result(ctx)
	return result != nil && result.Completed != nil, err
}

// ForgetResult removes the receipt and control records once artifact cleanup and queue
// retries are finished.
func (e ParallelExport) ForgetResult(ctx context.Context) error {
	if result, err := e.Result(ctx); result == nil || err != nil {
		return err
	}
	private := e.private()
	for _, key := range []string{e.cancelKey(), e.batchKey(), e.receipt()} {
		if err := private.Delete(ctx, key); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (e ParallelExport) record(ctx context.Context, result *ParallelHLSResult) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return e.private().Put(ctx, e.receipt(), data)
}

func (e ParallelExport) notify(ctx context.Context, result *ParallelHLSResult) {
	if !From(ctx).config.EnableEvents {
		return
	}
	if err := event.Dispatch(ctx, ParallelHLSFinished{Export: e, Result: *result}); err != nil {
		laravel.Report(ctx, err)
	}
}

func filesUnder(ctx context.Context, disk, prefix string) ([]DiskPath, error) {
	var out []DiskPath
	for path, err := range storage.Use(disk).AllFiles(ctx, prefix) {
		if err != nil {
			return nil, err
		}
		out = append(out, DiskPath{disk, path})
	}
	return out, nil
}

func (e ParallelExport) lock(ctx context.Context, name string, work func(ctx context.Context) error) error {
	return withExportLock(ctx, e.ID+":"+name, From(ctx).config.workerTimeout(), work)
}

func (e ParallelExport) fail(ctx context.Context, cancelled bool) error {
	var outcome *ParallelHLSResult
	err := e.lock(ctx, "final", func(ctx context.Context) error {
		if done, err := e.completed(ctx); done || err != nil {
			return err
		}
		files, err := filesUnder(ctx, e.Output.Disk, e.key(e.parts()))
		if err != nil {
			return err
		}
		inventories, err := filesUnder(ctx, e.ResultsDisk, e.prefix()+"/inventories")
		if err != nil {
			return err
		}
		files = append(files, inventories...)
		if e.KeyDisk != nil {
			keys, err := filesUnder(ctx, *e.KeyDisk, e.keys())
			if err != nil {
				return err
			}
			files = append(files, keys...)
		}
		master := e.Master()
		if exists, err := e.destination().Exists(ctx, master.Path); err != nil {
			return err
		} else if exists {
			files = append(files, master)
		}
		slices.SortFunc(files, func(a, b DiskPath) int { return cmp.Or(cmp.Compare(a.Disk, b.Disk), cmp.Compare(a.Path, b.Path)) })
		listed := &ParallelHLSFiles{Files: nonNil(files)}
		outcome = &ParallelHLSResult{Failed: listed}
		if cancelled {
			outcome = &ParallelHLSResult{Cancelled: listed}
		}
		return e.record(ctx, outcome)
	})
	if err == nil && outcome != nil {
		e.notify(ctx, outcome)
	}
	return err
}

// Cancel marks the export as cancelled, also before its batch starts, and cancels the batch
// that owns the export once a group job has recorded it. Running encodes stop when their
// workers next poll the marker.
func (e ParallelExport) Cancel(ctx context.Context) error {
	cancel := false
	err := e.lock(ctx, "final", func(ctx context.Context) error {
		if done, err := e.completed(ctx); done || err != nil {
			return err
		}
		cancel = true
		return e.private().Put(ctx, e.cancelKey(), []byte("1"))
	})
	if err != nil || !cancel {
		return err
	}
	owner, err := e.private().JSON[queue.BatchID](ctx, e.batchKey())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return queue.CancelBatch(ctx, owner)
}

// ownsBatch elects one batch per export. A redelivered coordinator can enqueue another batch,
// whose members cancel before encoding and never release the finalizer.
func (e ParallelExport) ownsBatch(ctx context.Context, id queue.BatchID) (bool, error) {
	owns := false
	err := e.lock(ctx, "batch", func(ctx context.Context) error {
		owner, err := e.private().JSON[queue.BatchID](ctx, e.batchKey())
		if errors.Is(err, fs.ErrNotExist) {
			data, err := json.Marshal(id)
			if err != nil {
				return err
			}
			owns = true
			return e.private().Put(ctx, e.batchKey(), data)
		}
		owns = err == nil && owner == id
		return err
	})
	return owns, err
}

func (e ParallelExport) cancelled(ctx context.Context, batch queue.BatchID) (bool, error) {
	if exists, err := e.private().Exists(ctx, e.cancelKey()); exists || err != nil {
		return exists, err
	}
	if batch == "" {
		return false, nil
	}
	found, err := requireBatch(ctx, batch)
	if err != nil {
		return false, err
	}
	return found.Cancelled(), nil
}

func requireBatch(ctx context.Context, id queue.BatchID) (*queue.Batch, error) {
	found, ok, err := queue.FindBatch(ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, Invalid("Missing parallel HLS batch record")
	}
	return found, nil
}

// PendingParallelHLS is a validated parallel HLS export, ready to dispatch or to place in a
// chain.
type PendingParallelHLS struct {
	plan       parallelPlan
	connection string
	queue      string
}

type parallelPlan struct {
	Export   ParallelExport `json:"export"`
	Groups   []hlsGroup     `json:"groups"`
	Encoding hlsEncoding    `json:"encoding"`
}

// Export returns the ticket to persist for reading the result or cancelling the export.
func (p *PendingParallelHLS) Export() ParallelExport { return p.plan.Export }

// Job returns a job for any position in a Laravel chain. Its batch uses the connection and
// queue of the containing chain.
func (p *PendingParallelHLS) Job(ctx context.Context) (ParallelHLSJob, error) {
	sealed, err := seal(ctx, p.plan)
	if err != nil {
		return ParallelHLSJob{}, err
	}
	return ParallelHLSJob{Plan: sealed, Options: From(ctx).config.jobOptions()}, nil
}

// Chain builds a chain on the selected connection and queue: a batch of group jobs followed by
// the finalizer, or one job when all variants form a single group.
func (p *PendingParallelHLS) Chain(ctx context.Context) (*queue.Chain, error) {
	routed := queue.OnConnection(p.connection).OnQueue(p.queue)
	if len(p.plan.Groups) == 1 {
		job, err := p.Job(ctx)
		if err != nil {
			return nil, err
		}
		return routed.Chain(job), nil
	}
	batch, finalizer, err := p.plan.batch(ctx, p.connection, p.queue)
	if err != nil {
		return nil, err
	}
	return routed.Chain(batch, finalizer), nil
}

// Dispatch dispatches the [PendingParallelHLS.Chain] and returns the ticket.
func (p *PendingParallelHLS) Dispatch(ctx context.Context) (*DispatchedParallelHLS, error) {
	chain, err := p.Chain(ctx)
	if err != nil {
		return nil, err
	}
	first, err := chain.Dispatch(ctx)
	if err != nil {
		return nil, err
	}
	return &DispatchedParallelHLS{Export: p.plan.Export, First: first}, nil
}

// DispatchedParallelHLS is a dispatched parallel HLS export.
type DispatchedParallelHLS struct {
	// Export is the ticket for reading the result or cancelling the export.
	Export ParallelExport
	// First is the ID of the job that started the chain, or empty when a batch started it.
	First queue.JobID
}

// Cancel cancels the export with [ParallelExport.Cancel].
func (d *DispatchedParallelHLS) Cancel(ctx context.Context) error { return d.Export.Cancel(ctx) }

func (p parallelPlan) batch(ctx context.Context, connection, name string) (*queue.PendingBatch, FinalizeParallelHLS, error) {
	options := From(ctx).config.jobOptions()
	var jobs []any
	for index, group := range p.Groups {
		sealed, err := seal(ctx, groupPlan{Export: p.Export, Encoding: p.Encoding, Group: group, Index: index})
		if err != nil {
			return nil, FinalizeParallelHLS{}, err
		}
		jobs = append(jobs, EncodeHLSGroup{Plan: sealed, Options: options})
	}
	export, err := seal(ctx, p.Export)
	if err != nil {
		return nil, FinalizeParallelHLS{}, err
	}
	batch := queue.NewBatch(jobs...).Name("FFmpeg " + p.Export.ID).Finally(parallelBatchFinished{Export: export})
	if connection != "" {
		batch = batch.OnConnection(connection)
	}
	if name != "" {
		batch = batch.OnQueue(name)
	}
	return batch, FinalizeParallelHLS{Export: export, Options: options}, nil
}

// bounded limits a multi-stage operation to the engine's timeout.
func bounded(ctx context.Context, work func(ctx context.Context) error) error {
	if limit := From(ctx).config.Engine.Timeout; limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, limit, &Error{Kind: ErrTimeout, Limit: "operation"})
		defer cancel()
		return deadlineError(ctx, work(ctx))
	}
	return work(ctx)
}

// ParallelHLSJob starts a parallel HLS export from a chain. With several groups, it places the
// group batch and the finalizer next in its chain. Otherwise it encodes and finalizes in place.
type ParallelHLSJob struct {
	// Plan holds the export encrypted with the application key.
	Plan string `json:"plan"`
	// Options holds the retry and timeout settings.
	Options queue.Options `json:"options"`
}

// JobName names the job in queue payloads.
func (ParallelHLSJob) JobName() string { return "laravel-ffmpeg.parallel-hls.v1" }

// JobOptions returns the retry and timeout settings.
func (j ParallelHLSJob) JobOptions() queue.Options { return j.Options }

// Handle encodes a single group in place, or prepends the batch and the finalizer to the chain.
func (j ParallelHLSJob) Handle(ctx context.Context) error {
	plan, err := unseal[parallelPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	attempt := queue.AttemptOf(ctx)
	if attempt.Batch() != "" {
		return Invalid("Compose parallel HLS in a chain outside other batches")
	}
	// A connected set needs only one queued job and no batch repository.
	if len(plan.Groups) == 1 {
		return bounded(ctx, func(ctx context.Context) error {
			part := groupPlan{Export: plan.Export, Encoding: plan.Encoding, Group: plan.Groups[0]}
			if err := part.encode(ctx, ""); err != nil {
				return err
			}
			return plan.Export.finalize(ctx)
		})
	}
	batch, finalizer, err := plan.batch(ctx, attempt.Connection(), attempt.Queue())
	if err != nil {
		return err
	}
	attempt.PrependToChain(batch, finalizer)
	return nil
}

// Failed records the failed or cancelled receipt.
func (j ParallelHLSJob) Failed(ctx context.Context, failure error) error {
	plan, err := unseal[parallelPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	return plan.Export.fail(ctx, isKind(failure, ErrCancelled))
}

// parallelBatchFinished records the failure of a batch that owns its export.
type parallelBatchFinished struct {
	// Export holds the ticket encrypted with the application key.
	Export string `json:"export"`
}

// JobName names the callback in batch records.
func (parallelBatchFinished) JobName() string { return "laravel-ffmpeg.hls-batch-finished.v1" }

// Finally records a failed or cancelled batch.
func (c parallelBatchFinished) Finally(ctx context.Context, batch *queue.Batch) error {
	export, err := unseal[ParallelExport](ctx, c.Export)
	if err != nil {
		return err
	}
	if !batch.Cancelled() && batch.FailedJobs == 0 {
		return nil
	}
	owns, err := export.ownsBatch(ctx, batch.ID)
	if err != nil || !owns {
		return err
	}
	return export.fail(ctx, batch.FailedJobs == 0)
}

// EncodeHLSGroup is a batch job that encodes one group of variants with their renditions and
// publishes its part.
type EncodeHLSGroup struct {
	// Plan holds the group encrypted with the application key.
	Plan string `json:"plan"`
	// Options holds the retry and timeout settings.
	Options queue.Options `json:"options"`
}

type groupPlan struct {
	Export   ParallelExport `json:"export"`
	Encoding hlsEncoding    `json:"encoding"`
	Group    hlsGroup       `json:"group"`
	Index    int            `json:"index"`
}

// JobName names the job in queue payloads.
func (EncodeHLSGroup) JobName() string { return "laravel-ffmpeg.hls-group.v1" }

// JobOptions returns the retry and timeout settings.
func (j EncodeHLSGroup) JobOptions() queue.Options { return j.Options }

// Handle encodes and publishes the group, unless another batch owns the export.
func (j EncodeHLSGroup) Handle(ctx context.Context) error {
	plan, err := unseal[groupPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	attempt := queue.AttemptOf(ctx)
	batch := attempt.Batch()
	if batch == "" {
		return Invalid("Parallel HLS group requires its batch")
	}
	if owns, err := plan.Export.ownsBatch(ctx, batch); err != nil {
		return err
	} else if !owns {
		attempt.CancelBatch()
		return nil
	}
	err = bounded(ctx, func(ctx context.Context) error { return plan.encode(ctx, batch) })
	if isKind(err, ErrCancelled) {
		attempt.CancelBatch()
		return nil
	}
	return err
}

// FinalizeParallelHLS is a chain job that merges the published parts into the versioned
// master, records the receipt and removes the private part inventories.
type FinalizeParallelHLS struct {
	// Export holds the ticket encrypted with the application key.
	Export string `json:"export"`
	// Options holds the retry and timeout settings.
	Options queue.Options `json:"options"`
}

// JobName names the job in queue payloads.
func (FinalizeParallelHLS) JobName() string { return "laravel-ffmpeg.hls-finalize.v1" }

// JobOptions returns the retry and timeout settings.
func (j FinalizeParallelHLS) JobOptions() queue.Options { return j.Options }

// Handle finalizes the export.
func (j FinalizeParallelHLS) Handle(ctx context.Context) error {
	export, err := unseal[ParallelExport](ctx, j.Export)
	if err != nil {
		return err
	}
	return bounded(ctx, export.finalize)
}

// Failed records the failed or cancelled receipt.
func (j FinalizeParallelHLS) Failed(ctx context.Context, failure error) error {
	export, err := unseal[ParallelExport](ctx, j.Export)
	if err != nil {
		return err
	}
	return export.fail(ctx, isKind(failure, ErrCancelled))
}

type partInventory struct {
	Batch  *queue.BatchID `json:"batch"`
	Master string         `json:"master"`
	// Files holds paths relative to the group's directory. Each media file stays on its
	// output disk.
	Files map[string]ResourceKind `json:"files"`
}

func batchRef(batch queue.BatchID) *queue.BatchID {
	if batch == "" {
		return nil
	}
	return &batch
}

func (g groupPlan) encode(ctx context.Context, batch queue.BatchID) error {
	export := g.Export
	return export.lock(ctx, fmt.Sprintf("part:%d", g.Index), func(ctx context.Context) error {
		if done, err := export.completed(ctx); done || err != nil {
			return err
		}
		if stop, err := export.cancelled(ctx, batch); err != nil {
			return err
		} else if stop {
			return &Error{Kind: ErrCancelled}
		}
		private := export.private()
		receipt := export.inventory(g.Index)
		if exists, err := private.Exists(ctx, receipt); err != nil {
			return err
		} else if exists {
			prior, err := private.JSON[partInventory](ctx, receipt)
			if err != nil {
				return err
			}
			if deref((*string)(prior.Batch)) != string(batch) {
				return Invalid("HLS part belongs to a different batch")
			}
			return nil
		}
		service := From(ctx)
		var staged []*StagedMedia
		for _, location := range g.Encoding.Inputs {
			media, err := service.Open(ctx, location)
			if err != nil {
				return err
			}
			defer media.workspace.Close()
			staged = append(staged, media)
		}
		// Poll the cancellation marker at most once a second while FFmpeg runs.
		var stopped atomic.Bool
		poll, stopPolling := context.WithCancel(ctx)
		defer stopPolling()
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-poll.Done():
					return
				case <-ticker.C:
					if stop, err := export.cancelled(poll, batch); stop || err != nil {
						stopped.Store(true)
						return
					}
				}
			}
		}()
		media := staged[0].Media.clone()
		media.Engine = media.Engine.CancelWhen(func() bool { return stopped.Load() || ctx.Err() != nil })
		work, err := NewWorkspace(media.Engine)
		if err != nil {
			return err
		}
		defer work.Close()
		root, err := filepath.EvalSymlinks(work.Path())
		if err != nil {
			return ioError(err)
		}
		hls := media.HLS(g.Encoding.Seconds)
		for _, input := range staged[1:] {
			hls.AddInput(input.Media)
		}
		for _, v := range g.Group.Variants {
			hls.Variant(v)
		}
		for _, r := range g.Group.Renditions {
			hls.Rendition(r)
		}
		if g.Encoding.Fragmented {
			hls.FMP4()
		}
		if g.Encoding.TwoPass {
			hls.TwoPass()
		}
		if c := g.Encoding.Clip; c != nil {
			hls.Clip(c[0], c[1])
		}
		if n := g.Encoding.Encryption; n != nil {
			if *n == 0 {
				hls.Encrypt(RandomKey())
			} else {
				hls.Encrypt(RotateKeysEvery(*n))
			}
		}
		masterPath := filepath.Join(root, "master.m3u8")
		if _, err := hls.Save(masterPath); err != nil {
			if stopped.Load() {
				return &Error{Kind: ErrCancelled}
			}
			return deadlineError(ctx, err)
		}
		presentation, err := OpenPresentation(masterPath)
		if err != nil {
			return err
		}
		inventory := partInventory{Batch: batchRef(batch), Files: map[string]ResourceKind{}}
		for _, r := range presentation.Files() {
			if r.ID != presentation.Entry() {
				inventory.Files[r.ID] = r.Kind
			}
		}
		master, err := os.ReadFile(masterPath)
		if err != nil {
			return ioError(err)
		}
		inventory.Master = string(master)
		local, err := localDisk(ctx, root)
		if err != nil {
			return err
		}
		if export.KeyDisk != nil {
			if err := validateKeyDisk(ctx, *export.KeyDisk, export.Output.Disk); err != nil {
				return err
			}
		}
		for _, name := range slices.Sorted(mapsKeys(inventory.Files)) {
			if stop, err := export.cancelled(ctx, batch); err != nil {
				return err
			} else if stop {
				return &Error{Kind: ErrCancelled}
			}
			location, err := export.location(g.Index, name, inventory.Files[name])
			if err != nil {
				return err
			}
			if err := local.CopyToDisk(ctx, name, storage.Use(location.Disk), location.Path); err != nil {
				return err
			}
		}
		// An input replaced between attempts can produce fewer segments on the next run.
		type area struct {
			disk, prefix string
			keys         bool
		}
		areas := []area{{export.Output.Disk, export.key(export.part(g.Index)), false}}
		if export.KeyDisk != nil {
			areas = append(areas, area{*export.KeyDisk, fmt.Sprintf("%s/%d", export.keys(), g.Index), true})
		}
		for _, a := range areas {
			published, err := filesUnder(ctx, a.disk, a.prefix)
			if err != nil {
				return err
			}
			for _, file := range published {
				kind, ok := inventory.Files[strings.TrimPrefix(file.Path, a.prefix+"/")]
				if !ok || (kind == ResourceKey) != a.keys {
					if err := file.Delete(ctx); err != nil {
						return err
					}
				}
			}
		}
		if stop, err := export.cancelled(ctx, batch); err != nil {
			return err
		} else if stop {
			return &Error{Kind: ErrCancelled}
		}
		data, err := json.Marshal(inventory, json.Deterministic(true))
		if err != nil {
			return err
		}
		return private.Put(ctx, receipt, data)
	})
}

func (e ParallelExport) succeeded(ctx context.Context, batch queue.BatchID) error {
	if exists, err := e.private().Exists(ctx, e.cancelKey()); err != nil {
		return err
	} else if exists {
		return &Error{Kind: ErrCancelled}
	}
	if batch == "" {
		if e.Groups != 1 {
			return Invalid("Parallel HLS requires a successful batch")
		}
		return nil
	}
	b, err := requireBatch(ctx, batch)
	if err != nil {
		return err
	}
	if b.Cancelled() {
		return &Error{Kind: ErrCancelled}
	}
	if !b.Finished() || b.FailedJobs > 0 || b.PendingJobs != 0 || b.TotalJobs != e.Groups || b.Name != "FFmpeg "+e.ID {
		return Invalid("Parallel HLS batch has not succeeded")
	}
	return nil
}

func (e ParallelExport) finalize(ctx context.Context) error {
	var result *ParallelHLSResult
	err := e.lock(ctx, "finalizer", func(ctx context.Context) error {
		prior, err := e.Result(ctx)
		if err != nil {
			return err
		}
		if prior != nil && prior.Completed != nil {
			result = prior
		} else {
			composed, playlist, batch, err := e.compose(ctx)
			if err != nil {
				return err
			}
			for i := range e.Groups {
				composed.Completed.Files = append(composed.Completed.Files, DiskPath{e.ResultsDisk, e.inventory(i)})
			}
			// Cancellation can interrupt composition until the short publication step.
			err = e.lock(ctx, "final", func(ctx context.Context) error {
				if err := e.succeeded(ctx, batch); err != nil {
					return err
				}
				if err := e.destination().Put(ctx, e.Master().Path, playlist); err != nil {
					return err
				}
				return e.record(ctx, composed)
			})
			if err != nil {
				return err
			}
			result = composed
		}
		removed := map[string]bool{}
		for i := range e.Groups {
			key := e.inventory(i)
			if err := e.private().Delete(ctx, key); err != nil && !errors.Is(err, fs.ErrNotExist) {
				laravel.Report(ctx, err)
				continue
			}
			removed[key] = true
		}
		before := len(result.Completed.Files)
		result.Completed.Files = slices.DeleteFunc(result.Completed.Files, func(p DiskPath) bool {
			return p.Disk == e.ResultsDisk && removed[p.Path]
		})
		if before != len(result.Completed.Files) {
			return e.record(ctx, result)
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.notify(ctx, result)
	return nil
}

func (e ParallelExport) compose(ctx context.Context) (*ParallelHLSResult, []byte, queue.BatchID, error) {
	var inventories []partInventory
	for i := range e.Groups {
		inventory, err := e.private().JSON[partInventory](ctx, e.inventory(i))
		if err != nil {
			return nil, nil, "", err
		}
		inventories = append(inventories, inventory)
	}
	if len(inventories) == 0 {
		return nil, nil, "", Invalid("Missing HLS groups")
	}
	batch := queue.BatchID(deref((*string)(inventories[0].Batch)))
	for _, inv := range inventories {
		if queue.BatchID(deref((*string)(inv.Batch))) != batch {
			return nil, nil, "", Invalid("Mismatched HLS batches")
		}
	}
	if err := e.succeeded(ctx, batch); err != nil {
		return nil, nil, "", err
	}
	work, err := NewWorkspace(From(ctx).scoped(ctx))
	if err != nil {
		return nil, nil, "", err
	}
	defer work.Close()
	root, err := filepath.EvalSymlinks(work.Path())
	if err != nil {
		return nil, nil, "", ioError(err)
	}
	local, err := localDisk(ctx, root)
	if err != nil {
		return nil, nil, "", err
	}
	locations := map[string]DiskPath{}
	var parts []NamedPresentation
	var masters []string
	// Merging reads only playlists and checks that their resources exist. Mirror the
	// playlists and the file sizes in the private workspace, so segments and keys never leave
	// the disks their workers wrote them to.
	for i, inventory := range inventories {
		directory := e.part(i)
		masterPath := directory + "/master.m3u8"
		if err := local.Put(ctx, masterPath, []byte(inventory.Master)); err != nil {
			return nil, nil, "", err
		}
		for _, name := range slices.Sorted(mapsKeys(inventory.Files)) {
			kind := inventory.Files[name]
			if _, err := NewDiskPath(e.Output.Disk, name); err != nil {
				return nil, nil, "", err
			}
			if !strings.HasPrefix(name, "media-") || !strings.Contains(name, "/") {
				return nil, nil, "", Invalid("Invalid HLS inventory resource")
			}
			relative := directory + "/" + name
			file, err := e.location(i, name, kind)
			if err != nil {
				return nil, nil, "", err
			}
			source := storage.Use(file.Disk)
			if kind == ResourceKey {
				locations[relative] = file
			}
			if kind == ResourcePlaylist {
				if err := source.CopyToDisk(ctx, file.Path, local, relative); err != nil {
					return nil, nil, "", err
				}
				continue
			}
			size, err := source.Size(ctx, file.Path)
			if err != nil {
				return nil, nil, "", err
			}
			placeholder := filepath.Join(root, filepath.FromSlash(relative))
			if err := os.MkdirAll(filepath.Dir(placeholder), 0o700); err != nil {
				return nil, nil, "", ioError(err)
			}
			if err := os.WriteFile(placeholder, nil, 0o600); err != nil {
				return nil, nil, "", ioError(err)
			}
			if err := os.Truncate(placeholder, size); err != nil {
				return nil, nil, "", ioError(err)
			}
		}
		presentation, err := OpenPresentation(filepath.Join(root, filepath.FromSlash(masterPath)))
		if err != nil {
			return nil, nil, "", err
		}
		parts = append(parts, NamedPresentation{Alias: fmt.Sprintf("part%d", i), Presentation: presentation})
		masters = append(masters, directory)
	}
	master := e.Master()
	target := filepath.Join(root, path.Base(master.Path))
	var presentation *Presentation
	if len(parts) == 1 {
		part := parts[0].Presentation
		text, err := part.Render(part.Entry(), func(r MediaResource) (string, error) {
			return relativeURL("master.m3u8", masters[0]+"/"+r.ID), nil
		})
		if err != nil {
			return nil, nil, "", err
		}
		if err := os.WriteFile(target, []byte(text), 0o600); err != nil {
			return nil, nil, "", ioError(err)
		}
		if presentation, err = OpenPresentation(target); err != nil {
			return nil, nil, "", err
		}
	} else if presentation, err = mergeHLSParts(target, parts...); err != nil {
		return nil, nil, "", err
	}
	resources, err := mapArtifacts(presentation, func(id string, _ ResourceKind) (string, uint64, bool, error) {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(id)))
		if err != nil {
			return "", 0, false, ioError(err)
		}
		return id, uint64(info.Size()), true, nil
	})
	if err != nil {
		return nil, nil, "", err
	}
	described, err := presentation.Inventory()
	if err != nil {
		return nil, nil, "", err
	}
	playlist, err := os.ReadFile(target)
	if err != nil {
		return nil, nil, "", ioError(err)
	}
	playback, err := NewDiskInventory(master, described)
	if err != nil {
		return nil, nil, "", err
	}
	playback.Locations = locations
	files := []DiskPath{}
	for _, file := range resources {
		location, ok := locations[file.Path]
		switch {
		case file.Role == RoleMasterPlaylist:
			location = master
		case !ok:
			location = DiskPath{master.Disk, e.key(file.Path)}
		}
		playback.Artifacts = append(playback.Artifacts, Artifact[DiskPath]{Path: location, Bytes: file.Bytes, Role: file.Role, Owned: file.Owned, Groups: file.Groups})
		files = append(files, location)
	}
	return &ParallelHLSResult{Completed: &ParallelHLSCompleted{Master: master, Files: files, Playback: *playback}}, playlist, batch, nil
}
