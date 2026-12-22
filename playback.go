package ffmpeg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	json "encoding/json/v2"

	"go.laravel.com/config"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/storage"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

const (
	playbackResource = "hlsResource"
	playbackEntry    = "index.m3u8"
	playbackPrivate  = "private, no-store"
)

// PlaybackSource is the application's policy and inventory lookup for signed HLS playback.
// [PlaybackRoutes] asks the resolver for a source on every request whose signature is valid.
type PlaybackSource interface {
	// Authorize grants access to this presentation or returns an error, such as
	// web.Errorf(403, "..."). It runs on every request before any file is read.
	Authorize(r *web.Request) error
	// Resolve loads the viewer's inventory, including any variant selection, from trusted
	// storage.
	Resolve(r *web.Request) (*PlaybackInventory, error)
}

// PlaybackModel serves the named-disk inventory stored on a route-bound model. Pass
// [ModelPlayback] to [PlaybackRoutes] for a model implementing it.
type PlaybackModel interface {
	// AuthorizePlayback checks the current viewer's policy on this record for every signed
	// request.
	AuthorizePlayback(r *web.Request) error
	// PlaybackInventory returns the private disk descriptor stored on this record, or nil
	// until publication completes.
	PlaybackInventory() *DiskInventory
}

type modelSource struct{ model PlaybackModel }

func (s modelSource) Authorize(r *web.Request) error { return s.model.AuthorizePlayback(r) }

func (s modelSource) Resolve(*web.Request) (*PlaybackInventory, error) {
	descriptor := s.model.PlaybackInventory()
	if descriptor == nil {
		return nil, web.Errorf(http.StatusNotFound, "Not Found")
	}
	return PlaybackInventoryFromDisk(*descriptor)
}

// ModelPlayback resolves the source from the route-bound model that bind loads, such as
// model.FromRoute[Lesson], which reads the {lesson} parameter. Pass parameter to read another
// route parameter. A missing record or unpublished inventory produces a 404, and the model's
// policy runs before any playlist, segment or key is read.
func ModelPlayback[M PlaybackModel](bind func(r model.Request, parameter ...string) (M, error), parameter ...string) func(*web.Request) (PlaybackSource, error) {
	return func(r *web.Request) (PlaybackSource, error) {
		found, err := bind(r, parameter...)
		if err != nil {
			return nil, err
		}
		return modelSource{found}, nil
	}
}

// StaticPlayback returns a resolver for one source, such as an application service.
func StaticPlayback(source PlaybackSource) func(*web.Request) (PlaybackSource, error) {
	return func(*web.Request) (PlaybackSource, error) { return source, nil }
}

// DiskInventory describes a presentation published to named disks. Persist it with the model
// that owns the presentation. Locations default to the master's disk, relative to its
// directory. Map logical IDs to other disk objects in Locations, such as a key on a separate
// private disk. Publish each revision under immutable keys, then replace the descriptor on the
// model. A completed parallel HLS export includes this descriptor in its result.
type DiskInventory struct {
	// Master is the location of the published master playlist.
	Master DiskPath `json:"master"`
	// Presentation holds the logical IDs and roles of the presentation's files.
	Presentation presentationInventory `json:"presentation"`
	// Locations maps logical HLS IDs stored elsewhere to their disk objects.
	Locations map[string]DiskPath `json:"locations"`
	// Artifacts holds the publication roles and ownership of the export that produced this
	// descriptor.
	Artifacts ArtifactInventory[DiskPath] `json:"artifacts,omitempty"`
}

// NewDiskInventory combines an export's master location with the JSON of
// [Presentation.Inventory].
func NewDiskInventory(master DiskPath, presentation string) (*DiskInventory, error) {
	var inv presentationInventory
	if err := json.Unmarshal([]byte(presentation), &inv, json.RejectUnknownMembers(true)); err != nil {
		return nil, &Error{Kind: ErrJSON, Err: err}
	}
	return &DiskInventory{Master: master, Presentation: inv, Locations: map[string]DiskPath{}}, nil
}

