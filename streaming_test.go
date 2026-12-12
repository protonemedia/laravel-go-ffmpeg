package ffmpeg_test

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
)

// source writes the two-second 128x72 H.264 and AAC clip that the streaming tests of
// Laravel Rust use as well.
func source(t *testing.T) (*ffmpeg.Media, string) {
	t.Helper()
	dir := t.TempDir()
	output := filepath.Join(dir, "fixture.mp4")
	generate(t, "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=20", "-f", "lavfi", "-i",
		"sine=frequency=700:sample_rate=44100", "-t", "2", "-c:v", "libx264", "-c:a", "aac", output)
	return ffmpeg.NewEngine().Open(output), dir
}

// decode plays the first 0.1 seconds of a published file with FFmpeg.
func decode(t *testing.T, path string) {
	t.Helper()
	args := []string{"-nostdin", "-v", "error"}
	if filepath.Ext(path) == ".m3u8" {
		args = append(args, "-allowed_extensions", "ALL")
	}
	args = append(args, "-i", path, "-t", "0.1", "-f", "null", "-")
	if out, err := exec.Command(cmp.Or(os.Getenv("FFMPEG_BINARIES"), "ffmpeg"), args...).CombinedOutput(); err != nil {
		t.Fatalf("decoding %s: %v\n%s", path, err, out)
	}
}

func count[T any](items []T, keep func(T) bool) int {
	n := 0
	for _, item := range items {
		if keep(item) {
			n++
		}
	}
	return n
}

func isKey(r ffmpeg.MediaResource) bool { return r.Kind == ffmpeg.ResourceKey }

func TestEncryptedVariantsRotateAndPreserveOldGenerations(t *testing.T) {
	media, dir := source(t)
	entry := filepath.Join(dir, "master.m3u8")
	must(media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("low", 120000).Resize(64, 36)).
		Variant(ffmpeg.NewHLSVariant("high", 240000)).Encrypt(ffmpeg.RotateKeysEvery(2)).Save(entry))
	decode(t, entry)
	all := must(ffmpeg.OpenPresentation(entry))
	previous := must(os.ReadFile(entry))
	selected := must(all.SelectVariants("low"))
	rendered := must(selected.Render(selected.Entry(), func(r ffmpeg.MediaResource) (string, error) { return "/play/" + r.ID, nil }))
	if !strings.Contains(rendered, "low.m3u8") || strings.Contains(rendered, "high.m3u8") {
		t.Errorf("selection rendered:\n%s", rendered)
	}
	if n := count(selected.Files(), isKey); n != 2 {
		t.Errorf("%d keys, want 2", n)
	}
	if _, err := selected.SelectVariants("high"); err == nil {
		t.Error("a deselected variant was selected again")
	}
	persisted := must(ffmpeg.PresentationFromInventory(dir, must(selected.Inventory())))
	if len(persisted.Files()) != len(selected.Files()) {
		t.Error("the restored inventory lost files")
	}
	key := selected.Files()[slices.IndexFunc(selected.Files(), isKey)]
	id := func(r ffmpeg.MediaResource) (string, error) { return r.ID, nil }
	if r := must(selected.Serve(key.ID, "", func(ffmpeg.MediaResource) bool { return false }, id)); r.Status != 403 {
		t.Errorf("unauthorized status %d, want 403", r.Status)
	}
	allow := func(ffmpeg.MediaResource) bool { return true }
	partial := must(selected.Serve(key.ID, "bytes=3-5", allow, id))
	chunk := must(io.ReadAll(partial.Body))
	partial.Body.Close()
	if partial.Status != 206 || partial.ContentRange != "bytes 3-5/16" || string(chunk) != string(must(os.ReadFile(filepath.Join(dir, key.ID)))[3:6]) {
		t.Errorf("range response %d %q %x", partial.Status, partial.ContentRange, chunk)
	}
	if r := must(selected.Serve(key.ID, "bytes=20-", allow, id)); r.Status != 416 || r.ContentRange != "bytes */16" {
		t.Errorf("unsatisfiable range status %d %q", r.Status, r.ContentRange)
	}
	previousPath := filepath.Join(dir, "previous.m3u8")
	if err := os.WriteFile(previousPath, previous, 0o600); err != nil {
		t.Fatal(err)
	}
	must(media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("low", 120000)).FMP4().Save(entry))
	decode(t, previousPath)
	decode(t, entry)
}

