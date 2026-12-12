package ffmpeg

import (
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	dashInit    = "init-$RepresentationID$.mp4"
	dashSegment = "segment-$RepresentationID$-$Number%06d$.m4s"
)

// DASHRepresentation is one DASH representation: a single mapped stream encoded at its own
// bitrate and placed in a named adaptation set. Create one with [VideoRepresentation] or
// [AudioRepresentation].
type DASHRepresentation struct {
	settings      Track
	name          string
	set           string
	spec          string
	codec         string
	bitrate       int
	width, height *int
	filters       []string
	video         bool
}

// VideoRepresentation creates a video representation of the stream map, such as 0:v:0,
// encoded with libx264 at bitrate bits per second. The name keys
// [DASHResult.Representations] and is the shared HLS variant's STABLE-VARIANT-ID.
// Representations that share an adaptation set name form one set.
func VideoRepresentation(name, adaptationSet, spec string, bitrate int) *DASHRepresentation {
	return &DASHRepresentation{name: name, set: adaptationSet, spec: spec, codec: "libx264", bitrate: bitrate, video: true}
}

// AudioRepresentation creates an audio representation of the stream map, such as 0:a:0,
// encoded with aac at bitrate bits per second.
func AudioRepresentation(name, adaptationSet, spec string, bitrate int) *DASHRepresentation {
	r := VideoRepresentation(name, adaptationSet, spec, bitrate)
	r.codec, r.video = "aac", false
	return r
}

// Codec sets the FFmpeg encoder.
func (r *DASHRepresentation) Codec(codec string) *DASHRepresentation { r.codec = codec; return r }

// Settings sets extra encoder settings. A codec or bitrate set here overrides Codec and the
// target bitrate, and a CRF replaces the target bitrate.
func (r *DASHRepresentation) Settings(settings *Track) *DASHRepresentation {
	r.settings = settings.clone()
	return r
}

// Filter appends a filter expression for this stream, applied before any scaling.
func (r *DASHRepresentation) Filter(expression string) *DASHRepresentation {
	r.filters = append(r.filters, expression)
	return r
}

// Width scales the video to width pixels. Without a height, the height keeps the aspect
// ratio, rounded to an even number.
func (r *DASHRepresentation) Width(width int) *DASHRepresentation { r.width = &width; return r }

// Height scales the video to height pixels. Without a width, the width keeps the aspect
// ratio, rounded to an even number.
func (r *DASHRepresentation) Height(height int) *DASHRepresentation { r.height = &height; return r }

// Resize scales the video to exactly width by height pixels.
func (r *DASHRepresentation) Resize(width, height int) *DASHRepresentation {
	return r.Width(width).Height(height)
}

// DASHResult holds the files and structure of a published DASH export.
type DASHResult struct {
	// Files lists every published file, starting with the manifest.
	Files *ExportResult
	// Manifest is the path of the published MPD, the target passed to [DASHExport.Save].
	Manifest string
	// HLSPlaylist is the path of the shared HLS master playlist when
	// [DASHExport.SharedHLS] is on, and empty otherwise.
	HLSPlaylist string
	// Representations holds the published initialization file and segments of each
	// representation, keyed by representation name.
	Representations map[string][]string
	// AdaptationSets holds the representation names in each adaptation set, keyed by set
	// name, in the order they were added.
	AdaptationSets map[string][]string
}

// DASHExport builds a finite, clear DASH export with fragmented MP4 segments. [Media.DASH]
// creates it.
type DASHExport struct {
	media   *Media
	inputs  []*Media
	seconds float64
	reps    []*DASHRepresentation
	shared  bool
	clip    *[2]float64
}

// DASH starts a finite DASH export with the given segment duration in seconds, passed to
// FFmpeg as -seg_duration. Saving accepts 0.1 to 3,600 seconds.
func (m *Media) DASH(segmentSeconds float64) *DASHExport {
	return &DASHExport{media: m, seconds: segmentSeconds}
}

// AddInput adds another input. The first added input is index 1 in representation maps.
func (d *DASHExport) AddInput(input *Media) *DASHExport { d.inputs = append(d.inputs, input); return d }

// Representation adds a representation. At least one is required, and each becomes one
// output stream in the order added.
func (d *DASHExport) Representation(r *DASHRepresentation) *DASHExport {
	d.reps = append(d.reps, r)
	return d
}

// SharedHLS also writes HLS playlists over the same fMP4 segments, using FFmpeg's
// -hls_playlist. The master names each variant after its representation in
// STABLE-VARIANT-ID.
func (d *DASHExport) SharedHLS(enable ...bool) *DASHExport { d.shared = enabled(enable); return d }