// DiskInventoryFromFiles builds a descriptor from a persisted table of logical HLS IDs, roles
// and disk objects. The playlist URIs resolve within these logical IDs across disks.
func DiskInventoryFromFiles(entry string, files map[string]DiskResource) (*DiskInventory, error) {
	main, ok := files[entry]
	if !ok || main.Kind != ResourcePlaylist {
		return nil, Invalid("Missing HLS entry playlist")
	}
	inv := &DiskInventory{Master: main.Location, Presentation: presentationInventory{Entry: entry, Files: map[string]ResourceKind{}}, Locations: map[string]DiskPath{}}
	for id, file := range files {
		inv.Presentation.Files[id] = file.Kind
		if id != entry {
			inv.Locations[id] = file.Location
		}
	}
	return inv, nil
}

// DiskResource is a file of a [DiskInventoryFromFiles] table.
type DiskResource struct {
	// Kind is the file's role.
	Kind ResourceKind
	// Location is the file's disk object.
	Location DiskPath
}

// UnmarshalJSON decodes a descriptor and rejects unknown fields.
func (d *DiskInventory) UnmarshalJSON(data []byte) error {
	type plain DiskInventory
	return json.Unmarshal(data, (*plain)(d), json.RejectUnknownMembers(true))
}

// PlaybackInventory is a presentation indexed by the opaque names in its public URLs. Reuse it
// across requests for the same immutable inventory.
type PlaybackInventory struct {
	local     *Presentation
	disk      *diskFiles
	resources map[string]MediaResource
}

type diskFiles struct {
	inventory presentationInventory
	locations map[string]DiskPath
}

// NewPlaybackInventory indexes a presentation in a local directory. Requests read its files
// from the local filesystem.
func NewPlaybackInventory(presentation *Presentation) *PlaybackInventory {
	inv := &PlaybackInventory{local: presentation, resources: map[string]MediaResource{}}
	for _, r := range presentation.Files() {
		inv.resources[resourceName(presentation.Entry(), r, nil)] = r
	}
	return inv
}

// PlaybackInventoryFromDisk restores a trusted named-disk inventory without reading storage.
func PlaybackInventoryFromDisk(descriptor DiskInventory) (*PlaybackInventory, error) {
	master, err := NewDiskPath(descriptor.Master.Disk, descriptor.Master.Path)
	if err != nil {
		return nil, err
	}
	presentation := descriptor.Presentation
	if presentation.Files[presentation.Entry] != ResourcePlaylist {
		return nil, Invalid("Missing HLS entry playlist")
	}
	prefix, _ := layoutEntryDirectory.split(master.Path)
	locations := map[string]DiskPath{}
	for id, location := range descriptor.Locations {
		locations[id] = location
	}
	objects := map[string]DiskPath{}
	inv := &PlaybackInventory{resources: map[string]MediaResource{}}
	for _, id := range slices.Sorted(mapsKeys(presentation.Files)) {
		if _, err := NewDiskPath(master.Disk, id); err != nil {
			return nil, err
		}
		location, ok := locations[id]
		delete(locations, id)
		switch {
		case ok:
			if location, err = NewDiskPath(location.Disk, location.Path); err != nil {
				return nil, err
			}
		case id == presentation.Entry:
			location = master
		case prefix == "":
			location = DiskPath{master.Disk, id}
		default:
			location = DiskPath{master.Disk, prefix + "/" + id}
		}
		resource := MediaResource{ID: id, Kind: presentation.Files[id]}
		inv.resources[resourceName(presentation.Entry, resource, &location)] = resource
		objects[id] = location
	}
	if len(locations) > 0 {
		return nil, Invalid("Location supplied for an unowned HLS resource")
	}
	inv.disk = &diskFiles{inventory: presentation, locations: objects}
	return inv, nil
}

func mapsKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func resourceName(entry string, resource MediaResource, location *DiskPath) string {
	if resource.ID == entry {
		return playbackEntry
	}
	digest := sha256.New()
	if location != nil {
		digest.Write([]byte(location.Disk + "\x00" + location.Path + "\x00"))
	}
	digest.Write([]byte(resource.ID))
	name := hex.EncodeToString(digest.Sum(nil))
	if ext := strings.TrimPrefix(path.Ext(resource.ID), "."); ext != "" && strings.Trim(strings.ToLower(ext), "abcdefghijklmnopqrstuvwxyz0123456789") == "" {
		name += "." + strings.ToLower(ext)
	}
	return name
}

