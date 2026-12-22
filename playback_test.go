package ffmpeg_test

import (
	"encoding/json/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

const (
	grant      = "watch + captions"
	playbackID = "lessons.hls"
	playKey    = "\x00ab\ncd\ref\tgh\x00ijk"
)

var playbackParams = map[string]string{"lesson": "42", "grant": grant}

type access struct {
	revoked       atomic.Bool
	checks, loads atomic.Int64
}

type lessons struct {
	inventory *ffmpeg.PlaybackInventory
	access    *access
}

func (l lessons) Authorize(r *web.Request) error {
	l.access.checks.Add(1)
	if r.BearerToken() != "viewer" || r.PathValue("lesson") != "42" || r.URL.Query().Get("grant") != grant || l.access.revoked.Load() {
		return web.Errorf(403, "Forbidden")
	}
	return nil
}

func (l lessons) Resolve(*web.Request) (*ffmpeg.PlaybackInventory, error) {
	l.access.loads.Add(1)
	return l.inventory, nil
}

type store int

const (
	localStore store = iota
	namedDisk
	selectedDisk
)

type playbackFixture struct {
	client      *laraveltest.Client
	assets, key string
	access      *access
	entry       string
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		must(0, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700))
		must(0, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
}

func newPlayback(t *testing.T, kind store) *playbackFixture {
	t.Helper()
	dir := t.TempDir()
	master := filepath.Join(dir, "source-master.m3u8")
	assets := filepath.Join(dir, "private")
	writeFiles(t, dir, map[string]string{
		"source-master.m3u8": "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Main\",URI=\"private/audio.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=500000,AUDIO=\"a\"\nprivate/variant.m3u8\n",
		"private/variant.m3u8": "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"private.key\"\n#EXT-X-MAP:URI=\"start.mp4\"\n#EXTINF:4,\nchunk.m4s\n#EXT-X-ENDLIST\n",
		"private/audio.m3u8":   "#EXTM3U\n#EXTINF:4,\nsound.aac\n#EXT-X-ENDLIST\n",
		"private/private.key":  playKey,
		"private/chunk.m4s":    strings.Repeat("0123456789", 18_000),
		"private/start.mp4":    "init",
		"private/sound.aac":    "audio",
	})
	mediaDisk, keyDisk := filepath.Join(dir, "media-disk"), filepath.Join(dir, "key-disk")
	var inventory *ffmpeg.PlaybackInventory
	key := filepath.Join(assets, "private.key")
	if kind == localStore {
		inventory = ffmpeg.NewPlaybackInventory(must(ffmpeg.OpenPresentation(master)))
	} else {
		if kind == selectedDisk {
			all := must(os.ReadFile(master))
			writeFiles(t, dir, map[string]string{
				"source-master.m3u8":   string(all) + "#EXT-X-STREAM-INF:BANDWIDTH=2000000\nprivate/premium.m3u8\n",
				"private/premium.m3u8": "#EXTM3U\n#EXTINF:4,\npremium.ts\n",
				"private/premium.ts":   "premium",
			})
		}
		presentation := must(ffmpeg.OpenPresentation(master))
		object := location("media", "releases/one/renamed-master.m3u8")
		var descriptor *ffmpeg.DiskInventory
		if kind == selectedDisk {
			scoped := must(presentation.SelectVariants("variant"))
			descriptor = must(ffmpeg.NewDiskInventory(object, must(scoped.Inventory())))
		} else {
			files := map[string]ffmpeg.DiskResource{}
			for _, r := range presentation.Files() {
				at := object
				if r.ID != presentation.Entry() {
					at = location("media", "releases/one/"+r.ID)
				}
				files[r.ID] = ffmpeg.DiskResource{Kind: r.Kind, Location: at}
			}
			descriptor = must(ffmpeg.DiskInventoryFromFiles(presentation.Entry(), files))
		}
		descriptor.Locations["private/private.key"] = location("keys", "secret-v1")
		saved := must(json.Marshal(descriptor))
		version := filepath.Join(mediaDisk, "releases/one")
		must(0, os.MkdirAll(version, 0o700))
		must(0, os.Mkdir(keyDisk, 0o700))
		key = filepath.Join(keyDisk, "secret-v1")
		must(0, os.Rename(filepath.Join(assets, "private.key"), key))
		must(0, os.Rename(assets, filepath.Join(version, "private")))
		must(0, os.Rename(master, filepath.Join(version, "renamed-master.m3u8")))
		assets = filepath.Join(version, "private")
		// The producer's original paths are gone before the HTTP application starts.
		var restored ffmpeg.DiskInventory
		must(0, json.Unmarshal(saved, &restored))
		inventory = must(ffmpeg.PlaybackInventoryFromDisk(restored))
	}
	counters := &access{}
	client := laraveltest.New(t, laravel.Options{
		Configure: func(cfg *config.Config, _ *config.Env) {
			cfg.App.SignedURLIgnore = append(cfg.App.SignedURLIgnore, "tracking")
			cfg.Filesystems.Disks["media"] = config.LocalDisk{Root: mediaDisk, Mount: "/media"}
			cfg.Filesystems.Disks["keys"] = config.LocalDisk{Root: keyDisk, Mount: "/keys"}
		},
		Routes: laravel.Routes{Web: func(router *routing.Router, _ *config.Config) {
			ffmpeg.PlaybackRoutes(router, "/lessons/{lesson}/hls/", ffmpeg.StaticPlayback(lessons{inventory, counters})).Name(playbackID)
		}},
	})
	client.TravelTo(time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC))
	entry := must(ffmpeg.PlaybackURL(client.Context(), playbackID, client.Now().Add(time.Minute), playbackParams))
	return &playbackFixture{client: client, assets: assets, key: key, access: counters, entry: entry}
}

