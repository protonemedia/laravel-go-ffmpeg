package ffmpeg

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	json "encoding/json/v2"
)

type destination struct {
	path     string
	settings *settings
}

func extension(path string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
}

func audioOnlyPath(path string) bool {
	return listed("aac aif aiff caf flac m4a m4b mka mp3 oga ogg opus wav", extension(path))
}

func sourceIndex(n *int) string {
	if n == nil {
		return "-1"
	}
	return strconv.Itoa(*n)
}

// destinationIdentity canonicalizes the existing ancestor, including symlinks, to catch
// path aliases.
func destinationIdentity(path string) (string, error) {
	existing, missing := path, []string{}
	for {
		if _, err := os.Stat(existing); err == nil {
			break
		}
		name := filepath.Base(existing)
		if name == "." || name == "/" || name == "" {
			return "", Invalid("Invalid destination path")
		}
		missing = append(missing, name)
		existing = filepath.Dir(existing)
	}
	abs, err := filepath.Abs(existing)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", ioError(err)
	}
	slices.Reverse(missing)
	return filepath.Join(append([]string{abs}, missing...)...), nil
}

func (o *Output) engine() *Engine { return o.state.inputs[0].Engine }

func (o *Output) destinations(path *string) ([]destination, error) {
	if o.state == nil || len(o.state.inputs) == 0 {
		return nil, Invalid("Start an export with Media.Export to add inputs or run it")
	}
	if o.settings.invalid != "" {
		return nil, Invalid(o.settings.invalid)
	}
	if len(o.state.outputs) == 0 {
		if path == nil {
			return nil, Invalid("Pass a destination to save or declare outputs")
		}
		return []destination{{*path, &o.settings}}, nil
	}
	if path != nil || o.settings.configured {
		return nil, Invalid("Configure each declared output independently and use SaveOutputs()")
	}
	out := make([]destination, len(o.state.outputs))
	for i, d := range o.state.outputs {
		out[i] = destination{d.path, &d.output.settings}
	}
	return out, nil
}

// Inspect returns the redacted FFmpeg arguments of the export without touching the source
// or destination files. Inputs appear as [input:N] and outputs as [output:N].
func (o *Output) Inspect() ([]string, error) {
	if o.state != nil && len(o.state.outputs) > 0 {
		return o.InspectFor(nil)
	}
	return o.InspectFor(new("inspection.mp4"))
}

// InspectFor returns the redacted FFmpeg arguments for saving to path, or for the declared
// outputs with nil, without touching files.
func (o *Output) InspectFor(path *string) ([]string, error) {
	outputs, err := o.destinations(path)
	if err != nil {
		return nil, err
	}
	return o.describe(outputs)
}

func (o *Output) describe(outputs []destination) ([]string, error) {
	res := newResources(o.state.resources, outputs, "")
	inputs := make([][]string, len(o.state.inputs))
	for i, m := range o.state.inputs {
		args, err := m.InspectInputArgs(i)
		if err != nil {
			return nil, err
		}
		inputs[i] = args
	}
	paths := make([]string, len(outputs))
	for i := range outputs {
		paths[i] = fmt.Sprintf("[output:%d]", i)
	}
	command, err := o.compile(outputs, inputs, paths, res, "", nil)
	if err != nil {
		return nil, err
	}
	return o.engine().RedactArgs(command), nil
}

// Save encodes to a private workspace, validates the result and publishes it to the local
// file path. It fails when outputs were declared with [Output.WithOutput].
func (o *Output) Save(path string) (*ExportResult, error) { return o.execute(&path) }

// SaveOutputs encodes every output declared with [Output.WithOutput] together, validates
// them, then publishes them in order. A failure after the first publication returns
// ErrPublication.
func (o *Output) SaveOutputs() (*ExportResult, error) { return o.execute(nil) }

