package ffmpeg

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	json "encoding/json/v2"
)

const maxPlaylistBytes = 16 * 1024 * 1024

// ResourceKind is the role of a file referenced from an HLS playlist. The values match
// Laravel Rust's stored inventories.
type ResourceKind string

// The roles of files in an HLS presentation.
const (
	// ResourcePlaylist is a master or media playlist, referenced after #EXT-X-STREAM-INF
	// or by an #EXT-X-MEDIA URI.
	ResourcePlaylist ResourceKind = "Playlist"
	// ResourceSegment is a media segment listed after #EXTINF.
	ResourceSegment ResourceKind = "Segment"
	// ResourceInitialization is an fMP4 initialization file from #EXT-X-MAP.
	ResourceInitialization ResourceKind = "Initialization"
	// ResourceKey is an AES-128 key file from #EXT-X-KEY.
	ResourceKey ResourceKind = "Key"
)

// MediaResource is a file in a presentation's inventory.
type MediaResource struct {
	// ID is the path relative to the presentation root, with / separators.
	ID string
	// Kind is the role of the file in the presentation.
	Kind ResourceKind
}

// readPlaylist reads a local playlist of at most 16 MiB with normalized line endings.
func readPlaylist(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", ioError(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPlaylistBytes+1))
	if err != nil {
		return "", ioError(err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !utf8.ValidString(text) || len(text) > maxPlaylistBytes || !strings.HasPrefix(text, "#EXTM3U\n") ||
		strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
		return "", Invalid("Invalid or oversized HLS playlist")
	}
	return text, nil
}

// textLines splits text the way Rust's str::lines does: a final newline ends the last line
// instead of starting an empty one, and a trailing carriage return is dropped.
func textLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

type span struct{ start, end int }

// attributes parses an attribute list. Values can contain commas in quoted strings,
// especially CODECS.
func attributes(line string) (map[string]span, error) {
	bad := func() (map[string]span, error) { return nil, Invalid("Malformed HLS attribute list") }
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return bad()
	}
	at := colon + 1
	attrs := map[string]span{}
	for at < len(line) {
		start := at
		for at < len(line) && (('A' <= line[at] && line[at] <= 'Z') || ('0' <= line[at] && line[at] <= '9') || line[at] == '-') {
			at++
		}
		if at == start || at >= len(line) || line[at] != '=' {
			return bad()
		}
		key := line[start:at]
		at++
		start = at
		if at < len(line) && line[at] == '"' {
			at++
			for at < len(line) && line[at] != '"' {
				at++
			}
			if at == len(line) {
				return bad()
			}
			at++
		} else {
			for at < len(line) && line[at] != ',' {
				at++
			}
		}
		if _, dup := attrs[key]; at == start || dup {
			return bad()
		}
		attrs[key] = span{start, at}
		if at == len(line) {
			break
		}
		if line[at] != ',' || at+1 == len(line) {
			return bad()
		}
		at++
	}
	return attrs, nil
}

// attribute returns one attribute value without its quotes.
func attribute(line, key string) (string, bool, error) {
	attrs, err := attributes(line)
	if err != nil {
		return "", false, err
	}
	s, ok := attrs[key]
	if !ok {
		return "", false, nil
	}
	return strings.Trim(line[s.start:s.end], `"`), true, nil
}