// PlaybackRoutes mounts GET and HEAD {prefix}/{hlsResource} with the handler. Name the
// returned route, then issue entry URLs with [PlaybackURL]. Extra path parameters reach the
// resolver.
func PlaybackRoutes(router *routing.Router, prefix string, resolve func(*web.Request) (PlaybackSource, error)) *routing.Route {
	return router.Get(strings.TrimRight(prefix, "/")+"/{"+playbackResource+"}", PlaybackHandler(resolve))
}

// PlaybackURL returns a signed entry URL of the named playback route that expires at
// expires. Pass route parameters and any signed query context in params.
func PlaybackURL(ctx context.Context, route string, expires time.Time, params map[string]string) (string, error) {
	signed := urls.Params{}
	for key, value := range params {
		if key == playbackResource || key == "expires" || key == "signature" {
			return "", Invalidf("Reserved or duplicate playback URL parameter: %s", key)
		}
		signed[key] = value
	}
	link, err := playbackLink(ctx, route, expires, signed, playbackEntry)
	if err != nil {
		return "", err
	}
	ignore := config.From(ctx).App.SignedURLIgnore
	if parsed, err := url.Parse(link); err == nil {
		for key := range parsed.Query() {
			if key != "expires" && key != "signature" && slices.Contains(ignore, key) {
				return "", Invalidf("Playback query parameter '%s' is excluded from Laravel URL signatures", key)
			}
		}
	}
	return link, nil
}

func playbackLink(ctx context.Context, route string, expires time.Time, params urls.Params, resource string) (string, error) {
	all := urls.Params{playbackResource: resource}
	for k, v := range params {
		all[k] = v
	}
	return urls.TemporarySignedRouteUntil(ctx, route, expires, all)
}