func (o *Output) execute(path *string) (*ExportResult, error) {
	if o.state == nil || len(o.state.inputs) == 0 {
		return nil, Invalid("Start an export with Media.Export to add inputs or run it")
	}
	st := o.state
	if st.timeout == 0 && st.idleTimeout == 0 && st.cancel == nil {
		return o.executeScoped(path)
	}
	scoped := *o
	state := *st
	state.inputs = slices.Clone(st.inputs)
	scoped.state = &state
	deadline := time.Now().Add(st.timeout)
	for i, m := range state.inputs {
		m = m.clone()
		if st.timeout > 0 {
			m.Engine = m.Engine.WithDeadline(deadline)
		}
		if st.idleTimeout > 0 {
			m.Engine = m.Engine.clone()
			if m.Engine.Config.IdleTimeout <= 0 || st.idleTimeout < m.Engine.Config.IdleTimeout {
				m.Engine.Config.IdleTimeout = st.idleTimeout
			}
		}
		if st.cancel != nil {
			m.Engine = m.Engine.CancelWhen(st.cancel)
		}
		state.inputs[i] = m
	}
	return scoped.executeScoped(path)
}

func (o *Output) executeScoped(path *string) (*ExportResult, error) {
	engine := o.engine()
	if err := engine.check(); err != nil {
		return nil, err
	}
	outputs, err := o.destinations(path)
	if err != nil {
		return nil, err
	}
	if _, err := o.describe(outputs); err != nil {
		return nil, err
	}
	unique := map[string]bool{}
	for _, d := range outputs {
		id, err := destinationIdentity(d.path)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(d.path); (err == nil && info.IsDir()) || unique[id] {
			return nil, Invalid("Output destinations must be distinct files")
		}
		unique[id] = true
	}
	if err := engine.reportPhase(PhaseStaging); err != nil {
		return nil, err
	}
	work, err := NewWorkspace(engine)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	inputs := make([][]string, len(o.state.inputs))
	for i, m := range o.state.inputs {
		if inputs[i], err = m.InputArgs(); err != nil {
			return nil, err
		}
	}
	if len(inputs) > 1 || len(outputs) > 1 {
		for _, args := range inputs {
			last := args[len(args)-1]
			if filepath.IsAbs(last) {
				if real, err := filepath.EvalSymlinks(last); err == nil && unique[real] {
					return nil, Invalid("A composition destination cannot replace an input")
				}
			}
		}
	}
	if err := engine.reportPhase(PhaseProbing); err != nil {
		return nil, err
	}
	coverTrack, err := o.checkOverlays()
	if err != nil {
		return nil, err
	}
	res := newResources(o.state.resources, outputs, work.Path())
	staged := make([]string, len(outputs))
	for i, d := range outputs {
		ext := extension(d.path)
		if !matches(`^[A-Za-z0-9]*$`, ext) {
			return nil, Invalid("Invalid output extension")
		}
		staged[i] = filepath.Join(work.Path(), fmt.Sprintf("output-%d", i))
		if ext != "" {
			staged[i] += "." + ext
		}
	}
	argv, err := o.compile(outputs, inputs, staged, res, work.Path(), coverTrack)
	if err != nil {
		return nil, err
	}
	if err := res.stage(engine); err != nil {
		return nil, err
	}
	selections := map[string][]selectedStream{}
	expected := make([][]*string, len(outputs))
	for i, d := range outputs {
		if expected[i], err = o.expectedStreams(d, selections); err != nil {
			return nil, err
		}
	}
	duration, err := o.progressDuration(outputs)
	if err != nil {
		return nil, err
	}
	total := 1
	if o.state.twoPass {
		total = 2
		var pass1 []string
		for i, t := range argv {
			if i > 0 && argv[i-1] == "-pass:v" {
				pass1 = append(pass1, "1")
			} else if pos := slices.Index(staged, t); pos >= 0 {
				pass1 = append(pass1, "-f", "null", filepath.Join(work.Path(), fmt.Sprintf("analysis-%d.null", pos)))
			} else {
				pass1 = append(pass1, t)
			}
		}
		if _, err := engine.runPass(pass1, PhaseEncoding, duration, 1, total); err != nil {
			return nil, err
		}
		entries, _ := os.ReadDir(work.Path())
		for i := range outputs {
			found := false
			for _, e := range entries {
				info, err := e.Info()
				found = found || (strings.HasPrefix(e.Name(), fmt.Sprintf("pass-%d-", i)) && err == nil && info.Mode().IsRegular() && info.Size() > 0)
			}
			if !found {
				return nil, Invalid("First pass produced no encoder statistics")
			}
		}
	}
	if _, err := engine.runPass(argv, PhaseEncoding, duration, total, total); err != nil {
		return nil, err
	}
	if err := engine.reportPhase(PhaseValidation); err != nil {
		return nil, err
	}
	for i, d := range outputs {
		if info, err := os.Stat(staged[i]); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, Invalid("FFmpeg produced an empty or missing artifact")
		}
		meta, err := engine.Open(staged[i]).Probe()
		if err != nil {
			return nil, err
		}
		if err := checkTracks(meta, d.settings, expected[i]); err != nil {
			return nil, err
		}
	}
	if err := engine.reportPhase(PhasePublication); err != nil {
		return nil, err
	}
	var published []string
	for i, d := range outputs {
		err := engine.check()
		if err == nil {
			err = work.Publish(staged[i], d.path)
		}
		if err != nil {
			if len(published) == 0 {
				return nil, err
			}
			return nil, &Error{Kind: ErrPublication, Published: published, Err: err}
		}
		published = append(published, d.path)
	}
	return &ExportResult{Files: published}, nil
}