func TestEncryptedHLSRejectsClearSubtitlesBeforePublication(t *testing.T) {
	dir := t.TempDir()
	master, keys := filepath.Join(dir, "master.m3u8"), filepath.Join(dir, "private")
	if err := os.WriteFile(master, []byte("existing master"), 0o600); err != nil {
		t.Fatal(err)
	}
	media := ffmpeg.NewEngine().Open(filepath.Join(dir, "missing-source.mp4"))
	export := media.HLS(2).Variant(ffmpeg.NewHLSVariant("low", 120_000).SubtitleGroup("captions")).
		Rendition(ffmpeg.SubtitleRendition("captions", "English", "0:s:0")).Encrypt(ffmpeg.RandomKey())
	_, inspect := export.Inspect()
	_, save := export.Save(master)
	_, private := export.SaveWithPrivateKeys(master, keys, func(string, string, int) (string, error) {
		panic("no key is resolved")
	})
	for _, err := range []error{inspect, save, private} {
		if !errors.Is(err, ffmpeg.ErrInvalid) || !strings.Contains(err.Error(), "alternate subtitles") {
			t.Errorf("got %v, want the subtitle rejection", err)
		}
	}
	if got := must(os.ReadFile(master)); string(got) != "existing master" {
		t.Error("the master changed")
	}
	if entries := must(os.ReadDir(dir)); len(entries) != 1 {
		t.Errorf("the directory holds %d entries, want 1", len(entries))
	}
}