func (f *playbackFixture) viewer() *laraveltest.Client { return f.client.WithToken("viewer") }

var uriAttribute = regexp.MustCompile(`URI="([^"]*)"`)

// children fetches a playlist and returns its child URLs in order.
func (f *playbackFixture) children(t *testing.T, link string, count int) []string {
	t.Helper()
	response := f.viewer().Get(link).AssertOK().AssertHeader("Content-Type", "application/vnd.apple.mpegurl").
		AssertHeader("Content-Length", strconv.Itoa(len(f.viewer().Get(link).Body)))
	private(response)
	if strings.Contains(response.Body, "private/") || strings.Contains(response.Body, "source-master") {
		t.Fatalf("the playlist leaks storage paths: %s", response.Body)
	}
	var found []string
	for line := range strings.Lines(response.Body) {
		line = strings.TrimSpace(line)
		if match := uriAttribute.FindStringSubmatch(line); match != nil {
			found = append(found, match[1])
		} else if line != "" && !strings.HasPrefix(line, "#") {
			found = append(found, line)
		}
	}
	if len(found) != count {
		t.Fatalf("%d children in %s", len(found), response.Body)
	}
	return found
}

func private(response *webtest.Response) *webtest.Response {
	return response.AssertHeader("Cache-Control", "private, no-store").AssertHeader("X-Content-Type-Options", "nosniff")
}

func query(link, name string) string { return must(url.Parse(link)).Query().Get(name) }

func withoutQuery(link string) string { before, _, _ := strings.Cut(link, "?"); return before }

func TestPlaybackSignsTheWholeTreeWithTheEntryDeadlineAndGrant(t *testing.T) {
	for _, kind := range []store{localStore, namedDisk} {
		f := newPlayback(t, kind)
		if path := must(url.Parse(f.entry)).Path; path != "/lessons/42/hls/index.m3u8" {
			t.Fatalf("entry path = %s", path)
		}
		deadline := query(f.entry, "expires")
		f.client.Travel(23 * time.Second)
		top := f.children(t, f.entry, 2)
		audio, variant := top[0], top[1]
		f.client.Travel(30 * time.Second)
		media := f.children(t, variant, 3)
		key, initial, segment := media[0], media[1], media[2]
		sound := f.children(t, audio, 1)[0]
		hex := regexp.MustCompile(`^/lessons/42/hls/[0-9a-f]{64}\.(m3u8|key|mp4|m4s|aac)$`)
		for link, extension := range map[string]string{variant: "m3u8", audio: "m3u8", key: "key", initial: "mp4", segment: "m4s", sound: "aac"} {
			path := must(url.Parse(link)).Path
			if !hex.MatchString(path) || !strings.HasSuffix(path, "."+extension) || query(link, "expires") != deadline || query(link, "grant") != grant {
				t.Fatalf("child link %s", link)
			}
			f.viewer().Get(withoutQuery(link)).AssertForbidden()
		}
		response := private(f.viewer().Get(key).AssertOK().AssertHeader("Content-Type", "application/octet-stream").
			AssertHeader("Content-Length", "16").AssertHeaderMissing("Accept-Ranges"))
		if response.Body != playKey {
			t.Fatalf("key = %q", response.Body)
		}
		f.viewer().Get(sound).AssertOK().AssertHeader("Content-Type", "audio/aac").AssertSee("audio")
		if body := f.viewer().Get(segment).AssertOK().AssertHeader("Content-Type", "video/mp4").AssertHeader("Accept-Ranges", "bytes").Body; body != strings.Repeat("0123456789", 18_000) {
			t.Fatal("segment body differs")
		}
		f.viewer().Get(initial).AssertOK().AssertSee("init")

		f.client.Travel(8 * time.Second)
		for _, link := range []string{f.entry, variant, audio, key, initial, segment, sound} {
			private(f.viewer().Get(link).AssertForbidden())
		}
	}
}