func (e *Engine) inputDurations(inputs []*Media) (float64, error) {
	if e.progress == nil {
		return 0, nil
	}
	longest := 0.0
	for _, m := range inputs {
		path, ok := m.LocalPath()
		info, err := os.Stat(path)
		if !ok || err != nil || !info.Mode().IsRegular() {
			return 0, nil
		}
		meta, err := m.Probe()
		if err != nil {
			return 0, err
		}
		if !meta.HasAudio() && !meta.HasVideo() {
			continue
		}
		d, ok := meta.Duration()
		if !ok || d <= 0 {
			return 0, nil
		}
		longest = max(longest, d)
	}
	return longest, nil
}

func (o *Output) progressDuration(outputs []destination) (float64, error) {
	if len(o.state.graph) > 0 {
		return 0, nil
	}
	for _, d := range outputs {
		s := d.settings
		all := slices.Concat(s.audio.filters, s.video.filters)
		for _, t := range s.audioTracks {
			all = append(all, t.filters...)
		}
		for _, t := range s.videoTracks {
			all = append(all, t.filters...)
		}
		if slices.ContainsFunc(all, changesDuration) {
			return 0, nil
		}
	}
	inputs := o.state.inputs
	if o.state.cover != nil || len(o.state.watermarks) > 0 {
		inputs = inputs[:1]
	}
	longest, err := o.engine().inputDurations(inputs)
	if err != nil || longest <= 0 {
		return 0, err
	}
	duration := 0.0
	for _, d := range outputs {
		value := longest
		if c := d.settings.clip; c != nil {
			length := longest
			if c.duration != nil {
				length = *c.duration
			}
			value = min(length, max(longest-c.start, 0))
		}
		duration = max(duration, value)
	}
	return duration, nil
}

func (o *Output) maps(path string, s *settings) ([]string, error) {
	if o.state.cover != nil {
		return []string{"0:V?", "0:a?", fmt.Sprintf("%d:v:0", *o.state.cover)}, nil
	}
	if len(s.maps) > 0 {
		var out []string
		for _, m := range s.maps {
			if m.probed == nil {
				out = append(out, m.spec)
				continue
			}
			index, ok := m.probed.Index()
			if !ok {
				return nil, Invalid("Mapped stream has no source index")
			}
			id, ok := m.probed.SourceIdentity()
			if !ok {
				return nil, Invalid("Mapped stream must come from a media probe")
			}
			var found []int
			for i, media := range o.state.inputs {
				if media.Identity() == id && (m.input == nil || *m.input == i) {
					found = append(found, i)
				}
			}
			if len(found) != 1 {
				return nil, Invalid("The mapped stream must identify exactly one input")
			}
			out = append(out, fmt.Sprintf("%d:%d%s", found[0], index, optionalSuffix(m.optional)))
		}
		return out, nil
	}
	if audioOnlyPath(path) {
		return []string{"0:a:0"}, nil
	}
	var out []string
	if !s.omitVideo {
		if (s.requireVideo && !s.video.copying()) || len(o.state.watermarks) > 0 {
			out = append(out, "0:V:0")
		} else {
			out = append(out, "0:V:0?")
		}
	}
	if !s.omitAudio {
		out = append(out, "0:a:0?")
	}
	return out, nil
}