func TestFragmentedRenditionsAndComposedMasters(t *testing.T) {
	media, dir := source(t)
	subtitle := filepath.Join(dir, "en.srt")
	if err := os.WriteFile(subtitle, []byte("1\n00:00:00,000 --> 00:00:01,000\nCaption\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	audio := ffmpeg.AudioRendition("audio", "English", "0:a:0").Language("en").Default().
		Paths(ffmpeg.HLSPaths{Playlist: "audio/en.m3u8"})
	a, b := filepath.Join(dir, "first.m3u8"), filepath.Join(dir, "second.m3u8")
	result := must(media.HLS(0.5).AddInput(media.Engine.Open(subtitle)).
		Variant(ffmpeg.NewHLSVariant("small", 100000).Height(36).AudioGroup("audio").SubtitleGroup("captions")).
		Rendition(audio).Rendition(ffmpeg.SubtitleRendition("captions", "English", "1:s:0")).FMP4().Save(a))
	audioFiles := must(result.Artifacts.AudioRendition("audio", "English"))
	if playlist, ok := audioFiles.Playlist(); !ok || !strings.HasSuffix(playlist.Path, "audio/en.m3u8") {
		t.Errorf("audio playlist = %+v", playlist)
	}
	master := string(must(os.ReadFile(a)))
	english := ""
	for line := range strings.Lines(master) {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=AUDIO") {
			english = line
		}
	}
	if !strings.Contains(english, "DEFAULT=YES") || !strings.Contains(english, `LANGUAGE="en"`) {
		t.Errorf("audio rendition tag %q", english)
	}
	initialization := false
	for f := range audioFiles.Files() {
		initialization = initialization || f.Role == ffmpeg.RoleInitialization
	}
	if !initialization {
		t.Error("the audio rendition has no initialization file")
	}
	subtitles := must(result.Artifacts.SubtitleRendition("captions", "English"))
	if n := len(slices.Collect(subtitles.Segments())); n != 1 {
		t.Errorf("%d subtitle segments, want 1", n)
	}
	if _, err := result.Artifacts.Variant("missing"); err == nil {
		t.Error("an unknown variant was found")
	}
	must(media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("large", 250000)).FMP4().TwoPass().Save(b))
	first, second := must(ffmpeg.OpenPresentation(a)), must(ffmpeg.OpenPresentation(b))
	merged := filepath.Join(dir, "composed.m3u8")
	combined := must(ffmpeg.MergeHLS(merged, ffmpeg.NamedPresentation{"a", first}, ffmpeg.NamedPresentation{"b", second}))
	text := string(must(os.ReadFile(merged)))
	if !strings.Contains(text, `GROUP-ID="a-audio"`) || !strings.Contains(text, `AUDIO="a-audio"`) {
		t.Errorf("merged master:\n%s", text)
	}
	decode(t, merged)
	if _, err := ffmpeg.MergeHLS(merged, ffmpeg.NamedPresentation{"a", first}, ffmpeg.NamedPresentation{"b", second}); err == nil {
		t.Error("a merge replaced an existing master")
	}
	receipt := must(combined.Artifacts())
	if n := len(slices.Collect(must(receipt.Variant("a-small")).Segments())); n == 0 {
		t.Error("the merged variant has no segments")
	}
	if n := count(receipt, func(f ffmpeg.Artifact[string]) bool { return f.Owned }); n != 1 || receipt[0].Path != must(filepath.EvalSymlinks(merged)) {
		t.Errorf("%d owned files, first %s", n, receipt[0].Path)
	}
	restored := must(ffmpeg.PresentationFromInventory(dir, must(combined.Inventory())))
	restoredFiles := must(restored.Artifacts())
	if count(restoredFiles, func(f ffmpeg.Artifact[string]) bool { return f.Owned }) != 0 {
		t.Error("a restored presentation owns files")
	}
	if err := ffmpeg.DeleteOwned(restoredFiles); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(merged); err != nil {
		t.Error("deleting a borrowed inventory removed the master")
	}
	if err := ffmpeg.DeleteOwned(receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(merged); err == nil {
		t.Error("the merged master is still there")
	}
	decode(t, a)
	decode(t, b)
}

func TestVariantBuildersPreserveEncoderSettingsAndStreamMaps(t *testing.T) {
	media := ffmpeg.NewEngine().Open("lesson.mkv")
	variant := ffmpeg.NewHLSVariant("720p", 2_500_000).Video("libx265").CRF(28).Preset("fast").Audio("aac").
		VideoMap("0:v:1").AudioMap("0:a:2?")
	command := must(media.HLS(4).Variant(variant).Inspect())[0]
	for _, pair := range [][2]string{{"-c:v", "libx265"}, {"-crf:v", "28"}, {"-preset:v", "fast"}, {"-c:a", "aac"}, {"-map", "0:v:1"}, {"-map", "0:a:2?"}} {
		found := false
		for i := 0; i+1 < len(command); i++ {
			found = found || (command[i] == pair[0] && command[i+1] == pair[1])
		}
		if !found {
			t.Errorf("%v not in %v", pair, command)
		}
	}
}

func TestPlaybackAcceptsCRLFPlaylistsAndRejectsEmbeddedCarriageReturns(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "index.m3u8")
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one.ts", strings.Repeat("\x00", 16))
	write("index.m3u8", "#EXTM3U\r\n#EXTINF:1,\r\none.ts\r\n#EXT-X-ENDLIST\r\n")
	p := must(ffmpeg.OpenPresentation(entry))
	rendered := must(p.Render(p.Entry(), func(r ffmpeg.MediaResource) (string, error) { return "/media/" + r.ID, nil }))
	if !strings.Contains(rendered, "\n/media/one.ts\n") {
		t.Errorf("rendered:\n%s", rendered)
	}
	write("index.m3u8", "#EXTM3U\n#EXTINF:1,\none\r.ts\n")
	if _, err := ffmpeg.OpenPresentation(entry); err == nil {
		t.Error("an embedded carriage return was accepted")
	}
}