// Clip encodes duration seconds starting at start seconds, passed as -ss and -t after the
// inputs. It requires a nonnegative start and a positive duration.
func (d *DASHExport) Clip(start, duration float64) *DASHExport {
	d.clip = &[2]float64{start, duration}
	return d
}

// Inspect compiles the FFmpeg arguments without opening inputs or writing files. URLs read
// [url] when the engine redacts credentials.
func (d *DASHExport) Inspect() ([]string, error) {
	args, err := d.command(filepath.Join("[workspace]", "entry.mpd"), true)
	if err != nil {
		return nil, err
	}
	return d.media.Engine.RedactArgs(args), nil
}

func (d *DASHExport) setNames() []string {
	names := map[string]bool{}
	for _, r := range d.reps {
		names[r.set] = true
	}
	return slices.Sorted(maps.Keys(names))
}

func (d *DASHExport) command(entry string, inspect bool) ([]string, error) {
	if err := validateSegment(d.seconds); err != nil {
		return nil, err
	}
	if len(d.reps) == 0 {
		return nil, Invalid("DASH requires at least one representation")
	}
	get := func(m *Media, i int) ([]string, error) {
		if inspect {
			return m.InspectInputArgs(i)
		}
		return m.InputArgs()
	}
	args, err := get(d.media, 0)
	if err != nil {
		return nil, err
	}
	for i, m := range d.inputs {
		more, err := get(m, i+1)
		if err != nil {
			return nil, err
		}
		args = append(args, more...)
	}
	if c := d.clip; c != nil {
		if c[0] < 0 || c[1] <= 0 || !finite(c[0]) || !finite(c[1]) {
			return nil, Invalid("Invalid DASH clip")
		}
		args = append(args, "-ss", formatFloat(c[0]), "-t", formatFloat(c[1]))
	}
	names := map[string]bool{}
	setKinds := map[string]bool{}
	sets := map[string][]string{}
	for i, r := range d.reps {
		if !nameOK(r.name) || !nameOK(r.set) || names[r.name] || r.bitrate <= 0 ||
			(r.width != nil && *r.width <= 0) || (r.height != nil && *r.height <= 0) {
			return nil, Invalid("Invalid or duplicate DASH representation")
		}
		names[r.name] = true
		if video, seen := setKinds[r.set]; seen && video != r.video {
			return nil, Invalid("DASH adaptation sets must contain one stream type")
		}
		setKinds[r.set] = r.video
		sets[r.set] = append(sets[r.set], strconv.Itoa(i))
		kind := "a"
		if r.video {
			kind = "v"
		}
		parts := strings.Split(r.spec, ":")
		if len(parts) != 3 || !digits(parts[0]) || !digits(parts[2]) || parts[1] != kind {
			return nil, Invalid("DASH requires one explicit stream of the correct type")
		}
		if input, err := strconv.Atoi(parts[0]); err != nil || input > len(d.inputs) {
			return nil, Invalid("DASH requires one explicit stream of the correct type")
		}
		args = append(args, "-map", r.spec)
		track, err := encoderTrack(&r.codec, r.bitrate, &r.settings, kind, d.clip != nil)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc([]string{"g", "keyint_min", "sc_threshold"}, func(name string) bool {
			_, ok := track.params[name]
			return ok
		}) {
			return nil, Invalid("DASH owns the keyframe interval of its representations")
		}
		codec := track.params["c"]
		_, pixFmt := track.params["pix_fmt"]
		args = track.appendParams(args, strconv.Itoa(i), codec == "libx264" && !pixFmt)
		filters := slices.Concat(r.filters, track.filters)
		for _, f := range filters {
			if err := validateFilter(f); err != nil {
				return nil, err
			}
		}
		if r.video && codec != "copy" {
			args = keyframes(args, fmt.Sprintf("-force_key_frames:%d", i), d.seconds)
			if r.width != nil || r.height != nil {
				w, h := -2, -2
				if r.width != nil {
					w = *r.width
				}
				if r.height != nil {
					h = *r.height
				}
				filters = append(filters, fmt.Sprintf("scale=%d:%d", w, h))
			}
		}
		if len(filters) > 0 {
			args = append(args, fmt.Sprintf("-filter:%d", i), strings.Join(filters, ","))
		}
	}
	var setsArg []string
	for i, name := range d.setNames() {
		setsArg = append(setsArg, fmt.Sprintf("id=%d,streams=%s", i, strings.Join(sets[name], ",")))
	}
	args = append(args, "-f", "dash", "-seg_duration", formatFloat(d.seconds), "-adaptation_sets", strings.Join(setsArg, " "),
		"-use_template", "1", "-use_timeline", "1", "-dash_segment_type", "mp4", "-init_seg_name", dashInit,
		"-media_seg_name", dashSegment)
	if d.shared {
		args = append(args, "-hls_playlist", "1", "-hls_master_name", "master.m3u8")
	}
	return append(args, entry), nil
}