func trackIsDefault(t *Track) bool {
	return len(t.filters) == 0 && (len(t.params) == 0 || (t.copying() && len(t.params) == 1))
}

func (o *Output) compile(outputs []destination, inputs [][]string, dests []string, res *resources, work string, coverTrack *int) ([]string, error) {
	st := o.state
	engine := o.engine()
	if err := validateOptions(st.global, scopeGlobal, engine.Config.RestrictOptions); err != nil {
		return nil, err
	}
	args := slices.Clone(st.global)
	var graphs []string
	for _, g := range st.graph {
		compiled, err := res.compile(g, -1)
		if err != nil {
			return nil, err
		}
		graphs = append(graphs, compiled)
	}
	composing := st.cover == nil && len(st.watermarks) == 0 && (len(inputs) > 1 || len(graphs) > 0)
	if st.cover != nil && (len(inputs) != 2 || len(outputs) != 1 || len(graphs) > 0 || st.twoPass || len(st.watermarks) > 0) {
		return nil, Invalid("Cover art requires one input, one output, and a single pass")
	}
	if len(st.watermarks) > 0 {
		bad := len(graphs) > 0 || len(inputs) != len(st.watermarks)+1
		for _, w := range st.watermarks {
			bad = bad || w.mark.invalid
		}
		if bad {
			return nil, Invalid("Watermarks require one source and valid overlay settings")
		}
	}
	var labels, outputArgs []string
	var seek *float64
	for i, d := range outputs {
		s, path := d.settings, d.path
		audioOnly := audioOnlyPath(path)
		if listed("m3u8 m3u mpd ffconcat ism ismv ismc segment", extension(path)) {
			return nil, Invalid("Use a streaming builder for a multi-file destination")
		}
		if s.clip != nil && !validClip(s.clip.start, s.clip.duration) {
			return nil, Invalid("Invalid clip range")
		}
		if s.invalid != "" {
			return nil, Invalid(s.invalid)
		}
		if composing && len(s.maps) == 0 {
			return nil, Invalid("Composition requires explicit stream maps")
		}
		if len(inputs) > 1 && composing && (!s.chaptersSet || !s.explicitMetadata) {
			return nil, Invalid("Multi-input composition requires explicit metadata and chapter sources")
		}
		videoSkipped := s.omitVideo || audioOnly
		if (len(s.maps) > 0 && (s.omitVideo || s.omitAudio)) || (s.omitAudio && videoSkipped && len(s.maps) == 0) {
			return nil, Invalid("Output contains incompatible stream selections")
		}
		if (s.metadataFrom != nil && *s.metadataFrom >= len(inputs)) || (s.chaptersFrom != nil && *s.chaptersFrom >= len(inputs)) {
			return nil, Invalid("Unknown metadata or chapter input")
		}
		accurate := s.clip != nil && s.clip.seek == SeekAccurate
		if err := s.video.validate("v", accurate); err != nil {
			return nil, err
		}
		if err := s.audio.validate("a", accurate); err != nil {
			return nil, err
		}
		if err := validateOptions(s.options, scopeOutput, engine.Config.RestrictOptions); err != nil {
			return nil, err
		}
		if err := validateCopyOptions(s); err != nil {
			return nil, err
		}
		if s.fastStart && !listed("mp4 m4v m4a mov 3gp", extension(path)) {
			return nil, Invalid("Fast start requires an MP4, M4V, M4A, MOV or 3GP destination")
		}
		if st.cover != nil && (!listed("mp3 m4a mp4", extension(path)) || len(s.maps) > 0 || s.omitVideo || s.omitAudio ||
			!trackIsDefault(&s.video) || !trackIsDefault(&s.audio) || len(s.videoTracks) > 0 || len(s.audioTracks) > 0 ||
			len(s.options) > 0 || len(s.dispositions) > 0 || s.clip != nil) {
			return nil, Invalid("Cover art requires MP3, M4A or MP4 with original unmodified streams")
		}
		if len(st.watermarks) > 0 {
			bad := videoSkipped || len(s.maps) > 0 || s.video.copying()
			for n, t := range s.videoTracks {
				bad = bad || n != 0 || t.copying()
			}
			if bad {
				return nil, Invalid("Watermarks require a transcoded video output")
			}
		}
		_, hasCodec := s.video.params["c"]
		_, hasBitrate := s.video.params["b"]
		if st.twoPass && (videoSkipped || s.video.copying() || !hasCodec || !hasBitrate || len(s.videoTracks) > 0) {
			return nil, Invalid("Two-pass encoding requires a video encoder and a target bitrate on each output")
		}
		maps, err := o.maps(path, s)
		if err != nil {
			return nil, err
		}
		watermark := len(st.watermarks) > 0
		if watermark {
			main := slices.Clone(s.video.filters)
			if t, ok := s.videoTracks[0]; ok {
				main = append(main, t.filters...)
			}
			chain, err := compileFilters(main, res, i)
			if err != nil {
				return nil, err
			}
			if chain == "" {
				chain = "null"
			}
			graphs = append(graphs, fmt.Sprintf("[0:V:0]%s[wm%d_0]", chain, i))
			for j, w := range st.watermarks {
				edit := "format=rgba"
				if len(w.mark.filters) > 0 {
					edit = strings.Join(w.mark.filters, ",")
				}
				looping := 0
				if w.mark.looping {
					looping = 1
				}
				graphs = append(graphs, fmt.Sprintf("[%d:v:0]%s[wm%d_image%d]", w.index, edit, i, j),
					fmt.Sprintf("[wm%d_%d][wm%d_image%d]overlay=x=%s:y=%s:eof_action=repeat:repeatlast=1:shortest=%d[wm%d_%d]",
						i, j, i, j, w.mark.x, w.mark.y, looping, i, j+1))
			}
			maps[0] = fmt.Sprintf("[wm%d_%d]", i, len(st.watermarks))
		}
		out := &outputArgs
		if c := s.clip; c != nil {
			if c.seek == SeekKeyframe {
				if len(inputs) != 1 || len(outputs) != 1 || len(graphs) > 0 {
					return nil, Invalid("Keyframe seeking needs a single source, output and no complex graph")
				}
				seek = &c.start
			} else {
				*out = append(*out, "-ss", timestamp(c.start))
			}
			if c.duration != nil {
				*out = append(*out, "-t", timestamp(*c.duration))
			}
		}
		for _, m := range maps {
			if err := validateMap(m, len(inputs)); err != nil {
				return nil, err
			}
			if label, ok := strings.CutPrefix(m, "["); ok {
				labels = append(labels, strings.TrimSuffix(label, "]"))
			}
			compiled := m
			if trimmed, ok := strings.CutSuffix(m, "?"); ok {
				compiled = strings.TrimSuffix(trimmed, ":") + ":?"
			}
			*out = append(*out, "-map", compiled)
		}
		chapters := s.chaptersFrom
		if !s.chaptersSet && s.clip == nil {
			chapters = new(0)
		}
		*out = append(*out, "-map_metadata", sourceIndex(s.metadataFrom), "-map_chapters", sourceIndex(chapters))
		if st.cover != nil {
			track := "[cover-video-track]"
			if coverTrack != nil {
				track = strconv.Itoa(*coverTrack)
			}
			*out = append(*out, "-c", "copy", "-disposition:v:"+track, "attached_pic")
		} else {
			for _, k := range []struct {
				kind   string
				base   *Track
				tracks map[int]*Track
			}{{"v", &s.video, s.videoTracks}, {"a", &s.audio, s.audioTracks}} {
				if k.kind == "v" && videoSkipped && len(s.maps) == 0 {
					continue
				}
				if *out, err = encodeTrack(*out, k.kind, k.base, -1, k.base, s, i, res, watermark); err != nil {
					return nil, err
				}
				for _, n := range sortedTracks(k.tracks) {
					t := k.tracks[n]
					merged := k.base.merged(t)
					if err := merged.validate(k.kind, accurate); err != nil {
						return nil, err
					}
					if *out, err = encodeTrack(*out, k.kind, t, n, merged, s, i, res, watermark); err != nil {
						return nil, err
					}
				}
			}
		}
		if *out, err = appendTags(*out, s); err != nil {
			return nil, err
		}
		if st.cover == nil && !videoSkipped && !s.video.copying() && !slices.ContainsFunc(s.options, func(v string) bool {
			name, _, _ := strings.Cut(v, ":")
			return name == "-r" || name == "-fpsmax" || name == "-fps_mode"
		}) {
			*out = append(*out, "-fps_mode:v", "passthrough")
		}
		if engine.Config.Threads > 0 && !slices.Contains(s.options, "-threads") {
			*out = append(*out, "-threads", strconv.Itoa(engine.Config.Threads))
		}
		*out = append(*out, s.options...)
		if st.twoPass {
			*out = append(*out, "-pass:v", "2", "-passlogfile:v", filepath.Join(work, fmt.Sprintf("pass-%d", i)))
		}
		*out = append(*out, dests[i])
	}
	if err := validateGraph(graphs, labels, len(inputs)); err != nil {
		return nil, err
	}
	if err := res.validateUsage(); err != nil {
		return nil, err
	}
	for i, input := range inputs {
		if i == 0 && seek != nil {
			args = append(args, "-ss", timestamp(*seek))
		}
		for _, w := range st.watermarks {
			if w.index == i && w.mark.looping {
				args = append(args, "-stream_loop", "-1")
				break
			}
		}
		args = append(args, input...)
	}
	if len(graphs) > 0 {
		trimmed := make([]string, len(graphs))
		for i, g := range graphs {
			trimmed[i] = strings.TrimRight(strings.TrimRightFunc(g, unicode.IsSpace), ";")
		}
		args = append(args, "-filter_complex", strings.Join(trimmed, ";"))
	}
	return append(args, outputArgs...), nil
}