func TestPlaybackReauthorizesEveryGetAndHeadBeforeLoadingTheInventory(t *testing.T) {
	for _, kind := range []store{localStore, namedDisk} {
		f := newPlayback(t, kind)
		top := f.children(t, f.entry, 2)
		media := f.children(t, top[1], 3)
		f.client.Get(media[0]).AssertForbidden()
		f.access.revoked.Store(true)
		checks, loads := f.access.checks.Load(), f.access.loads.Load()
		for _, link := range append(top, append(media, f.entry)...) {
			private(f.viewer().Get(link).AssertForbidden())
			if body := private(f.viewer().Head(link).AssertForbidden()).Body; body != "" {
				t.Fatalf("HEAD body = %q", body)
			}
		}
		if f.access.checks.Load() != checks+12 || f.access.loads.Load() != loads {
			t.Fatalf("checks %d → %d, loads %d → %d", checks, f.access.checks.Load(), loads, f.access.loads.Load())
		}
	}
}

func TestPlaybackOnlyLetsUntamperedExpiringLinksReachThePolicy(t *testing.T) {
	for _, kind := range []store{localStore, namedDisk} {
		f := newPlayback(t, kind)
		ctx := f.client.Context()
		for _, key := range []string{"expires", "signature", "hlsResource", "tracking"} {
			params := map[string]string{"lesson": "42", "grant": grant, key: "extra"}
			if _, err := ffmpeg.PlaybackURL(ctx, playbackID, f.client.Now().Add(time.Minute), params); err == nil {
				t.Errorf("%s was accepted", key)
			}
		}
		permanent := must(urls.SignedRoute(ctx, playbackID, urls.Params{"lesson": "42", "grant": grant, "hlsResource": "index.m3u8"}))
		unknown := must(urls.TemporarySignedRoute(ctx, playbackID, time.Minute, urls.Params{"lesson": "42", "grant": grant, "hlsResource": "chunk.m4s"}))
		for _, link := range []string{
			withoutQuery(f.entry),
			permanent,
			strings.Replace(f.entry, "/42/", "/43/", 1),
			strings.Replace(f.entry, "watch", "change", 1),
			strings.Replace(f.entry, "localhost", "different.test", 1),
			f.entry + "&expires=9999999999",
			f.entry + "&tracking=injected",
			strings.Replace(f.entry, query(f.entry, "expires"), "9999999999", 1),
			strings.Replace(f.entry, "index.m3u8", "chunk.m4s", 1),
		} {
			private(f.viewer().Get(link).AssertForbidden())
		}
		if f.access.checks.Load() != 0 {
			t.Fatalf("%d policy checks for tampered links", f.access.checks.Load())
		}
		private(f.viewer().Get(unknown).AssertNotFound())
		if f.access.checks.Load() != 1 {
			t.Fatalf("%d policy checks", f.access.checks.Load())
		}
		f.client.Post(f.entry, nil).AssertMethodNotAllowed()
	}
}