// rewrite replaces every resource URI of a playlist with the value change returns.
func rewrite(text string, change func(kind ResourceKind, raw string) (string, error)) (string, error) {
	lines := textLines(text)
	if len(lines) == 0 || lines[0] != "#EXTM3U" {
		return "", Invalid("Invalid HLS header")
	}
	var out strings.Builder
	var pending ResourceKind
	for _, line := range lines {
		if strings.ContainsFunc(line, unicode.IsControl) {
			return "", Invalid("Invalid control character in HLS playlist")
		}
		var ref *span
		var kind ResourceKind
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:") || strings.HasPrefix(line, "#EXTINF:"):
			if pending != "" {
				return "", Invalid("Missing HLS resource URI")
			}
			pending = ResourcePlaylist
			if strings.HasPrefix(line, "#EXTINF:") {
				pending = ResourceSegment
			}
		case strings.HasPrefix(line, "#EXT-X-KEY:") || strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs, err := attributes(line)
			if err != nil {
				return "", err
			}
			kind = ResourcePlaylist
			if strings.HasPrefix(line, "#EXT-X-KEY:") {
				kind = ResourceKey
			} else if strings.HasPrefix(line, "#EXT-X-MAP:") {
				kind = ResourceInitialization
			}
			method, hasMethod := attrs["METHOD"]
			unencrypted := kind == ResourceKey && hasMethod && line[method.start:method.end] == "NONE"
			if kind == ResourceKey && !hasMethod {
				return "", Invalid("Missing HLS key method")
			}
			r, ok := attrs["URI"]
			switch {
			case ok && !unencrypted && line[r.start] == '"' && line[r.end-1] == '"' && r.end-r.start > 2:
				ref = &span{r.start + 1, r.end - 1}
			case !ok && (unencrypted || kind == ResourcePlaylist):
			default:
				return "", Invalid("Invalid HLS resource URI")
			}
		case line != "" && !strings.HasPrefix(line, "#"):
			if pending == "" {
				return "", Invalid("Orphan HLS resource URI")
			}
			kind, pending = pending, ""
			ref = &span{0, len(line)}
		case strings.HasPrefix(line, "#EXT") && strings.Contains(line, "URI="):
			return "", Invalid("Unsupported HLS resource directive")
		}
		if ref != nil {
			raw := line[ref.start:ref.end]
			if !validURIText(raw) {
				return "", Invalid("Invalid original HLS URI")
			}
			value, err := change(kind, raw)
			if err != nil {
				return "", err
			}
			if !validURIText(value) {
				return "", Invalid("Invalid rewritten HLS URI")
			}
			out.WriteString(line[:ref.start])
			out.WriteString(value)
			out.WriteString(line[ref.end:])
		} else {
			out.WriteString(line)
		}
		out.WriteByte('\n')
		if out.Len() > maxPlaylistBytes {
			return "", Invalid("Oversized HLS playlist")
		}
	}
	if pending != "" {
		return "", Invalid("Missing HLS resource URI")
	}
	return out.String(), nil
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func validURIText(value string) bool {
	if value == "" || strings.HasPrefix(value, "//") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || r == '"' || r == '\\' || r == '#'
	}) {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && (i+2 >= len(value) || !isHex(value[i+1]) || !isHex(value[i+2])) {
			return false
		}
	}
	head, _, _ := strings.Cut(value, "/")
	head, _, _ = strings.Cut(head, "?")
	if strings.Contains(head, ":") {
		u, err := url.Parse(value)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	}
	return true
}

func decodedPath(uri string) (string, error) {
	if !validURIText(uri) || strings.HasPrefix(uri, "/") || strings.ContainsAny(uri, ":?#") {
		return "", Invalid("Expected a local HLS URI")
	}
	var decoded []byte
	for i := 0; i < len(uri); i++ {
		c := uri[i]
		if c == '%' {
			n, _ := strconv.ParseUint(uri[i+1:i+3], 16, 8)
			if n == '/' || n == '\\' {
				return "", Invalid("Encoded path separator in HLS URI")
			}
			c = byte(n)
			i += 2
		}
		decoded = append(decoded, c)
	}
	if !utf8.Valid(decoded) {
		return "", Invalid("HLS references must be UTF-8")
	}
	if strings.ContainsFunc(string(decoded), func(r rune) bool { return unicode.IsControl(r) || r == '\\' || r == ':' }) {
		return "", Invalid("Invalid HLS path")
	}
	return string(decoded), nil
}

// uriEscape percent-encodes a slash-separated path for a playlist.
func uriEscape(p string) string {
	var b strings.Builder
	for _, c := range []byte(p) {
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') || strings.IndexByte("/_.-~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// resolve turns a URI in the playlist source into a presentation-relative ID.
func resolve(source, raw string) (string, error) {
	decoded, err := decodedPath(raw)
	if err != nil {
		return "", err
	}
	var parts []string
	if dir := path.Dir(source); dir != "." {
		parts = strings.Split(dir, "/")
	}
	for _, piece := range strings.Split(decoded, "/") {
		switch piece {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return "", Invalid("HLS reference escapes the presentation")
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, piece)
		}
	}
	if len(parts) == 0 {
		return "", Invalid("Invalid HLS reference")
	}
	return strings.Join(parts, "/"), nil
}

func plainID(id string) bool {
	if id == "" {
		return false
	}
	for piece := range strings.SplitSeq(id, "/") {
		if piece == "" || piece == "." || piece == ".." {
			return false
		}
	}
	return true
}

// confined returns the path of a regular file below root, refusing symlinks and escapes.
func confined(root, id string) (string, error) {
	if !plainID(id) {
		return "", Invalid("Invalid inventory resource ID")
	}
	p := filepath.Join(root, filepath.FromSlash(id))
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", ioError(err)
	}
	if info, err := os.Stat(real); real != p || err != nil || !info.Mode().IsRegular() {
		return "", Invalid("Resource escapes the presentation")
	}
	return p, nil
}

func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(cmp.Or(dir, "."))
	if err != nil {
		return "", ioError(err)
	}
	real, err := filepath.EvalSymlinks(abs)
	return real, ioError(err)
}