func compileFilters(list []string, res *resources, output int) (string, error) {
	out := make([]string, len(list))
	for i, f := range list {
		compiled, err := res.compile(f, output)
		if err != nil {
			return "", err
		}
		out[i] = compiled
	}
	return strings.Join(out, ","), nil
}

func encodeTrack(args []string, kind string, track *Track, n int, merged *Track, s *settings, i int, res *resources, watermark bool) ([]string, error) {
	scope := kind
	if n >= 0 {
		scope = fmt.Sprintf("%s:%d", kind, n)
	}
	pixel := kind == "v" && merged.defaultPixelFormat() && !slices.ContainsFunc(s.options, func(v string) bool {
		return v == "-pix_fmt" || strings.HasPrefix(v, "-pix_fmt:")
	})
	args = track.appendParams(args, scope, pixel)
	if len(track.filters) > 0 && !(watermark && kind == "v") {
		chain, err := compileFilters(merged.filters, res, i)
		if err != nil {
			return nil, err
		}
		args = append(args, "-filter:"+scope, chain)
	}
	return args, nil
}

func validateCopyOptions(s *settings) error {
	for _, option := range s.options {
		flag, ok := strings.CutPrefix(option, "-")
		if !ok {
			continue
		}
		parts := strings.Split(flag, ":")
		name := parts[0]
		if !encoderOption(name, "a") && !encoderOption(name, "v") && name != "r" && name != "fpsmax" {
			continue
		}
		n := -1
		if len(parts) > 2 {
			if v, err := strconv.Atoi(parts[2]); err == nil {
				n = v
			}
		}
		for _, k := range []struct {
			kind   string
			base   *Track
			tracks map[int]*Track
		}{{"v", &s.video, s.videoTracks}, {"a", &s.audio, s.audioTracks}} {
			if len(parts) > 1 && parts[1] != k.kind {
				continue
			}
			var copied bool
			if n >= 0 {
				if t, ok := k.tracks[n]; ok {
					copied = k.base.merged(t).copying()
				} else {
					copied = k.base.copying()
				}
			} else {
				copied = k.base.copying()
				for _, t := range k.tracks {
					copied = copied || k.base.merged(t).copying()
				}
			}
			if copied {
				return Invalid("Encoder options cannot target a copied stream")
			}
		}
	}
	return nil
}