func TestPlaybackServesFullAndSingleRangeRequests(t *testing.T) {
	for _, kind := range []store{localStore, namedDisk} {
		f := newPlayback(t, kind)
		variant := f.children(t, f.entry, 2)[1]
		media := f.children(t, variant, 3)
		key, segment := media[0], media[2]
		for _, link := range []string{f.entry, variant, key, media[1], segment} {
			get, head := f.viewer().Get(link), private(f.viewer().Head(link).AssertOK())
			for _, header := range []string{"Content-Type", "Content-Length", "Accept-Ranges"} {
				if head.Header.Get(header) != get.Header.Get(header) || head.Body != "" {
					t.Fatalf("%s: HEAD %s = %q, GET %q", link, header, head.Header.Get(header), get.Header.Get(header))
				}
			}
		}
		for _, c := range []struct{ header, body, bounds string }{
			{"bytes=4-7", "4567", "4-7"},
			{"bytes=-3", "789", "179997-179999"},
			{"bytes=179998-", "89", "179998-179999"},
			{"bytes=179998-500000", "89", "179998-179999"},
		} {
			for _, head := range []bool{false, true} {
				request := f.viewer().WithHeader("Range", c.header)
				response := request.Get(segment)
				want := c.body
				if head {
					response, want = request.Head(segment), ""
				}
				private(response.AssertStatus(206).AssertHeader("Content-Range", "bytes "+c.bounds+"/180000").
					AssertHeader("Content-Length", strconv.Itoa(len(c.body))).AssertHeader("Accept-Ranges", "bytes"))
				if response.Body != want {
					t.Fatalf("%s: body = %q", c.header, response.Body)
				}
			}
		}
		for _, header := range []string{"bytes=180000-", "bytes=3-1", "bytes=0-1,4-5", "bytes=-0", "bogus"} {
			response := private(f.viewer().WithHeader("Range", header).Get(segment).AssertStatus(416).
				AssertHeader("Content-Range", "bytes */180000").AssertHeader("Content-Length", "0").AssertHeader("Accept-Ranges", "bytes"))
			if response.Body != "" {
				t.Fatalf("%s: body = %q", header, response.Body)
			}
		}
		if body := f.viewer().WithHeader("Range", "bytes=0-1").Get(key).AssertOK().AssertHeaderMissing("Content-Range").Body; body != playKey {
			t.Fatalf("ranged key = %q", body)
		}
	}
}

func TestPlaybackFailsClosedWhenFilesChange(t *testing.T) {
	for _, kind := range []store{localStore, namedDisk} {
		f := newPlayback(t, kind)
		variant := f.children(t, f.entry, 2)[1]
		media := f.children(t, variant, 3)
		must(0, os.Remove(filepath.Join(f.assets, "chunk.m4s")))
		must(0, os.WriteFile(f.key, make([]byte, 15), 0o600))
		writeFiles(t, f.assets, map[string]string{"unlisted.ts": "unlisted contents", "variant.m3u8": "#EXTM3U\n#EXTINF:1,\nunlisted.ts\n"})
		for _, link := range []string{media[2], media[0], variant} {
			for _, response := range []*webtest.Response{f.viewer().Get(link), f.viewer().Head(link)} {
				if private(response.AssertNotFound()); strings.Contains(response.Body, "unlisted contents") {
					t.Fatal("served an unlisted file")
				}
			}
		}
	}
}

func TestNamedDiskPlaybackKeepsOnlyTheSelectedVariant(t *testing.T) {
	f := newPlayback(t, selectedDisk)
	if _, err := os.Stat(filepath.Join(f.assets, "premium.m3u8")); err != nil {
		t.Fatal(err)
	}
	top := f.children(t, f.entry, 2)
	media := f.children(t, top[1], 3)
	for _, link := range append(media, f.children(t, top[0], 1)...) {
		private(f.viewer().Get(link).AssertOK().AssertHeaderMissing("Location"))
	}
	f.client.Get("/keys/secret-v1").AssertNotFound()
	f.client.Get("/media/releases/one/private/chunk.m4s").AssertNotFound()
}

func TestChildURLsUseTheRouteParameterWhenTheQueryRepeatsItsName(t *testing.T) {
	f := newPlayback(t, namedDisk)
	ctx := f.client.Context()
	entry := must(urls.TemporarySignedURL(ctx, "/lessons/42/hls/index.m3u8", time.Minute, url.Values{"lesson": {"other"}, "grant": {grant}}))
	variant := f.children(t, entry, 2)[1]
	parsed := must(url.Parse(variant))
	if !strings.HasPrefix(parsed.Path, "/lessons/42/hls/") || parsed.Query().Has("lesson") || query(variant, "grant") != grant {
		t.Fatalf("variant = %s", variant)
	}
	f.viewer().Get(variant).AssertOK()

	// A signed query that repeats a parameter never reaches the policy.
	checks := f.access.checks.Load()
	repeated := must(urls.TemporarySignedURL(ctx, "/lessons/42/hls/index.m3u8", time.Minute, url.Values{"grant": {grant, grant}}))
	private(f.viewer().Get(repeated).AssertForbidden())
	if f.access.checks.Load() != checks {
		t.Fatal("a repeated parameter reached the policy")
	}
}