// Presentation is the inventory of an HLS presentation: its entry playlist and every
// playlist, segment, initialization file and key it reaches below one storage root. It
// reads and serves only files in that inventory.
type Presentation struct {
	ownsEntry      bool
	root           string
	entry          string
	files          map[string]ResourceKind
	selectedMaster *string
}

type presentationInventory struct {
	Entry          string                  `json:"entry"`
	Files          map[string]ResourceKind `json:"files"`
	SelectedMaster *string                 `json:"selected_master"`
}

// OpenPresentation indexes a trusted local playlist and the files it reaches. The
// playlist's directory is the storage root.
func OpenPresentation(playlist string) (*Presentation, error) {
	entry := filepath.Base(playlist)
	if entry == "." || entry == string(filepath.Separator) {
		return nil, Invalid("Missing playlist name")
	}
	root, err := canonicalDir(filepath.Dir(playlist))
	if err != nil {
		return nil, err
	}
	return scan(root, entry, nil, nil)
}

func scan(root, entry string, selected *string, allowed map[string]ResourceKind) (*Presentation, error) {
	if allowed != nil && allowed[entry] != ResourcePlaylist {
		return nil, Invalid("Unknown inventory entry")
	}
	files := map[string]ResourceKind{entry: ResourcePlaylist}
	pending := []string{entry}
	total, count := 0, 0
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		count++
		file, err := confined(root, id)
		if err != nil {
			return nil, err
		}
		var input string
		if id == entry && selected != nil {
			input = *selected
		} else if input, err = readPlaylist(file); err != nil {
			return nil, err
		}
		total += len(input)
		if count > 1024 || total > maxPlaylistBytes {
			return nil, Invalid("HLS inventory limit exceeded")
		}
		_, err = rewrite(input, func(kind ResourceKind, raw string) (string, error) {
			child, err := resolve(id, raw)
			if err != nil {
				return "", err
			}
			if allowed != nil && allowed[child] != kind {
				return "", Invalid("Playlist references an unowned resource")
			}
			if previous, seen := files[child]; seen {
				if previous != kind {
					return "", Invalid("HLS resource has conflicting roles")
				}
				return raw, nil
			}
			files[child] = kind
			if kind == ResourcePlaylist {
				pending = append(pending, child)
				return raw, nil
			}
			p, err := confined(root, child)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(p)
			if err != nil {
				return "", ioError(err)
			}
			if info.Size() == 0 || (kind == ResourceKey && info.Size() != 16) {
				return "", Invalid("Invalid HLS artifact length")
			}
			return raw, nil
		})
		if err != nil {
			return nil, err
		}
	}
	return &Presentation{root: root, entry: entry, files: files, selectedMaster: selected}, nil
}

// Entry returns the path of the entry playlist relative to the storage root.
func (p *Presentation) Entry() string { return p.entry }

// Root returns the canonical storage root.
func (p *Presentation) Root() string { return p.root }

// Files returns every file in the inventory, including the entry playlist, sorted by path.
func (p *Presentation) Files() []MediaResource {
	var out []MediaResource
	for _, id := range slices.Sorted(maps.Keys(p.files)) {
		out = append(out, MediaResource{id, p.files[id]})
	}
	return out
}

// Artifacts describes every file of the presentation. A reopened presentation borrows all
// files; a merged presentation owns its new master.
func (p *Presentation) Artifacts() (ArtifactInventory[string], error) {
	return mapArtifacts(p, func(id string, _ ResourceKind) (string, uint64, bool, error) {
		file, err := confined(p.root, id)
		if err != nil {
			return "", 0, false, err
		}
		info, err := os.Stat(file)
		if err != nil {
			return "", 0, false, ioError(err)
		}
		return file, uint64(info.Size()), p.ownsEntry && id == p.entry, nil
	})
}