const (
	selectorPatternText = `^(?:[0-9]+|[vasdt](?::[0-9]+)?)$`
	dispositionFlags    = "default dub original comment lyrics karaoke forced hearing_impaired visual_impaired clean_effects attached_pic timed_thumbnails non_diegetic captions descriptions metadata dependent still_image multilayer"
)

func appendTags(out []string, s *settings) ([]string, error) {
	for _, t := range s.tags {
		if strings.Contains(t.value, "\x00") || !matches(`^[A-Za-z0-9_.:-]+$`, t.key) || (t.selector != nil && !matches(selectorPatternText, *t.selector)) {
			return nil, Invalid("Invalid metadata selector or tag")
		}
		flag := "-metadata"
		if t.selector != nil {
			flag = "-metadata:s:" + *t.selector
		}
		out = append(out, flag, t.key+"="+t.value)
	}
	for _, d := range s.dispositions {
		valid := matches(selectorPatternText, d.selector)
		if d.flags != "" && d.flags != "0" {
			for f := range strings.SplitSeq(d.flags, "+") {
				valid = valid && listed(dispositionFlags, f)
			}
		}
		if !valid {
			return nil, Invalid("Invalid disposition selector or flags")
		}
		flags := d.flags
		if flags == "" {
			flags = "0"
		}
		out = append(out, "-disposition:"+d.selector, flags)
	}
	return out, nil
}