func TestDiskInventoriesRejectLocationsOutsideThePresentation(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"master.m3u8":          "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nprivate/variant.m3u8\n",
		"private/variant.m3u8": "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"private.key\"\n#EXTINF:4,\nchunk.ts\n",
		"private/private.key":  playKey, "private/chunk.ts": "x",
	})
	stored := must(must(ffmpeg.OpenPresentation(filepath.Join(dir, "master.m3u8"))).Inventory())
	descriptor := must(ffmpeg.NewDiskInventory(location("media", "v1/index.m3u8"), stored))
	descriptor.Locations["private/missing.key"] = location("keys", "secret")
	if _, err := ffmpeg.PlaybackInventoryFromDisk(*descriptor); err == nil {
		t.Fatal("accepted a location for an unknown file")
	}
	delete(descriptor.Locations, "private/missing.key")
	descriptor.Locations["private/private.key"] = ffmpeg.DiskPath{Disk: "keys", Path: "../secret"}
	if _, err := ffmpeg.PlaybackInventoryFromDisk(*descriptor); err == nil {
		t.Fatal("accepted a key outside the disk")
	}
}

type lesson struct {
	visible   bool
	inventory *ffmpeg.DiskInventory
	checks    *atomic.Int64
}

func (l lesson) AuthorizePlayback(r *web.Request) error {
	l.checks.Add(1)
	if !l.visible || r.BearerToken() != "viewer" {
		return web.Errorf(403, "Forbidden")
	}
	return nil
}

func (l lesson) PlaybackInventory() *ffmpeg.DiskInventory { return l.inventory }

func TestModelPlaybackLoadsTheRecordAndChecksItsPolicyOnEveryRequest(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"master.m3u8": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=500000\nvideo.m3u8\n",
		"video.m3u8":  "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"video.key\"\n#EXTINF:2,\npart.ts\n#EXT-X-ENDLIST\n",
		"video.key":   playKey, "part.ts": "0123456789",
	})
	inventory := must(ffmpeg.NewDiskInventory(location("media", "master.m3u8"), must(must(ffmpeg.OpenPresentation(filepath.Join(dir, "master.m3u8"))).Inventory())))
	var reads, checks atomic.Int64
	record := lesson{visible: true, inventory: inventory, checks: &checks}
	bind := func(r model.Request, parameter ...string) (lesson, error) {
		reads.Add(1)
		if len(parameter) != 1 || r.PathValue(parameter[0]) != "geometry" {
			return lesson{}, web.Errorf(404, "Not Found")
		}
		return record, nil
	}
	client := laraveltest.New(t, laravel.Options{
		Configure: func(cfg *config.Config, _ *config.Env) { cfg.Filesystems.Disks["media"] = config.LocalDisk{Root: dir} },
		Routes: laravel.Routes{Web: func(router *routing.Router, _ *config.Config) {
			ffmpeg.PlaybackRoutes(router, "/lessons/{lesson}/hls", ffmpeg.ModelPlayback(bind, "lesson")).Name(playbackID)
		}},
	})
	entry := must(ffmpeg.PlaybackURL(client.Context(), playbackID, client.Now().Add(10*time.Minute), map[string]string{"lesson": "geometry"}))
	check := func(head bool, link string, ranged bool, status int) *webtest.Response {
		t.Helper()
		before, policy := reads.Load(), checks.Load()
		request := client.WithToken("viewer")
		if ranged {
			request = request.WithHeader("Range", "bytes=2-4")
		}
		send := request.Get
		if head {
			send = request.Head
		}
		response := private(send(link).AssertStatus(status))
		if reads.Load() != before+1 || checks.Load() != policy+1 {
			t.Fatalf("%s: %d reads and %d checks", link, reads.Load()-before, checks.Load()-policy)
		}
		return response
	}
	firstLink := func(text string) string {
		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, "http") {
				return strings.TrimSpace(line)
			}
		}
		t.Fatalf("no link in %s", text)
		return ""
	}
	variant := firstLink(check(false, entry, false, 200).Body)
	playlist := check(false, variant, false, 200).Body
	key, segment := uriAttribute.FindStringSubmatch(playlist)[1], firstLink(playlist)
	for _, link := range []string{entry, variant, key, segment} {
		check(true, link, false, 200)
	}
	if check(false, key, false, 200).Body != playKey {
		t.Fatal("key differs")
	}
	check(false, segment, true, 206).AssertSee("234")
	check(true, segment, true, 206)

	record.visible, record.inventory = false, nil
	for _, link := range []string{entry, variant, key, segment} {
		check(false, link, false, 403)
		check(true, link, false, 403)
	}
	check(false, segment, true, 403)
	record.visible = true
	check(false, entry, false, 404)

	before := reads.Load()
	client.Get(entry + "&tampered=1").AssertForbidden()
	if reads.Load() != before {
		t.Fatal("a tampered link loaded the record")
	}
}