func mapArtifacts[P any](p *Presentation, locate func(id string, kind ResourceKind) (P, uint64, bool, error)) (ArtifactInventory[P], error) {
	membership := map[string][]HLSGroup{}
	master, err := p.text(p.entry)
	if err != nil {
		return nil, err
	}
	var variant string
	hasVariant := false
	masterLines := textLines(master)
	for _, line := range masterLines {
		var rootID string
		var group HLSGroup
		found := false
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			variant, hasVariant = line, true
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			kind, okKind, err := attribute(line, "TYPE")
			if err != nil {
				return nil, err
			}
			groupID, okGroup, _ := attribute(line, "GROUP-ID")
			name, okName, _ := attribute(line, "NAME")
			uri, okURI, _ := attribute(line, "URI")
			if okKind && okGroup && okName && okURI && (kind == "AUDIO" || kind == "SUBTITLES") {
				if rootID, err = resolve(p.entry, uri); err != nil {
					return nil, err
				}
				group, found = HLSGroup{Kind: GroupAudio, Group: groupID, Name: name}, true
				if kind == "SUBTITLES" {
					group.Kind = GroupSubtitles
				}
			}
		case line != "" && !strings.HasPrefix(line, "#") && hasVariant:
			hasVariant = false
			if rootID, err = resolve(p.entry, line); err != nil {
				return nil, err
			}
			stem := strings.TrimSuffix(path.Base(rootID), path.Ext(rootID))
			name, ok, err := attribute(variant, "STABLE-VARIANT-ID")
			if err != nil {
				return nil, err
			}
			if !ok {
				name = stem
			}
			group, found = VariantGroup(name), true
		}
		if !found {
			continue
		}
		pending := []string{rootID}
		visited := map[string]bool{}
		for len(pending) > 0 {
			id := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if visited[id] {
				continue
			}
			visited[id] = true
			membership[id] = append(membership[id], group)
			text, err := p.text(id)
			if err != nil {
				return nil, err
			}
			_, err = rewrite(text, func(kind ResourceKind, raw string) (string, error) {
				child, err := resolve(id, raw)
				if err != nil {
					return "", err
				}
				if p.files[child] != kind {
					return "", Invalid("HLS inventory no longer matches playlist")
				}
				if kind == ResourcePlaylist {
					pending = append(pending, child)
				} else if kind != ResourceKey && !visited[child] {
					visited[child] = true
					membership[child] = append(membership[child], group)
				}
				return raw, nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	isMaster := slices.ContainsFunc(masterLines, func(l string) bool { return strings.HasPrefix(l, "#EXT-X-STREAM-INF:") })
	ids := append([]string{p.entry}, slices.DeleteFunc(slices.Sorted(maps.Keys(p.files)), func(id string) bool { return id == p.entry })...)
	inventory := make(ArtifactInventory[P], 0, len(ids))
	for _, id := range ids {
		kind := p.files[id]
		role := map[ResourceKind]ArtifactRole{ResourcePlaylist: RolePlaylist, ResourceSegment: RoleSegment,
			ResourceInitialization: RoleInitialization, ResourceKey: RoleKey}[kind]
		if kind == ResourcePlaylist && id == p.entry && isMaster {
			role = RoleMasterPlaylist
		}
		location, bytes, owned, err := locate(id, kind)
		if err != nil {
			return nil, err
		}
		inventory = append(inventory, Artifact[P]{Path: location, Bytes: bytes, Role: role, Owned: owned, Groups: membership[id]})
	}
	return inventory, nil
}

// Inventory serializes the entry, the file list and any variant selection as JSON, which
// [PresentationFromInventory] restores.
func (p *Presentation) Inventory() (string, error) {
	data, err := json.Marshal(presentationInventory{p.entry, p.files, p.selectedMaster}, json.Deterministic(true))
	if err != nil {
		return "", &Error{Kind: ErrJSON, Err: err}
	}
	return string(data), nil
}

// PresentationFromInventory restores a trusted saved inventory below root. Its paths are
// checked again on every read.
func PresentationFromInventory(root, data string) (*Presentation, error) {
	var inv presentationInventory
	if err := json.Unmarshal([]byte(data), &inv); err != nil {
		return nil, &Error{Kind: ErrJSON, Err: err}
	}
	dir, err := canonicalDir(root)
	if err != nil {
		return nil, err
	}
	p, err := scan(dir, inv.Entry, inv.SelectedMaster, inv.Files)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(p.files, inv.Files) {
		return nil, Invalid("Saved HLS inventory no longer matches the presentation")
	}
	return p, nil
}

func (p *Presentation) text(id string) (string, error) {
	if p.files[id] != ResourcePlaylist {
		return "", Invalid("Unknown playlist")
	}
	if id == p.entry && p.selectedMaster != nil {
		return *p.selectedMaster, nil
	}
	file, err := confined(p.root, id)
	if err != nil {
		return "", err
	}
	return readPlaylist(file)
}

// Render renders the playlist id, replacing each referenced URI with the value url returns
// for that resource. It fails for an unknown playlist or a reference outside the inventory.
func (p *Presentation) Render(id string, url func(MediaResource) (string, error)) (string, error) {
	text, err := p.text(id)
	if err != nil {
		return "", err
	}
	return renderPlaylist(id, text, p.files, url)
}

// SelectVariants keeps the named variants, matched by STABLE-VARIANT-ID or playlist file
// stem, the rendition groups they reference and the files those reach.
func (p *Presentation) SelectVariants(names ...string) (*Presentation, error) {
	wanted := map[string]bool{}
	for _, n := range names {
		wanted[n] = true
	}
	if len(wanted) == 0 || len(wanted) != len(names) {
		return nil, Invalid("Select distinct, nonempty HLS variants")
	}
	text, err := p.text(p.entry)
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	groups := map[[2]string]bool{}
	var selected []string
	tag, tagged := "", false
	for _, line := range textLines(text) {
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			tag, tagged = line, true
		case tagged && line != "" && !strings.HasPrefix(line, "#"):
			tagged = false
			id, err := resolve(p.entry, line)
			if err != nil {
				return nil, err
			}
			name, ok, err := attribute(tag, "STABLE-VARIANT-ID")
			if err != nil {
				return nil, err
			}
			if !ok {
				name = strings.TrimSuffix(path.Base(id), path.Ext(id))
			}
			if wanted[name] {
				found[name] = true
				for _, key := range []string{"AUDIO", "SUBTITLES"} {
					if group, ok, _ := attribute(tag, key); ok {
						groups[[2]string{key, group}] = true
					}
				}
				selected = append(selected, tag, line)
			}
		default:
			selected = append(selected, line)
		}
	}
	if len(found) != len(wanted) {
		return nil, Invalid("Unknown HLS variant")
	}
	var filtered strings.Builder
	for _, line := range selected {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			kind, _, err := attribute(line, "TYPE")
			if err != nil {
				return nil, err
			}
			group, _, _ := attribute(line, "GROUP-ID")
			if !groups[[2]string{kind, group}] {
				continue
			}
		}
		filtered.WriteString(line)
		filtered.WriteByte('\n')
	}
	return scan(p.root, p.entry, new(filtered.String()), p.files)
}

// PlaybackResponse is an HTTP response produced by [Presentation.Serve].
type PlaybackResponse struct {
	// Status is 200, 206 for a byte range, 403 when authorization fails, 404 for a resource
	// outside the inventory and 416 for an unsatisfiable range.
	Status int
	// ContentType is application/vnd.apple.mpegurl for playlists, or video/mp2t, video/mp4,
	// text/vtt or application/octet-stream by file extension.
	ContentType string
	// CacheControl is always private, no-store.
	CacheControl string
	// ContentLength is the body length in bytes.
	ContentLength uint64
	// ContentRange is the Content-Range value of a 206 or 416 response, such as
	// bytes 0-99/1000 or bytes */1000, and empty otherwise.
	ContentRange string
	// Playlist holds the rendered playlist of a playlist response.
	Playlist string
	// Body is the response body. Close it when the response isn't sent with Send.
	Body io.ReadCloser
}

func emptyResponse(status int) *PlaybackResponse {
	return &PlaybackResponse{Status: status, ContentType: "application/octet-stream", CacheControl: "private, no-store", Body: http.NoBody}
}

// Send writes the headers and body to w and closes the body.
func (r *PlaybackResponse) Send(w http.ResponseWriter) error {
	defer r.Body.Close()
	h := w.Header()
	h.Set("Content-Type", r.ContentType)
	h.Set("Cache-Control", r.CacheControl)
	h.Set("Content-Length", strconv.FormatUint(r.ContentLength, 10))
	if r.ContentRange != "" {
		h.Set("Content-Range", r.ContentRange)
	}
	w.WriteHeader(r.Status)
	_, err := io.Copy(w, r.Body)
	return err
}

// Serve authorizes a resource request, rewrites playlist links with url and serves a single
// HTTP byte range. An empty id serves the entry playlist, and an empty rangeHeader serves the
// whole file.
func (p *Presentation) Serve(id, rangeHeader string, authorize func(MediaResource) bool, url func(MediaResource) (string, error)) (*PlaybackResponse, error) {
	id = cmp.Or(id, p.entry)
	kind, ok := p.files[id]
	if !ok {
		return emptyResponse(404), nil
	}
	if !authorize(MediaResource{id, kind}) {
		return emptyResponse(403), nil
	}
	if kind == ResourcePlaylist {
		text, err := p.Render(id, url)
		if err != nil {
			return nil, err
		}
		return &PlaybackResponse{Status: 200, ContentType: "application/vnd.apple.mpegurl", CacheControl: "private, no-store",
			ContentLength: uint64(len(text)), Playlist: text, Body: io.NopCloser(strings.NewReader(text))}, nil
	}
	file, err := confined(p.root, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, ioError(err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, ioError(err)
	}
	size := uint64(info.Size())
	start, end := uint64(0), size
	if rangeHeader != "" {
		var ok bool
		if start, end, ok = byteRange(rangeHeader, size); !ok {
			f.Close()
			response := emptyResponse(416)
			response.ContentRange = fmt.Sprintf("bytes */%d", size)
			return response, nil
		}
	}
	if _, err := f.Seek(int64(start), io.SeekStart); err != nil {
		f.Close()
		return nil, ioError(err)
	}
	mime := map[string]string{".ts": "video/mp2t", ".vtt": "text/vtt", ".mp4": "video/mp4", ".m4s": "video/mp4"}[path.Ext(id)]
	response := &PlaybackResponse{Status: 200, ContentType: cmp.Or(mime, "application/octet-stream"), CacheControl: "private, no-store",
		ContentLength: end - start, Body: struct {
			io.Reader
			io.Closer
		}{io.LimitReader(f, int64(end-start)), f}}
	if rangeHeader != "" {
		response.Status = 206
		response.ContentRange = fmt.Sprintf("bytes %d-%d/%d", start, end-1, size)
	}
	return response, nil
}

func renderPlaylist(id, text string, files map[string]ResourceKind, url func(MediaResource) (string, error)) (string, error) {
	if files[id] != ResourcePlaylist {
		return "", Invalid("Unknown playlist")
	}
	return rewrite(text, func(kind ResourceKind, raw string) (string, error) {
		target, err := resolve(id, raw)
		if err != nil {
			return "", err
		}
		if files[target] != kind {
			return "", Invalid("Playlist references an unowned resource")
		}
		return url(MediaResource{target, kind})
	})
}

// allDigits accepts an empty string, unlike digits.
func allDigits(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}

// byteRange parses a single bytes= range into a half-open interval of a file of size bytes.
func byteRange(text string, size uint64) (uint64, uint64, bool) {
	spec, ok := strings.CutPrefix(text, "bytes=")
	if !ok {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok || size == 0 || !allDigits(a) || !allDigits(b) {
		return 0, 0, false
	}
	if a == "" {
		n, err := strconv.ParseUint(b, 10, 64)
		if err != nil || n == 0 {
			return 0, 0, false
		}
		return size - min(n, size), size, true
	}
	start, err := strconv.ParseUint(a, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	end := size
	if b != "" {
		last, err := strconv.ParseUint(b, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		end = min(size, last+1)
		if last == ^uint64(0) {
			end = size
		}
	}
	return start, end, start < end
}

func prefixURIs(text, prefix string) (string, error) {
	return rewrite(text, func(_ ResourceKind, raw string) (string, error) { return prefix + "/" + raw, nil })
}

// NamedPresentation pairs a presentation with the alias that [MergeHLS] prefixes to its
// rendition groups and variant names.
type NamedPresentation struct {
	// Alias is a name of ASCII letters, digits, _ and -, distinct among the inputs.
	Alias string
	// Presentation is a completed VOD presentation below the merge target's directory.
	Presentation *Presentation
}

// MergeHLS composes completed local presentations beneath a common directory into one
// master at target, which must not exist. Only the new master is written.
func MergeHLS(target string, inputs ...NamedPresentation) (*Presentation, error) {
	return merge(inputs, target, true)
}

func mergeHLSParts(target string, inputs ...NamedPresentation) (*Presentation, error) {
	return merge(inputs, target, false)
}

func merge(inputs []NamedPresentation, target string, aliasVariants bool) (*Presentation, error) {
	parent, err := canonicalDir(filepath.Dir(target))
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(target); len(inputs) < 2 || err == nil {
		return nil, Invalid("Merge needs two presentations and a fresh destination")
	}
	var body strings.Builder
	version := 3
	aliases, stableIDs, paths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var baseline []float64
	baselineFMP4, haveBaseline := false, false
	for _, input := range inputs {
		alias, p := input.Alias, input.Presentation
		if !nameOK(alias) || aliases[alias] {
			return nil, Invalid("Merge aliases must be distinct simple names")
		}
		aliases[alias] = true
		raw, err := p.text(p.entry)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(raw, "#EXT-X-STREAM-INF:") {
			return nil, Invalid("Merge input requires an adaptive master")
		}
		for _, r := range p.Files() {
			file, err := confined(p.root, r.ID)
			if err != nil {
				return nil, err
			}
			if paths[file] {
				return nil, Invalid("Composed inputs have overlapping inventories")
			}
			paths[file] = true
			if r.Kind == ResourcePlaylist && r.ID != p.entry {
				text, err := p.text(r.ID)
				if err != nil {
					return nil, err
				}
				if !strings.Contains(text, "#EXT-X-ENDLIST") || !strings.Contains(text, "#EXT-X-PLAYLIST-TYPE:VOD") {
					return nil, Invalid("Merge needs completed VOD playlists")
				}
			}
		}
		rewritten, err := p.Render(p.entry, func(r MediaResource) (string, error) {
			file, err := confined(p.root, r.ID)
			if err != nil {
				return "", err
			}
			if !within(file, parent) || file == parent {
				return "", Invalid("Merge inputs must be below the destination directory")
			}
			rel, _ := filepath.Rel(parent, file)
			return uriEscape(filepath.ToSlash(rel)), nil
		})
		if err != nil {
			return nil, err
		}
		variant := false
		for _, line := range textLines(rewritten) {
			if v, ok := strings.CutPrefix(line, "#EXT-X-VERSION:"); ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					return nil, Invalid("Invalid HLS version")
				}
				version = max(version, n)
				continue
			}
			if line == "#EXTM3U" || line == "" {
				continue
			}
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				variant = true
			}
			if variant && !strings.HasPrefix(line, "#") {
				variant = false
				decoded, err := decodedPath(line)
				if err != nil {
					return nil, err
				}
				media, err := readPlaylist(filepath.Join(parent, filepath.FromSlash(decoded)))
				if err != nil {
					return nil, err
				}
				var ends []float64
				end := 0.0
				for _, l := range textLines(media) {
					info, ok := strings.CutPrefix(l, "#EXTINF:")
					if !ok {
						continue
					}
					value, _, _ := strings.Cut(info, ",")
					length, err := strconv.ParseFloat(value, 64)
					if err != nil {
						return nil, Invalid("Invalid HLS segment timeline")
					}
					if !finite(length) || length <= 0 {
						return nil, Invalid("Invalid HLS segment duration")
					}
					end += length
					ends = append(ends, end)
				}
				fragmented := strings.Contains(media, "#EXT-X-MAP:")
				if len(ends) == 0 {
					return nil, Invalid("Merge variant has no media")
				}
				if haveBaseline {
					differs := fragmented != baselineFMP4 || len(ends) != len(baseline)
					for i := 0; !differs && i < len(ends); i++ {
						differs = math.Abs(ends[i]-baseline[i]) > 0.12
					}
					if differs {
						return nil, Invalid("Merge variant grids differ")
					}
				} else {
					baseline, baselineFMP4, haveBaseline = ends, fragmented, true
				}
			}
			if strings.HasPrefix(line, "#EXT-X-MEDIA:") || strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				for _, key := range []string{"GROUP-ID", "AUDIO", "SUBTITLES"} {
					attrs, err := attributes(line)
					if err != nil {
						return nil, err
					}
					if r, ok := attrs[key]; ok {
						line = line[:r.start+1] + alias + "-" + line[r.start+1:]
					}
				}
			}
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				attrs, err := attributes(line)
				if err != nil {
					return nil, err
				}
				if r, ok := attrs["STABLE-VARIANT-ID"]; ok {
					if aliasVariants {
						line = line[:r.start+1] + alias + "-" + line[r.start+1:]
					}
					id, _, _ := attribute(line, "STABLE-VARIANT-ID")
					if stableIDs[id] {
						return nil, Invalid("Duplicate composed variant name")
					}
					stableIDs[id] = true
				}
			}
			body.WriteString(line)
			body.WriteByte('\n')
		}
	}
	out, err := os.CreateTemp(parent, ".tmp")
	if err != nil {
		return nil, ioError(err)
	}
	defer os.Remove(out.Name())
	_, err = fmt.Fprintf(out, "#EXTM3U\n#EXT-X-VERSION:%d\n%s", version, body.String())
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, ioError(err)
	}
	// Check the resources again before the final visible write.
	if _, err := OpenPresentation(out.Name()); err != nil {
		return nil, err
	}
	if err := os.Link(out.Name(), target); err != nil {
		return nil, ioError(err)
	}
	merged, err := OpenPresentation(target)
	if err != nil {
		return nil, err
	}
	merged.ownsEntry = true
	return merged, nil
}