func TestUnownedOrConflictingPlaylistResourcesAreRejected(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "index.m3u8")
	for _, reference := range []string{"../secret", "%2e%2e/secret", "https://example.test/a", "a%2fb", "a%5cb"} {
		if err := os.WriteFile(entry, []byte("#EXTM3U\n#EXTINF:1,\n"+reference+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ffmpeg.OpenPresentation(entry); err == nil {
			t.Errorf("%s was accepted", reference)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "one.ts"), make([]byte, 16), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"one.ts\"\n#EXTINF:1,\none.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ffmpeg.OpenPresentation(entry); err == nil {
		t.Error("a file with two roles was accepted")
	}
}

func TestNestedPathsGraphsHooksAndSignedPlayback(t *testing.T) {
	media, dir := source(t)
	low := ffmpeg.NewHLSVariant("low", 120000).Resize(60, 40).VideoMap("[lo]").Paths(ffmpeg.HLSPaths{
		Playlist: "playlists/mobile/index.m3u8", Segments: "segments/low-%03d.m4s", Init: "start/low.mp4"})
	high := ffmpeg.NewHLSVariant("high", 250000).VideoMap("[hi]")
	export := media.HLS(0.5).FilterComplex("[0:v]split[lo][hi]").Variant(low).Variant(high).FMP4().
		PlaylistUsing(func(text, _, _ string) (string, error) {
			return strings.Replace(text, "#EXTM3U\n", "#EXTM3U\n# owner comment\n", 1), nil
		})
	if n := len(must(export.Inspect())); n != 2 {
		t.Errorf("%d commands, want 2", n)
	}
	output := filepath.Join(dir, "custom.m3u8")
	published := must(export.Save(output))
	lowFiles := must(published.Artifacts.Variant("low"))
	for f := range lowFiles.Segments() {
		if filepath.Base(filepath.Dir(f.Path)) != "segments" || !f.Owned {
			t.Errorf("segment %+v", f)
		}
	}
	initialization := false
	for f := range lowFiles.Files() {
		initialization = initialization || (strings.HasSuffix(f.Path, "start/low.mp4") && f.Role == ffmpeg.RoleInitialization)
	}
	if !initialization {
		t.Error("the custom initialization path is missing")
	}
	for _, f := range published.Artifacts {
		if info := must(os.Stat(f.Path)); uint64(info.Size()) != f.Bytes {
			t.Errorf("%s has %d bytes, recorded %d", f.Path, info.Size(), f.Bytes)
		}
	}
	inventory := must(ffmpeg.OpenPresentation(output))
	selected := must(inventory.SelectVariants("low"))
	if !slices.ContainsFunc(selected.Files(), func(r ffmpeg.MediaResource) bool { return strings.HasSuffix(r.ID, "segments/low-000.m4s") }) {
		t.Error("the selection lost the custom segments")
	}
	playlists := must(must(ffmpeg.NewHLSPlaylist(dir, "custom.m3u8")).All(func(r ffmpeg.PlaylistReference) (string, error) {
		return fmt.Sprintf("https://example.test/%s?expires=123&signature=abc", r.Target), nil
	}))
	for name, text := range playlists {
		if !strings.Contains(text, "# owner comment") || !strings.Contains(text, "signature=abc") {
			t.Errorf("%s:\n%s", name, text)
		}
	}
	decode(t, output)
	before := must(os.ReadFile(output))
	invalid := media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("new", 150000)).PlaylistUsing(func(text, _, _ string) (string, error) {
		return text + "#EXT-X-KEY:METHOD=AES-128,URI=\"oops\"\n", nil
	})
	if _, err := invalid.Save(output); err == nil {
		t.Error("a hook added a resource")
	}
	if after := must(os.ReadFile(output)); string(after) != string(before) {
		t.Error("the master changed after a failed save")
	}
	raw := must(ffmpeg.NewHLSPlaylist(dir, "custom.m3u8"))
	if err := raw.DeleteAllFiles(func(id string) (bool, error) { return !strings.HasSuffix(id, "m4s"), nil }); err == nil {
		t.Error("a declined deletion succeeded")
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatal("a declined deletion removed the master")
	}
	if err := raw.DeleteAllFiles(func(string) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(output); err == nil {
		t.Error("the master is still there")
	}
}

func TestSharedWatermarksApplyAfterVariantGeometry(t *testing.T) {
	media, dir := source(t)
	image := filepath.Join(dir, "mark.png")
	generate(t, "-f", "lavfi", "-i", "color=white:size=8x8", "-frames:v", "1", "-c:v", "png", image)
	output := filepath.Join(dir, "branded.m3u8")
	must(media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("low", 120000).Resize(64, 36)).Variant(ffmpeg.NewHLSVariant("high", 240000)).
		Watermark(media.Engine.Open(image), ffmpeg.NewWatermark().Left(0).Top(0)).Save(output))
	decode(t, output)
}