var routeParameter = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)[^}]*\}`)

// links holds the signed context of a valid request, which child URLs carry with the same
// deadline.
type links struct {
	route   string
	params  urls.Params
	expires time.Time
}

func linksFrom(r *web.Request) (*links, bool) {
	if !r.HasValidSignature() {
		return nil, false
	}
	route := r.Route()
	if route.Name == "" {
		return nil, false
	}
	ignore := config.From(r).App.SignedURLIgnore
	routeParams := map[string]bool{}
	for _, match := range routeParameter.FindAllStringSubmatch(route.URI, -1) {
		routeParams[match[1]] = true
	}
	l := &links{route: route.Name, params: urls.Params{}}
	found := false
	for key, values := range r.URL.Query() {
		switch {
		case key == "signature":
		case key == "expires":
			if len(values) != 1 || !allDigits(values[0]) {
				return nil, false
			}
			seconds, err := strconv.ParseInt(values[0], 10, 64)
			if err != nil {
				return nil, false
			}
			l.expires, found = time.Unix(seconds, 0), true
		// The application can exclude parameters from Laravel's signature. Never let one enter
		// a playback policy or be signed into a child URL.
		case slices.Contains(ignore, key):
			return nil, false
		case routeParams[key]:
		default:
			if len(values) != 1 {
				return nil, false
			}
			l.params[key] = values[0]
		}
	}
	for key := range routeParams {
		if key != playbackResource {
			l.params[key] = r.PathValue(key)
		}
	}
	return l, found
}

// rewrite renders a playlist with signed child URLs, keeping a signing failure distinct from an
// invalid or unavailable playlist.
func (l *links) rewrite(ctx context.Context, name func(MediaResource) string, render func(url func(MediaResource) (string, error)) (string, error)) (string, *web.Response) {
	var signing error
	text, err := render(func(child MediaResource) (string, error) {
		link, err := playbackLink(ctx, l.route, l.expires, l.params, name(child))
		if err != nil {
			signing = err
			return "", Invalid("Could not sign an HLS resource URL")
		}
		return link, nil
	})
	if signing != nil {
		return "", web.Fail(signing)
	}
	if err != nil {
		return "", web.Abort(http.StatusNotFound)
	}
	return text, nil
}

// PlaybackHandler returns the handler of a route ending in {hlsResource}. [PlaybackRoutes]
// registers it for GET and HEAD.
func PlaybackHandler(resolve func(*web.Request) (PlaybackSource, error)) web.Handler {
	return func(r *web.Request) *web.Response {
		return serve(r, resolve).WithHeader("Cache-Control", playbackPrivate).WithHeader("X-Content-Type-Options", "nosniff")
	}
}

func serve(r *web.Request, resolve func(*web.Request) (PlaybackSource, error)) *web.Response {
	l, ok := linksFrom(r)
	if !ok {
		return web.Abort(http.StatusForbidden)
	}
	source, err := resolve(r)
	if err != nil {
		return web.Fail(err)
	}
	if err := source.Authorize(r); err != nil {
		return web.Fail(err)
	}
	inventory, err := source.Resolve(r)
	if err != nil {
		return web.Fail(err)
	}
	name := r.PathValue(playbackResource)
	resource, ok := inventory.resources[name]
	if !ok {
		return web.Abort(http.StatusNotFound)
	}
	head := r.Method == http.MethodHead
	rangeHeader, ranged := mediaRange(r, resource.Kind)
	if inventory.disk != nil {
		return inventory.disk.serve(r, l, resource, head, rangeHeader, ranged)
	}
	presentation := inventory.local
	served, err := func() (*PlaybackResponse, error) {
		if resource.Kind != ResourcePlaylist {
			return presentation.Serve(resource.ID, rangeHeader, func(MediaResource) bool { return true }, nil)
		}
		text, failure := l.rewrite(r, func(child MediaResource) string { return resourceName(presentation.Entry(), child, nil) },
			func(url func(MediaResource) (string, error)) (string, error) {
				return presentation.Render(resource.ID, url)
			})
		if failure != nil {
			return nil, errFailure{failure}
		}
		return &PlaybackResponse{Status: 200, ContentLength: uint64(len(text)), Body: io.NopCloser(strings.NewReader(text))}, nil
	}()
	if f, ok := errors.AsType[errFailure](err); ok {
		return f.response
	}
	if err != nil {
		return web.Abort(http.StatusNotFound)
	}
	if served.Status == http.StatusRequestedRangeNotSatisfiable {
		return bodyResponse("", true, contentType(resource)).WithStatus(416).WithHeader("Content-Length", "0").
			WithHeader("Content-Range", served.ContentRange).WithHeader("Accept-Ranges", "bytes")
	}
	if resource.Kind == ResourceKey && served.ContentLength != 16 {
		served.Body.Close()
		return web.Abort(http.StatusNotFound)
	}
	body := served.Body
	response := web.Stream(func(w io.Writer) error {
		defer body.Close()
		if head {
			return nil
		}
		_, err := io.Copy(w, body)
		return err
	}).WithStatus(served.Status).WithHeader("Content-Type", contentType(resource)).
		WithHeader("Content-Length", strconv.FormatUint(served.ContentLength, 10))
	if resource.Kind == ResourceSegment || resource.Kind == ResourceInitialization {
		response = response.WithHeader("Accept-Ranges", "bytes")
	}
	if served.ContentRange != "" {
		response = response.WithHeader("Content-Range", served.ContentRange)
	}
	return response
}

type errFailure struct{ response *web.Response }

func (errFailure) Error() string { return "playback failure" }

// mediaRange returns the Range header of a segment request. A repeated range returns "" with
// ok true, which produces a 416.
func mediaRange(r *web.Request, kind ResourceKind) (string, bool) {
	if kind == ResourcePlaylist || kind == ResourceKey || r.Header.Get("If-Range") != "" {
		return "", false
	}
	values := r.Header.Values("Range")
	switch len(values) {
	case 0:
		return "", false
	case 1:
		return values[0], true
	}
	return "", true
}

func contentType(resource MediaResource) string {
	switch resource.Kind {
	case ResourcePlaylist:
		return "application/vnd.apple.mpegurl"
	case ResourceKey:
		return "application/octet-stream"
	}
	switch strings.ToLower(path.Ext(resource.ID)) {
	case ".ts":
		return "video/mp2t"
	case ".mp4", ".m4s":
		return "video/mp4"
	case ".vtt":
		return "text/vtt"
	case ".aac":
		return "audio/aac"
	}
	return "application/octet-stream"
}

// storageFailure turns a missing or oversized object into a 404.
func storageFailure(err error) *web.Response {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, storage.ErrTooLarge) {
		return web.Abort(http.StatusNotFound)
	}
	return web.Fail(err)
}

func (files *diskFiles) serve(r *web.Request, l *links, resource MediaResource, head bool, rangeHeader string, ranged bool) *web.Response {
	location := files.locations[resource.ID]
	disk := storage.Use(location.Disk)
	mime := contentType(resource)
	switch resource.Kind {
	case ResourcePlaylist:
		var data []byte
		if snapshot := files.inventory.SelectedMaster; snapshot != nil && resource.ID == files.inventory.Entry {
			data = []byte(*snapshot)
		} else {
			var err error
			if data, err = disk.GetWithLimit(r, location.Path, 16<<20); err != nil {
				return storageFailure(err)
			}
		}
		if !utf8.Valid(data) {
			return web.Abort(http.StatusNotFound)
		}
		text, failure := l.rewrite(r, func(child MediaResource) string {
			location := files.locations[child.ID]
			return resourceName(files.inventory.Entry, child, &location)
		}, func(url func(MediaResource) (string, error)) (string, error) {
			return renderPlaylist(resource.ID, string(data), files.inventory.Files, url)
		})
		if failure != nil {
			return failure
		}
		return bodyResponse(text, head, mime)
	case ResourceKey:
		if head {
			size, err := disk.Size(r, location.Path)
			if err != nil {
				return storageFailure(err)
			}
			if size != 16 {
				return web.Abort(http.StatusNotFound)
			}
			return bodyResponse(strings.Repeat("\x00", 16), true, mime)
		}
		data, err := disk.GetWithLimit(r, location.Path, 16)
		if err != nil {
			return storageFailure(err)
		}
		if len(data) != 16 {
			return web.Abort(http.StatusNotFound)
		}
		return bodyResponse(string(data), false, mime)
	}
	// Check the object before streaming so a missing file is a 404 with the private headers.
	size, err := disk.Size(r, location.Path)
	if err != nil {
		return storageFailure(err)
	}
	if head || ranged {
		length := uint64(size)
		response := bodyResponse("", true, mime).WithHeader("Accept-Ranges", "bytes")
		if ranged {
			start, end, ok := byteRange(rangeHeader, uint64(size))
			if !ok {
				return response.WithStatus(416).WithHeader("Content-Length", "0").WithHeader("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
			}
			response = response.WithStatus(http.StatusPartialContent).
				WithHeader("Content-Range", "bytes "+strconv.FormatUint(start, 10)+"-"+strconv.FormatUint(end-1, 10)+"/"+strconv.FormatInt(size, 10))
			length = end - start
			if !head {
				return web.Stream(func(w io.Writer) error {
					file, err := disk.ReadStream(r, location.Path)
					if err != nil {
						return err
					}
					defer file.Close()
					if _, err := io.CopyN(io.Discard, file, int64(start)); err != nil {
						return err
					}
					_, err = io.CopyN(w, file, int64(end-start))
					return err
				}).WithStatus(http.StatusPartialContent).WithHeader("Accept-Ranges", "bytes").WithHeader("Content-Type", mime).
					WithHeader("Content-Length", strconv.FormatUint(length, 10)).
					WithHeader("Content-Range", "bytes "+strconv.FormatUint(start, 10)+"-"+strconv.FormatUint(end-1, 10)+"/"+strconv.FormatInt(size, 10))
			}
		}
		return response.WithHeader("Content-Length", strconv.FormatUint(length, 10))
	}
	return web.DiskFile(disk, location.Path).WithHeader("Content-Type", mime).WithHeader("Accept-Ranges", "bytes")
}

func bodyResponse(text string, head bool, mime string) *web.Response {
	return web.Stream(func(w io.Writer) error {
		if head {
			return nil
		}
		_, err := io.WriteString(w, text)
		return err
	}).WithHeader("Content-Type", mime).WithHeader("Content-Length", strconv.Itoa(len(text)))
}