// streamAttributes returns the attributes of an #EXT-X-STREAM-INF list without the
// bandwidths, sorted by name.
func streamAttributes(list string) ([]string, error) {
	line := "#EXT-X-STREAM-INF:" + list
	attrs, err := attributes(line)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(attrs)) {
		if key != "BANDWIDTH" && key != "AVERAGE-BANDWIDTH" {
			out = append(out, key+"="+line[attrs[key].start:attrs[key].end])
		}
	}
	return out, nil
}

// PlaylistReference is the original URI context given to an [HLSPlaylist] resolver.
type PlaylistReference struct {
	// Kind is the role of the referenced resource.
	Kind ResourceKind
	// Source is the storage-relative path of the playlist containing the reference.
	Source string
	// Original is the URI exactly as written in the playlist.
	Original string
	// Target is the storage-relative target of a local URI, and empty for an external one.
	Target string
}

// HLSPlaylist reopens existing playlists without loading the media, keys or externally
// hosted playlists.
type HLSPlaylist struct {
	root, entry string
}

// NewHLSPlaylist points at the playlist key, a relative .m3u8 path below the root
// directory. Nothing is read until rendering.
func NewHLSPlaylist(root, key string) (*HLSPlaylist, error) {
	dir, err := canonicalDir(root)
	if err != nil {
		return nil, err
	}
	if path.Ext(key) != ".m3u8" || !plainID(key) {
		return nil, Invalid("Expected a storage-relative playlist key")
	}
	return &HLSPlaylist{dir, key}, nil
}