type xmlNode struct {
	name     xml.Name
	attrs    map[string]string
	children []*xmlNode
	parent   *xmlNode
}

func parseXML(text string) (*xmlNode, error) {
	decoder := xml.NewDecoder(strings.NewReader(text))
	var root, current *xmlNode
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			node := &xmlNode{name: t.Name, attrs: map[string]string{}, parent: current}
			for _, a := range t.Attr {
				if a.Name.Space == "" {
					node.attrs[a.Name.Local] = a.Value
				}
			}
			if current == nil {
				if root != nil {
					return nil, fmt.Errorf("multiple root elements")
				}
				root = node
			} else {
				current.children = append(current.children, node)
			}
			current = node
		case xml.EndElement:
			current = current.parent
		}
	}
	if root == nil {
		return nil, fmt.Errorf("no root element")
	}
	return root, nil
}

func (n *xmlNode) descendants(yield func(*xmlNode) bool) bool {
	for _, c := range n.children {
		if !yield(c) || !c.descendants(yield) {
			return false
		}
	}
	return true
}

func (n *xmlNode) all(name string) []*xmlNode {
	var out []*xmlNode
	n.descendants(func(c *xmlNode) bool {
		if c.name.Local == name {
			out = append(out, c)
		}
		return true
	})
	return out
}