func validateMap(m string, count int) error {
	if matches(`^\[[A-Za-z_][A-Za-z0-9_]*\]$`, m) {
		return nil
	}
	head := strings.TrimLeft(m, "-")
	if i := strings.IndexAny(head, ":?"); i >= 0 {
		head = head[:i]
	}
	n, err := strconv.Atoi(head)
	if !matches(`^-?[0-9]+(?::[^\x00\r\n?\[\]]+)?\??$`, m) || err != nil || n >= count {
		return Invalid("Invalid stream map or input index")
	}
	return nil
}

func validateGraph(graphs, maps []string, inputs int) error {
	labels := map[string]*[2]int{}
	count := func(label string) *[2]int {
		if labels[label] == nil {
			labels[label] = &[2]int{}
		}
		return labels[label]
	}
	for _, graph := range graphs {
		for _, part := range splitTopLevel(graph, ",;") {
			filter := part.text
			quoted, escaped, inputPosition := false, false, true
			for i := 0; i < len(filter); i++ {
				c := filter[i]
				if escaped {
					escaped, inputPosition = false, false
					continue
				}
				switch {
				case c == '\\':
					escaped = true
				case c == '\'':
					quoted, inputPosition = !quoted, false
				case c == '[' && !quoted:
					end := strings.IndexByte(filter[i+1:], ']')
					if end < 0 {
						return Invalid("Unclosed graph label")
					}
					label := filter[i+1 : i+1+end]
					i += end + 1
					head, _, _ := strings.Cut(label, ":")
					if n, err := strconv.Atoi(head); err == nil && n >= 0 {
						if !inputPosition || n >= inputs {
							return Invalid("Unknown graph input")
						}
					} else {
						if !matches(`^[A-Za-z_][A-Za-z0-9_]*$`, label) {
							return Invalid("Invalid graph label")
						}
						if inputPosition {
							count(label)[1]++
						} else {
							count(label)[0]++
						}
					}
				case !unicode.IsSpace(rune(c)):
					inputPosition = false
				}
			}
			if quoted || escaped {
				return Invalid("Unterminated graph quote or escape")
			}
		}
	}
	for _, label := range maps {
		count(label)[1]++
	}
	for _, c := range labels {
		if *c != [2]int{1, 1} {
			return Invalid("A graph label must have one producer and one consumer; split streams explicitly")
		}
	}
	return nil
}

func (o *Output) checkOverlays() (*int, error) {
	st := o.state
	check := func(i int, allowGIF, looping bool) error {
		probe, err := st.inputs[i].Probe()
		if err != nil {
			return err
		}
		format, _ := probe.Get("format.format_name")
		stream, ok := probe.Video()
		if !ok {
			return Invalid("Overlay has no image stream")
		}
		codec, _ := stream.Codec()
		gif := format == "gif" && codec == "gif"
		still := (format == "png_pipe" || format == "jpeg_pipe" || format == "image2") && (codec == "png" || codec == "mjpeg")
		width, _ := stream.Get("width")
		if len(probe.Streams()) != 1 || (!still && !(allowGIF && gif)) || (!gif && looping) || width == nil || width == 0.0 {
			return Invalid("Expected a decodable, standalone cover or watermark image")
		}
		return nil
	}
	for _, w := range st.watermarks {
		if err := check(w.index, true, w.mark.looping); err != nil {
			return nil, err
		}
	}
	if st.cover == nil {
		return nil, nil
	}
	if err := check(*st.cover, false, false); err != nil {
		return nil, err
	}
	probe, err := st.inputs[0].Probe()
	if err != nil {
		return nil, err
	}
	videos := 0
	for _, s := range probe.Streams() {
		if !(s.isType("video") || s.isType("audio")) || s.IsCoverArt() {
			return nil, Invalid("Cover art requires a source containing only motion video and audio")
		}
		if s.isType("video") {
			videos++
		}
	}
	return &videos, nil
}