// Get renders the playlist, replacing each URI with the value the resolver returns. Child
// playlists aren't read.
func (h *HLSPlaylist) Get(resolver func(PlaylistReference) (string, error)) (string, error) {
	all, err := h.walk(false, resolver)
	if err != nil {
		return "", err
	}
	return all[h.entry], nil
}

// All renders the playlist and every local child playlist it reaches, keyed by
// storage-relative path. External playlists aren't followed. It fails beyond 1,024
// playlists or 16 MiB of input or output.
func (h *HLSPlaylist) All(resolver func(PlaylistReference) (string, error)) (map[string]string, error) {
	return h.walk(true, resolver)
}

func (h *HLSPlaylist) walk(recurse bool, resolver func(PlaylistReference) (string, error)) (map[string]string, error) {
	pending := []string{h.entry}
	visited := map[string]bool{h.entry: true}
	all := map[string]string{}
	inputBytes, outputBytes := 0, 0
	for len(pending) > 0 {
		source := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		file, err := confined(h.root, source)
		if err != nil {
			return nil, err
		}
		input, err := readPlaylist(file)
		if err != nil {
			return nil, err
		}
		if inputBytes += len(input); inputBytes > maxPlaylistBytes {
			return nil, Invalid("HLS collection exceeds its input limit")
		}
		out, err := rewrite(input, func(kind ResourceKind, original string) (string, error) {
			local, _, _ := strings.Cut(original, "?")
			var target string
			if u, err := url.Parse(original); !strings.HasPrefix(local, "/") && (err != nil || u.Scheme == "") {
				if target, err = resolve(source, local); err != nil {
					return "", err
				}
			}
			if recurse && kind == ResourcePlaylist && target != "" && !visited[target] {
				visited[target] = true
				if len(visited) > 1024 {
					return "", Invalid("Too many nested playlists")
				}
				pending = append(pending, target)
			}
			return resolver(PlaylistReference{kind, source, original, target})
		})
		if err != nil {
			return nil, err
		}
		if outputBytes += len(out); outputBytes > maxPlaylistBytes {
			return nil, Invalid("HLS collection exceeds its output limit")
		}
		all[source] = out
	}
	return all, nil
}