// Save encodes every representation in one FFmpeg run, validates the manifest against the
// generated files and publishes them. The MPD goes to target, which needs an .mpd
// extension, and the media go to a new media-* directory beside it.
func (d *DASHExport) Save(target string) (*DASHResult, error) {
	engine := d.media.Engine
	if err := engine.reportPhase(PhaseStaging); err != nil {
		return nil, err
	}
	b, err := newBundle(d.media, target, "mpd")
	if err != nil {
		return nil, err
	}
	defer b.close()
	dir := b.stage()
	entry := filepath.Join(dir, "entry.mpd")
	args, err := d.command(entry, false)
	if err != nil {
		return nil, err
	}
	if err := engine.reportPhase(PhaseProbing); err != nil {
		return nil, err
	}
	altered := false
	for _, r := range d.reps {
		altered = altered || slices.ContainsFunc(slices.Concat(r.filters, r.settings.filters), changesDuration)
	}
	var duration float64
	if !altered {
		if duration, err = streamingDuration(d.media, d.inputs, d.clip); err != nil {
			return nil, err
		}
	}
	if _, err := engine.runPass(args, PhaseEncoding, duration, 1, 1); err != nil {
		return nil, err
	}
	if err := engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	f, err := os.Open(entry)
	if err != nil {
		return nil, ioError(err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPlaylistBytes+1))
	f.Close()
	if err != nil {
		return nil, ioError(err)
	}
	if len(data) > maxPlaylistBytes {
		return nil, Invalid("Oversized DASH manifest")
	}
	text := string(data)
	manifest, err := parseXML(text)
	if err != nil {
		return nil, Invalid("Invalid DASH manifest: " + err.Error())
	}
	if manifest.name != (xml.Name{Space: "urn:mpeg:dash:schema:mpd:2011", Local: "MPD"}) || manifest.attrs["type"] != "static" {
		return nil, Invalid("Expected a complete static DASH manifest")
	}
	for _, tag := range []string{"BaseURL", "Location", "SegmentList", "SegmentBase"} {
		if len(manifest.all(tag)) > 0 {
			return nil, Invalid("Unexpected DASH resource declaration")
		}
	}
	setNames := d.setNames()
	children := map[string]bool{}
	representations := map[string][]string{}
	for _, rep := range manifest.all("Representation") {
		id, err := strconv.Atoi(rep.attrs["id"])
		if err != nil || id < 0 || id >= len(d.reps) || !digits(rep.attrs["id"]) {
			return nil, Invalid("Unknown DASH representation")
		}
		spec := d.reps[id]
		set := -1
		if p := rep.parent; p != nil && p.name.Local == "AdaptationSet" && digits(p.attrs["id"]) {
			set, _ = strconv.Atoi(p.attrs["id"])
		}
		if set < 0 || set >= len(setNames) || setNames[set] != spec.set {
			return nil, Invalid("DASH representation is in the wrong adaptation set")
		}
		mime := "audio/mp4"
		if spec.video {
			mime = "video/mp4"
		}
		if rep.attrs["mimeType"] != mime {
			return nil, Invalid("Unexpected DASH representation type")
		}
		var template *xmlNode
		for _, c := range rep.children {
			if c.name.Local == "SegmentTemplate" {
				template = c
				break
			}
		}
		if template == nil {
			return nil, Invalid("Missing DASH template")
		}
		if template.attrs["initialization"] != dashInit || template.attrs["media"] != dashSegment {
			return nil, Invalid("Unexpected DASH segment template")
		}
		start := 1
		if v, ok := template.attrs["startNumber"]; ok {
			if !digits(v) {
				return nil, Invalid("Bad DASH start number")
			}
			if start, err = strconv.Atoi(v); err != nil {
				return nil, Invalid("Bad DASH start number")
			}
		}
		total := 0
		for _, step := range template.all("S") {
			if n, err := strconv.ParseUint(step.attrs["d"], 10, 64); err != nil || n == 0 {
				return nil, Invalid("Invalid DASH segment duration")
			}
			run := 0
			if v, ok := step.attrs["r"]; ok {
				if !digits(v) {
					return nil, Invalid("Invalid DASH segment repeat")
				}
				if run, err = strconv.Atoi(v); err != nil {
					return nil, Invalid("Invalid DASH segment repeat")
				}
			}
			if total += run + 1; run > 1_000_000 || total > 1_000_000 {
				return nil, Invalid("Oversized DASH timeline")
			}
		}
		if total == 0 {
			return nil, Invalid("Empty DASH timeline")
		}
		names := []string{fmt.Sprintf("init-%d.mp4", id)}
		for i := start; i < start+total; i++ {
			names = append(names, fmt.Sprintf("segment-%d-%06d.m4s", id, i))
		}
		if _, dup := representations[spec.name]; dup {
			return nil, Invalid("Duplicate DASH representation ID")
		}
		for _, n := range names {
			children[filepath.Join(dir, n)] = true
			representations[spec.name] = append(representations[spec.name], filepath.Join(b.assets, n))
		}
	}
	if len(representations) != len(d.reps) {
		return nil, Invalid("DASH manifest is missing representations")
	}
	hlsPlaylist := ""
	if d.shared {
		master := filepath.Join(dir, "master.m3u8")
		input, err := readPlaylist(master)
		if err != nil {
			return nil, err
		}
		lines := textLines(input)
		var out strings.Builder
		for i, line := range lines {
			out.WriteString(line)
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				var rep *DASHRepresentation
				if i+1 < len(lines) {
					if number, ok := strings.CutPrefix(strings.TrimSuffix(lines[i+1], ".m3u8"), "media_"); ok && strings.HasSuffix(lines[i+1], ".m3u8") && digits(number) {
						if n, err := strconv.Atoi(number); err == nil && n < len(d.reps) {
							rep = d.reps[n]
						}
					}
				}
				if rep == nil {
					return nil, Invalid("DASH HLS variant has no matching representation")
				}
				fmt.Fprintf(&out, `,STABLE-VARIANT-ID="%s"`, rep.name)
			}
			out.WriteByte('\n')
		}
		if err := os.WriteFile(master, []byte(out.String()), 0o600); err != nil {
			return nil, ioError(err)
		}
		inventory, err := OpenPresentation(master)
		if err != nil {
			return nil, err
		}
		for _, r := range inventory.Files() {
			p := filepath.Join(dir, filepath.FromSlash(r.ID))
			if r.Kind == ResourcePlaylist {
				children[p] = true
			} else if !children[p] {
				return nil, Invalid("HLS references a segment outside the DASH presentation")
			}
		}
		hlsPlaylist = filepath.Join(b.assets, "master.m3u8")
	}
	all, err := filesIn(dir)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(p string) bool { return p == entry })
	if !slices.Equal(all, slices.Sorted(maps.Keys(children))) {
		return nil, Invalid("DASH artifact inventory differs from manifest")
	}
	// Keep the muxer's exact timeline, adding the published namespace to its two verified templates.
	text = strings.ReplaceAll(text, `initialization="`+dashInit+`"`, `initialization="`+b.namespace()+"/"+dashInit+`"`)
	text = strings.ReplaceAll(text, `media="`+dashSegment+`"`, `media="`+b.namespace()+"/"+dashSegment+`"`)
	if err := os.WriteFile(entry, []byte(text), 0o600); err != nil {
		return nil, ioError(err)
	}
	files, err := b.publish(entry, slices.Sorted(maps.Keys(children)))
	if err != nil {
		return nil, err
	}
	sets := map[string][]string{}
	for _, r := range d.reps {
		sets[r.set] = append(sets[r.set], r.name)
	}
	return &DASHResult{Files: files, Manifest: target, HLSPlaylist: hlsPlaylist, Representations: representations, AdaptationSets: sets}, nil
}