func TestRawPlaylistsSkipExternalReadsAndRejectInvalidURIs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000\nhttps://cdn.test/other.m3u8?x=5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := must(ffmpeg.NewHLSPlaylist(dir, "index.m3u8"))
	contents := must(raw.All(func(r ffmpeg.PlaylistReference) (string, error) {
		if r.Target != "" {
			t.Errorf("external URI resolved to %s", r.Target)
		}
		return r.Original, nil
	}))
	if len(contents) != 1 {
		t.Errorf("%d playlists, want 1", len(contents))
	}
	if err := raw.DeleteAllFiles(func(string) (bool, error) { return true, nil }); err == nil {
		t.Error("deleting external resources was accepted")
	}
	for _, invalid := range []string{"https://", "javascript:x", "//elsewhere/x", "/play%zz", "/play\na", "/play#fragment"} {
		if _, err := raw.Get(func(ffmpeg.PlaylistReference) (string, error) { return invalid, nil }); err == nil {
			t.Errorf("%q was accepted", invalid)
		}
	}
}

func TestPrivateKeyStorageHasItsOwnNamespaceAndRollsBackBadURLs(t *testing.T) {
	media, dir := source(t)
	public, private := filepath.Join(dir, "public"), filepath.Join(dir, "private")
	target := filepath.Join(public, "master.m3u8")
	export := media.HLS(0.5).Variant(ffmpeg.NewHLSVariant("low", 125000)).Encrypt(ffmpeg.RotateKeysEvery(2))
	if _, err := export.SaveWithPrivateKeys(target, private, func(string, string, int) (string, error) {
		return "https://cdn.test/key", nil
	}); err == nil {
		t.Error("two keys with one URL were accepted")
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("a failed save published the master")
	}
	if entries := must(os.ReadDir(private)); len(entries) != 0 {
		t.Errorf("a failed save left %v", entries)
	}
	saved := must(export.SaveWithPrivateKeys(target, private, func(key, variant string, n int) (string, error) {
		if !strings.HasPrefix(key, private) {
			t.Errorf("key %s outside %s", key, private)
		}
		return fmt.Sprintf("https://keys.test/%s/%d?signature=test", variant, n), nil
	}))
	if n := count(saved.Files, func(p string) bool { return strings.HasPrefix(p, private) }); n != 2 {
		t.Errorf("%d private files, want 2", n)
	}
	keys := slices.Collect(saved.Artifacts.Keys())
	if len(keys) != 2 || slices.ContainsFunc(keys, func(k ffmpeg.Artifact[string]) bool {
		return !k.Owned || k.Bytes != 16 || !strings.HasPrefix(k.Path, private)
	}) {
		t.Errorf("keys %+v", keys)
	}
	low := must(saved.Artifacts.Variant("low"))
	if len(slices.Collect(low.Segments())) == 0 {
		t.Error("the variant has no segments")
	}
	for f := range low.Files() {
		if f.Role == ffmpeg.RoleKey {
			t.Error("a key belongs to the variant")
		}
	}
	playlists := must(must(ffmpeg.NewHLSPlaylist(public, "master.m3u8")).All(func(r ffmpeg.PlaylistReference) (string, error) {
		if r.Kind == ffmpeg.ResourceKey && r.Target != "" {
			t.Errorf("a key resolved locally to %s", r.Target)
		}
		return r.Original, nil
	}))
	found := false
	for _, text := range playlists {
		found = found || strings.Contains(text, "https://keys.test/low/1")
	}
	if !found {
		t.Error("the rotated key URL is missing")
	}
}