// DeleteAllFiles asks approve about every file of the original inventory, then removes them
// all. Nothing is removed when approve declines any file or the playlists reference
// external resources.
func (h *HLSPlaylist) DeleteAllFiles(approve func(id string) (bool, error)) error {
	paths := map[string]bool{h.entry: true}
	if _, err := h.All(func(r PlaylistReference) (string, error) {
		if r.Target == "" {
			return "", Invalid("Cannot delete externally referenced HLS resources")
		}
		paths[r.Target] = true
		return r.Original, nil
	}); err != nil {
		return err
	}
	var approved []string
	for _, id := range slices.Sorted(maps.Keys(paths)) {
		ok, err := approve(id)
		if err != nil {
			return err
		}
		if !ok {
			return Invalid("HLS deletion declined")
		}
		file, err := confined(h.root, id)
		if err != nil {
			return err
		}
		approved = append(approved, file)
	}
	for _, file := range approved {
		if err := os.Remove(file); err != nil {
			return ioError(err)
		}
	}
	return nil
}

// relativeURL returns the escaped URI of target relative to the playlist source.
func relativeURL(source, target string) string {
	var from []string
	if dir := path.Dir(source); dir != "." {
		from = strings.Split(dir, "/")
	}
	to := strings.Split(target, "/")
	shared := 0
	for shared < len(from) && shared < len(to) && from[shared] == to[shared] {
		shared++
	}
	parts := slices.Repeat([]string{".."}, len(from)-shared)
	return uriEscape(strings.Join(append(parts, to[shared:]...), "/"))
}

// nameOK accepts ASCII letters, digits, _ and -, starting with a letter or digit.
func nameOK(name string) bool {
	return matches(`^[A-Za-z0-9][A-Za-z0-9_-]*$`, name)
}