type selectedStream struct {
	Index     uint64 `json:"index"`
	CodecType string `json:"codec_type"`
}

func (o *Output) expectedStreams(d destination, cache map[string][]selectedStream) ([]*string, error) {
	type entry struct {
		id   *[2]uint64
		kind *string
	}
	var streams []entry
	maps, err := o.maps(d.path, d.settings)
	if err != nil {
		return nil, err
	}
	for _, m := range maps {
		if strings.HasPrefix(m, "[") {
			streams = append(streams, entry{})
			continue
		}
		key := strings.TrimLeft(strings.TrimRight(strings.TrimRight(m, "?"), ":"), "-")
		n, spec, _ := strings.Cut(key, ":")
		i, err := strconv.Atoi(n)
		if err != nil {
			return nil, Invalid("Invalid stream input index")
		}
		media := o.state.inputs[i]
		cacheKey := fmt.Sprintf("%d\x00%s", media.Identity(), spec)
		found, ok := cache[cacheKey]
		if !ok {
			if found, err = selectStreams(media, spec); err != nil {
				return nil, err
			}
			cache[cacheKey] = found
		}
		if len(found) == 0 && !strings.HasPrefix(m, "-") && !strings.HasSuffix(m, "?") {
			return nil, Invalid("A required stream map matched no streams")
		}
		for _, s := range found {
			id := &[2]uint64{uint64(i), s.Index}
			if strings.HasPrefix(m, "-") {
				streams = slices.DeleteFunc(streams, func(e entry) bool { return e.id != nil && *e.id == *id })
			} else {
				streams = append(streams, entry{id, new(s.CodecType)})
			}
		}
	}
	if len(streams) == 0 {
		return nil, Invalid("Stream maps selected no output streams")
	}
	expected := make([]*string, len(streams))
	video := false
	for i, s := range streams {
		expected[i] = s.kind
		video = video || s.kind == nil || *s.kind == "video"
	}
	if o.state.twoPass && !video {
		return nil, Invalid("Two-pass encoding requires a selected video stream")
	}
	return expected, nil
}

func selectStreams(media *Media, spec string) ([]selectedStream, error) {
	args := []string{"-v", "error", "-of", "json", "-show_entries", "stream=index,codec_type"}
	if spec != "" {
		args = append(args, "-select_streams", spec)
	}
	input, err := media.ProbeArgs()
	if err != nil {
		return nil, err
	}
	out, err := media.Engine.RunProbe(append(args, input...)...)
	if err != nil {
		return nil, err
	}
	var response struct {
		Streams []selectedStream `json:"streams"`
	}
	if err := json.Unmarshal(out.Stdout, &response); err != nil {
		return nil, &Error{Kind: ErrJSON, Err: err}
	}
	return response.Streams, nil
}

func checkTracks(probe *ProbeResult, s *settings, expected []*string) error {
	streams := probe.Streams()
	if len(expected) != len(streams) {
		return Invalid("Encoded streams do not match the output maps")
	}
	for i, e := range expected {
		if t, _ := streams[i].CodecType(); e != nil && *e != t {
			return Invalid("Encoded streams do not match the output maps")
		}
	}
	for _, k := range []struct {
		kind   string
		tracks map[int]*Track
	}{{"audio", s.audioTracks}, {"video", s.videoTracks}} {
		count := 0
		for _, st := range streams {
			if st.isType(k.kind) {
				count++
			}
		}
		for n := range k.tracks {
			if n >= count {
				return Invalidf("Unknown output %s track", k.kind)
			}
		}
	}
	return nil
}