func TestDASHAndHLSShareFragments(t *testing.T) {
	media, dir := source(t)
	result := must(media.DASH(0.5).Representation(ffmpeg.VideoRepresentation("picture", "pictures", "0:v:0", 170000).Width(64)).
		Representation(ffmpeg.AudioRepresentation("english", "sound", "0:a:0", 48000)).SharedHLS().Save(filepath.Join(dir, "movie.mpd")))
	demuxers := must(exec.Command(cmp.Or(os.Getenv("FFMPEG_BINARIES"), "ffmpeg"), "-v", "error", "-demuxers").Output())
	for line := range strings.Lines(string(demuxers)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[1] == "dash" {
			decode(t, result.Manifest)
		}
	}
	for name, fragments := range result.Representations {
		file := filepath.Join(dir, name+".mp4")
		var joined []byte
		for _, part := range fragments {
			joined = append(joined, must(os.ReadFile(part))...)
		}
		if err := os.WriteFile(file, joined, 0o600); err != nil {
			t.Fatal(err)
		}
		decode(t, file)
		if name == "picture" {
			if got := videoSize(t, file); got != [2]int{64, 36} {
				t.Errorf("picture = %v, want 64x36", got)
			}
		}
	}
	decode(t, result.HLSPlaylist)
	inventory := must(ffmpeg.OpenPresentation(result.HLSPlaylist))
	if _, err := inventory.SelectVariants("picture"); err != nil {
		t.Error(err)
	}
	for _, segment := range inventory.Files() {
		if segment.Kind != ffmpeg.ResourceSegment {
			continue
		}
		path := filepath.Join(filepath.Dir(result.HLSPlaylist), segment.ID)
		shared := false
		for _, paths := range result.Representations {
			shared = shared || slices.Contains(paths, path)
		}
		if !shared {
			t.Errorf("%s is not a DASH fragment", path)
		}
	}
	if got := result.AdaptationSets["pictures"]; !slices.Equal(got, []string{"picture"}) {
		t.Errorf("adaptation sets %v", result.AdaptationSets)
	}
}

func TestLiveWindowSurvivesASlowPublishCallback(t *testing.T) {
	media, dir := source(t)
	result := must(media.LiveHLS(0.4, 2).OnPublish(func(s *ffmpeg.LiveResult) error {
		if len(s.Segments) > 2 {
			t.Errorf("%d segments listed, want at most 2", len(s.Segments))
		}
		time.Sleep(1300 * time.Millisecond)
		return nil
	}).Run(filepath.Join(dir, "live")))
	if result.Status != ffmpeg.LiveCompleted || len(result.Segments) != 2 || result.PublishedSegments <= 2 {
		t.Errorf("status %s with %d listed of %d published segments", result.Status, len(result.Segments), result.PublishedSegments)
	}
}

func TestLiveWindowFinishesCancelsAndReconnects(t *testing.T) {
	media, dir := source(t)
	live := media.LiveHLS(0.4, 2)
	var previous []string
	live.Retry(1, 0, true).OnPublish(func(s *ffmpeg.LiveResult) error {
		if len(s.Segments) > 2 {
			t.Errorf("%d segments listed, want at most 2", len(s.Segments))
		}
		for _, p := range append(slices.Clone(previous), s.Segments...) {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("%s was removed while still listed: %v", p, err)
			}
		}
		previous = s.Segments
		if s.Attempts == 2 {
			live.Stop()
		}
		return nil
	})
	result := must(live.Run(filepath.Join(dir, "live")))
	if result.Status != ffmpeg.LiveCancelled || result.Attempts != 2 {
		t.Errorf("status %s after %d attempts, want Cancelled after 2", result.Status, result.Attempts)
	}
	text := string(must(os.ReadFile(result.Playlist)))
	if !strings.Contains(text, "#EXT-X-DISCONTINUITY\n") || strings.Contains(text, "#EXT-X-ENDLIST") {
		t.Errorf("cancelled playlist:\n%s", text)
	}
	finite := must(media.LiveHLS(0.4, 2).Run(filepath.Join(dir, "finite")))
	if finite.Status != ffmpeg.LiveCompleted || !strings.Contains(string(must(os.ReadFile(finite.Playlist))), "#EXT-X-ENDLIST") {
		t.Errorf("finite session ended %s", finite.Status)
	}
	if _, err := media.LiveHLS(0.4, 2).Run(filepath.Join(dir, "finite")); err == nil {
		t.Error("a non-empty destination was accepted")
	}
}
