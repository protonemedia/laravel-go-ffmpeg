package ffmpeg

import (
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	json "encoding/json/v2"
)

func nan() float64 { return math.NaN() }

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// ProbeCache is an application-owned, in-memory cache of complete probe snapshots. It is
// safe for concurrent use.
type ProbeCache struct {
	mu      sync.Mutex
	entries map[probeKey]probeEntry
}

type probeKey struct {
	identity uint64
	redact   bool
	version  string
}

type probeEntry struct {
	expiry time.Time
	result *ProbeResult
}

// Probe runs FFprobe for the format, stream and chapter sections of this input. FFprobe's
// format.filename is replaced with the media's display label.
func (m *Media) Probe() (*ProbeResult, error) {
	return readSections(m, m.Engine.clone(), []string{"-show_format", "-show_streams", "-show_chapters"}, nil)
}

// IsValid reports whether the input has a readable audio stream or motion video.
func (m *Media) IsValid() bool {
	result, err := m.Probe()
	return err == nil && (result.HasAudio() || result.HasVideo())
}

// ProbeQuery starts a bounded query of this input. The default interval is the first ten seconds.
func (m *Media) ProbeQuery() *ProbeQuery {
	return &ProbeQuery{media: m.clone(), start: 0, seconds: 10, outputBytes: 4 << 20, timeout: 30}
}

// ProbeCached probes through cache, keyed by the media's identity and an application-supplied
// content version. A hit skips reading the source, so change the key when its bytes change.
func (m *Media) ProbeCached(cache *ProbeCache, versionedKey string, ttl time.Duration) (*ProbeResult, error) {
	if versionedKey == "" || ttl <= 0 {
		return nil, Invalid("Probe caching requires a versioned key and positive TTL")
	}
	key := probeKey{m.Identity(), m.Engine.Config.RedactCredentials, versionedKey}
	now := time.Now()
	cache.mu.Lock()
	if cache.entries == nil {
		cache.entries = map[probeKey]probeEntry{}
	}
	for k, entry := range cache.entries {
		if !entry.expiry.After(now) {
			delete(cache.entries, k)
		}
	}
	entry, hit := cache.entries[key]
	cache.mu.Unlock()
	if hit {
		return entry.result, nil
	}
	snapshot, err := m.Probe()
	if err != nil {
		return nil, err
	}
	cache.mu.Lock()
	cache.entries[key] = probeEntry{time.Now().Add(ttl), snapshot}
	cache.mu.Unlock()
	return snapshot, nil
}

// withBudget layers an operation budget over the caller's deadline and cancellation check,
// including the version and protocol checks.
func withBudget[T any](parent *Engine, timeout time.Duration, operation func(*Engine) (T, error)) (T, error) {
	if parent.Config.Timeout > 0 {
		timeout = min(timeout, parent.Config.Timeout)
	}
	engine := parent.WithDeadline(time.Now().Add(timeout)).CancelWhen(func() bool { return parent.check() != nil })
	result, err := operation(engine)
	if isKind(err, ErrCancelled) {
		if perr := parent.check(); perr != nil {
			var zero T
			return zero, perr
		}
	}
	return result, err
}

func isKind(err error, kind Kind) bool {
	e, ok := err.(*Error)
	return ok && e.Kind == kind
}

func readSections(m *Media, engine *Engine, options []string, bounds *QueryBounds) (*ProbeResult, error) {
	args := append([]string{"-v", "error", "-print_format", "json"}, options...)
	inputArgs, err := m.ProbeArgs()
	if err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(inputArgs); i++ {
		if inputArgs[i] == "-protocol_whitelist" {
			if err := requireInputProtocols(engine, inputArgs[i+1]); err != nil {
				return nil, err
			}
			break
		}
	}
	args = append(args, inputArgs...)
	path := args[len(args)-1]
	if bounds != nil {
		// The byte limit applies to query JSON, even when it is smaller than the version banner.
		if engine.Config.VerifyVersion && bounds.OutputBytes < engine.Config.MaxOutputBytes {
			if _, _, err := engine.Versions(); err != nil {
				return nil, err
			}
		}
		engine = engine.clone()
		engine.Config.MaxOutputBytes = min(engine.Config.MaxOutputBytes, bounds.OutputBytes)
	}
	replacements := newRedactions(path, engine.Config.RedactCredentials)
	output, err := engine.RunProbe(args...)
	if err != nil {
		if e, ok := err.(*Error); ok && e.Kind == ErrProcess {
			e.Diagnostics = replacements.text(e.Diagnostics)
		}
		return nil, err
	}
	var data any
	if json.Unmarshal(output.Stdout, &data) != nil {
		return nil, Invalid("FFprobe returned invalid JSON")
	}
	data = replacements.apply(data)
	if object, ok := data.(map[string]any); ok && bounds == nil {
		if format, ok := object["format"].(map[string]any); ok {
			format["filename"] = m.Label()
		}
	}
	if err := engine.check(); err != nil {
		return nil, err
	}
	identity := m.Identity()
	return fromSections(data, &identity, bounds)
}

var sensitiveQueryNames = []string{"token", "sig", "key", "auth", "pass", "secret", "credential", "policy"}

type redactions struct {
	pattern      *regexp.Regexp
	replacements map[string]string
}

// FFprobe may echo a full input or an isolated URL parameter into decoded tag strings.
func newRedactions(input string, credentials bool) *redactions {
	items := map[string]string{}
	var order []string
	add := func(value, replacement string) {
		if _, ok := items[value]; !ok {
			order = append(order, value)
		}
		items[value] = replacement
	}
	add(input, "[input]")
	if u, err := url.Parse(input); credentials && err == nil && u.Scheme != "" {
		if u.User != nil {
			values := []string{u.User.Username()}
			if p, ok := u.User.Password(); ok {
				values = append(values, p)
			}
			for _, value := range values {
				if value == "" {
					continue
				}
				add(value, "[redacted]")
				// User information uses percent escapes with a literal plus.
				if decoded, err := url.QueryUnescape(strings.ReplaceAll(value, "+", "%2B")); err == nil {
					add(decoded, "[redacted]")
				}
			}
		}
		if u.RawQuery != "" {
			add(u.RawQuery, "[query]")
			for param := range strings.SplitSeq(u.RawQuery, "&") {
				rawName, raw, ok := strings.Cut(param, "=")
				if !ok {
					continue
				}
				name, err1 := url.QueryUnescape(rawName)
				decoded, err2 := url.QueryUnescape(raw)
				if err1 != nil || err2 != nil {
					continue
				}
				name = strings.ToLower(name)
				sensitive := len(raw) >= 16
				for _, key := range sensitiveQueryNames {
					sensitive = sensitive || strings.Contains(name, key)
				}
				if raw != "" && sensitive {
					add(raw, "[redacted]")
					add(decoded, "[redacted]")
				}
			}
		}
	}
	var needles []string
	for _, value := range order {
		if value != "" {
			needles = append(needles, value)
		}
	}
	// Prefer the complete input or query when a parameter also matches at this position.
	slices.SortStableFunc(needles, func(a, b string) int { return len(b) - len(a) })
	quoted := make([]string, len(needles))
	for i, n := range needles {
		quoted[i] = regexp.QuoteMeta(n)
	}
	r := &redactions{replacements: items}
	if len(quoted) > 0 {
		r.pattern = regexp.MustCompile(strings.Join(quoted, "|"))
	}
	return r
}

func (r *redactions) text(text string) string {
	if r.pattern == nil {
		return text
	}
	return r.pattern.ReplaceAllStringFunc(text, func(m string) string { return r.replacements[m] })
}

func (r *redactions) apply(value any) any {
	switch v := value.(type) {
	case string:
		return r.text(v)
	case []any:
		for i := range v {
			v[i] = r.apply(v[i])
		}
	case map[string]any:
		for k := range v {
			v[k] = r.apply(v[k])
		}
	}
	return value
}

func lookup(data any, path string) (any, bool) {
	if object, ok := data.(map[string]any); ok {
		if v, ok := object[path]; ok {
			return v, true
		}
	}
	value := data
	for key := range strings.SplitSeq(path, ".") {
		switch v := value.(type) {
		case []any:
			i, err := strconv.ParseUint(key, 10, 64)
			if err != nil || i >= uint64(len(v)) {
				return nil, false
			}
			value = v[i]
		case map[string]any:
			next, ok := v[key]
			if !ok {
				return nil, false
			}
			value = next
		default:
			return nil, false
		}
	}
	return value, true
}

func number(value any) (float64, bool) {
	var f float64
	switch v := value.(type) {
	case float64:
		f = v
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	return f, finite(f)
}

// Stream is a stream in FFprobe order, with the fields the binary supplied.
type Stream struct {
	data   map[string]any
	source *uint64
}

// SourceIdentity returns the [Media.Identity] of the probed input, which lets an export map
// this stream back to its input. It returns false for a snapshot restored with
// [ProbeResultFromMetadata].
func (s Stream) SourceIdentity() (uint64, bool) {
	if s.source == nil {
		return 0, false
	}
	return *s.source, true
}

// JSON returns this stream's raw object from FFprobe's streams section.
func (s Stream) JSON() map[string]any { return s.data }

// MarshalJSON writes the stream's raw FFprobe object.
func (s Stream) MarshalJSON() ([]byte, error) { return json.Marshal(s.data, json.Deterministic(true)) }

// Get looks up a field by its exact key, then as a dotted path through nested objects and
// numeric array indexes, such as tags.language or disposition.default.
func (s Stream) Get(key string) (any, bool) { return lookup(s.data, key) }

// Index returns the absolute index in the source, including streams a selector left out.
func (s Stream) Index() (int, bool) {
	v, ok := s.Get("index")
	f, isNumber := v.(float64)
	if !ok || !isNumber || f < 0 || f != math.Trunc(f) || f > math.MaxUint32 {
		return 0, false
	}
	return int(f), true
}

func (s Stream) text(key string) (string, bool) {
	v, ok := s.Get(key)
	text, isText := v.(string)
	return text, ok && isText && text != ""
}

// CodecType returns FFprobe's codec_type, such as video, audio or subtitle.
func (s Stream) CodecType() (string, bool) { return s.text("codec_type") }

// Codec returns FFprobe's codec_name, such as h264 or aac.
func (s Stream) Codec() (string, bool) { return s.text("codec_name") }

// Tag returns a stream tag. Tag names are literal and case sensitive, including names
// containing dots.
func (s Stream) Tag(key string) (string, bool) {
	tags, _ := s.data["tags"].(map[string]any)
	v, ok := tags[key].(string)
	return v, ok
}

// Language returns the stream's language tag, usually an ISO 639-2 code such as eng.
func (s Stream) Language() (string, bool) { return s.Tag("language") }

func (s Stream) disposition(name string) bool {
	d, _ := s.data["disposition"].(map[string]any)
	switch v := d[name].(type) {
	case bool:
		return v
	case float64:
		return v == 1
	case string:
		return v == "1"
	}
	return false
}

// IsDefault reports whether FFprobe's disposition.default flag is set.
func (s Stream) IsDefault() bool { return s.disposition("default") }

// IsForced reports whether FFprobe's disposition.forced flag is set, as on forced subtitles.
func (s Stream) IsForced() bool { return s.disposition("forced") }

// IsCoverArt reports whether the stream is an embedded cover image, from FFprobe's
// disposition.attached_pic flag.
func (s Stream) IsCoverArt() bool { return s.disposition("attached_pic") }

func (s Stream) positiveInteger(name string) (uint64, bool) {
	v, ok := s.Get(name)
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if n > 0 && n == math.Trunc(n) && n <= math.MaxUint64 {
			return uint64(n), true
		}
	case string:
		if u, err := strconv.ParseUint(strings.TrimSpace(n), 10, 64); err == nil && u > 0 {
			return u, true
		}
	}
	return 0, false
}

// Channels returns the number of audio channels from FFprobe's channels.
func (s Stream) Channels() (int, bool) {
	n, ok := s.positiveInteger("channels")
	return int(n), ok && n <= math.MaxUint32
}

// SampleRate returns the audio sample rate in hertz from FFprobe's sample_rate.
func (s Stream) SampleRate() (int, bool) {
	n, ok := s.positiveInteger("sample_rate")
	return int(n), ok && n <= math.MaxUint32
}

// Bitrate returns the bitrate in bits per second from FFprobe's bit_rate.
func (s Stream) Bitrate() (uint64, bool) { return s.positiveInteger("bit_rate") }

func (s Stream) dimension(name string) (int, bool) {
	v, ok := s.Get(name)
	if !ok {
		return 0, false
	}
	f, ok := number(v)
	f = math.Trunc(f)
	if !ok || f < 1 || f > math.MaxUint32 {
		return 0, false
	}
	return int(f), true
}

// Width returns the frame width in pixels, before any sample aspect ratio correction.
func (s Stream) Width() (int, bool) { return s.dimension("width") }

// Height returns the frame height in pixels.
func (s Stream) Height() (int, bool) { return s.dimension("height") }

// FrameRate returns the average frames per second from FFprobe's avg_frame_rate, such as
// 30000/1001. It returns false when the rate is missing, zero or 0/0.
func (s Stream) FrameRate() (float64, bool) {
	v, ok := s.Get("avg_frame_rate")
	if !ok {
		return 0, false
	}
	var fps float64
	if text, isText := v.(string); isText && strings.Contains(text, "/") {
		n, d, _ := strings.Cut(text, "/")
		den, err := strconv.ParseFloat(strings.TrimSpace(d), 64)
		if err != nil || !finite(den) || den <= 0 {
			return 0, false
		}
		num, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return 0, false
		}
		fps = num / den
	} else if fps, ok = number(v); !ok {
		return 0, false
	}
	return fps, finite(fps) && fps > 0
}

func (s Stream) isVideo() bool {
	t, _ := s.CodecType()
	return t == "video" && !s.IsCoverArt()
}

func (s Stream) isType(kind string) bool {
	t, _ := s.CodecType()
	return t == kind
}

// QueryBounds is the interval a query requested from the demuxer. Seeking can start at a
// nearby keyframe.
type QueryBounds struct {
	// Start is the requested read position in seconds from the start of the input.
	Start float64 `json:"start"`
	// Duration is the length of the read interval in seconds, or nil when the query reads a
	// packet count.
	Duration *float64 `json:"duration"`
	// Packets is the number of packets to read from Start, or nil when the query reads a
	// time interval.
	Packets *int `json:"packets"`
	// Interval is the -read_intervals value passed to FFprobe, such as 12%+5 or 2%+#100.
	Interval string `json:"interval"`
	// OutputBytes is the largest accepted FFprobe JSON output.
	OutputBytes int `json:"output_bytes"`
	// Timeout is the time budget of the whole query in seconds.
	Timeout float64 `json:"timeout"`
}

// ProbeResult is a snapshot of the raw FFprobe sections. It encodes as the captured JSON.
type ProbeResult struct {
	data    map[string]any
	streams []Stream
	bounds  *QueryBounds
}

// ProbeResultFromMetadata restores a complete metadata snapshot, for example from an
// application cache, from the JSON that [ProbeResult.MarshalJSON] wrote.
func ProbeResultFromMetadata(data []byte) (*ProbeResult, error) {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, &Error{Kind: ErrJSON, Err: err}
	}
	return fromSections(value, nil, nil)
}

func fromSections(value any, source *uint64, bounds *QueryBounds) (*ProbeResult, error) {
	data, ok := value.(map[string]any)
	if !ok {
		return nil, Invalid("Invalid FFprobe sections")
	}
	format, hasFormat := data["format"]
	if _, isObject := format.(map[string]any); hasFormat && !isObject {
		return nil, Invalid("Invalid FFprobe sections")
	}
	_, hasStreams := data["streams"]
	if bounds == nil && (!hasFormat || !hasStreams) {
		return nil, Invalid("FFprobe metadata requires format and streams")
	}
	for _, key := range []string{"streams", "packets", "frames", "chapters"} {
		rows, ok := data[key]
		if !ok {
			continue
		}
		list, isList := rows.([]any)
		valid := isList
		for _, row := range list {
			if _, isObject := row.(map[string]any); !isObject {
				valid = false
			}
		}
		if !valid {
			return nil, Invalidf("Invalid FFprobe %s section", key)
		}
	}
	result := &ProbeResult{data: data, bounds: bounds}
	rows, _ := data["streams"].([]any)
	for _, row := range rows {
		result.streams = append(result.streams, Stream{data: row.(map[string]any), source: source})
	}
	return result, nil
}

// JSON returns the captured FFprobe JSON, with sections such as format and streams at the
// top level.
func (p *ProbeResult) JSON() map[string]any { return p.data }

// MarshalJSON writes the captured FFprobe JSON.
func (p *ProbeResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.data, json.Deterministic(true))
}

// Get looks up a field by its exact key, then as a dotted path through nested objects and
// numeric array indexes, such as format.tags.title or streams.0.codec_name.
func (p *ProbeResult) Get(key string) (any, bool) { return lookup(p.data, key) }

// Duration returns the container duration in seconds from FFprobe's format.duration. It
// returns false when the value is missing, negative or not a finite number, and in queries
// that leave out the format section.
func (p *ProbeResult) Duration() (float64, bool) {
	v, ok := p.Get("format.duration")
	if !ok {
		return 0, false
	}
	d, ok := number(v)
	return d, ok && d >= 0
}

// Tag returns a container tag from format.tags. Tag names are literal and case sensitive.
func (p *ProbeResult) Tag(key string) (string, bool) {
	format, _ := p.data["format"].(map[string]any)
	tags, _ := format["tags"].(map[string]any)
	v, ok := tags[key].(string)
	return v, ok
}

func (p *ProbeResult) rows(section string) []map[string]any {
	list, _ := p.data[section].([]any)
	rows := make([]map[string]any, 0, len(list))
	for _, row := range list {
		rows = append(rows, row.(map[string]any))
	}
	return rows
}

// Chapters returns the raw rows of FFprobe's chapters section.
func (p *ProbeResult) Chapters() []map[string]any { return p.rows("chapters") }

// Frames returns the raw rows of FFprobe's frames section, present in queries built with
// [ProbeQuery.Frames] or [ProbeQuery.Keyframes].
func (p *ProbeResult) Frames() []map[string]any { return p.rows("frames") }

// Packets returns the raw rows of FFprobe's packets section, present in queries built with
// [ProbeQuery.Packets].
func (p *ProbeResult) Packets() []map[string]any { return p.rows("packets") }

// Bounds returns the bounds of a query. An ordinary metadata snapshot has none.
func (p *ProbeResult) Bounds() (*QueryBounds, bool) { return p.bounds, p.bounds != nil }

// Streams returns every stream in FFprobe order.
func (p *ProbeResult) Streams() []Stream { return p.streams }

func (p *ProbeResult) filter(keep func(Stream) bool) []Stream {
	var out []Stream
	for _, s := range p.streams {
		if keep(s) {
			out = append(out, s)
		}
	}
	return out
}

// VideoStreams returns the motion video streams in FFprobe order, without cover art.
func (p *ProbeResult) VideoStreams() []Stream { return p.filter(Stream.isVideo) }

// AudioStreams returns the audio streams in FFprobe order.
func (p *ProbeResult) AudioStreams() []Stream {
	return p.filter(func(s Stream) bool { return s.isType("audio") })
}

// SubtitleStreams returns the subtitle streams in FFprobe order.
func (p *ProbeResult) SubtitleStreams() []Stream {
	return p.filter(func(s Stream) bool { return s.isType("subtitle") })
}

// CoverArt returns the video streams flagged as embedded cover images.
func (p *ProbeResult) CoverArt() []Stream {
	return p.filter(func(s Stream) bool { return s.isType("video") && s.IsCoverArt() })
}

func first(streams []Stream) (Stream, bool) {
	if len(streams) == 0 {
		return Stream{}, false
	}
	return streams[0], true
}

// Video returns the first motion video stream, skipping cover art.
func (p *ProbeResult) Video() (Stream, bool) { return first(p.VideoStreams()) }

// Audio returns the first audio stream.
func (p *ProbeResult) Audio() (Stream, bool) { return first(p.AudioStreams()) }

// Subtitle returns the first subtitle stream.
func (p *ProbeResult) Subtitle() (Stream, bool) { return first(p.SubtitleStreams()) }

// HasVideo reports whether the snapshot holds motion video. Cover art alone doesn't count.
func (p *ProbeResult) HasVideo() bool { _, ok := p.Video(); return ok }

// HasAudio reports whether the snapshot holds an audio stream.
func (p *ProbeResult) HasAudio() bool { _, ok := p.Audio(); return ok }

type queryMode int

const (
	modeStreams queryMode = iota
	modePackets
	modeFrames
	modeKeyframes
)

// ProbeQuery is a lazy, bounded FFprobe query. Build the selector and limits, then run it
// with [ProbeQuery.Get].
type ProbeQuery struct {
	media                     *Media
	selector                  *string
	mode                      queryMode
	sections                  []section
	countFrames, countPackets bool
	start, seconds            float64
	packets                   int
	outputBytes               int
	timeout                   float64
}

type section struct {
	name   string
	fields []string
}

// SelectStreams limits streams, packets and frames to FFprobe's -select_streams specifier:
// an absolute index, or v, V, a, s, d or t with an optional :N ordinal, such as v:0.
func (q *ProbeQuery) SelectStreams(selector string) *ProbeQuery {
	q.selector = &selector
	return q
}

// Entries replaces the selected sections and their field names. Call it once per section,
// in order, as in Entries("frame", "pts_time", "key_frame").
func (q *ProbeQuery) Entries(sectionName string, fields ...string) *ProbeQuery {
	q.sections = append(q.sections, section{sectionName, fields})
	return q
}

// Packets adds demuxed packets to the result with -show_packets. It replaces a frame or
// keyframe mode.
func (q *ProbeQuery) Packets() *ProbeQuery { q.mode = modePackets; return q }

// Frames adds decoded frames to the result with -show_frames. It replaces a packet or
// keyframe mode.
func (q *ProbeQuery) Frames() *ProbeQuery { q.mode = modeFrames; return q }

// Keyframes adds only decoded keyframes, with -show_frames and -skip_frame nokey. It
// replaces a packet or frame mode.
func (q *ProbeQuery) Keyframes() *ProbeQuery { q.mode = modeKeyframes; return q }

// CountFrames passes -count_frames, so FFprobe reports nb_read_frames for each stream.
func (q *ProbeQuery) CountFrames() *ProbeQuery { q.countFrames = true; return q }

// CountPackets passes -count_packets, so FFprobe reports nb_read_packets for each stream.
func (q *ProbeQuery) CountPackets() *ProbeQuery { q.countPackets = true; return q }

// ReadInterval reads duration seconds starting near start seconds. Get accepts a start up
// to 315,360,000 seconds and a duration from 1 microsecond to 300 seconds.
func (q *ProbeQuery) ReadInterval(start, duration float64) *ProbeQuery {
	q.start, q.seconds, q.packets = start, duration, 0
	return q
}

// ReadPackets reads count packets, between 1 and 100,000, starting near start seconds. A
// packet count limits demuxed packets, which may differ from the decoded frames.
func (q *ProbeQuery) ReadPackets(count int, start float64) *ProbeQuery {
	q.start, q.seconds, q.packets = start, 0, max(count, -1)
	if count <= 0 {
		q.packets = -1
	}
	return q
}

// Limits caps FFprobe's JSON output (1 byte to 16 MiB, default 4 MiB) and the query's total
// run time (above zero up to 120 seconds, default 30). The engine's own limits still apply.
func (q *ProbeQuery) Limits(outputBytes int, timeout time.Duration) *ProbeQuery {
	q.outputBytes, q.timeout = outputBytes, timeout.Seconds()
	return q
}

func trimSeconds(v float64) string {
	s := strconv.FormatFloat(max(v, 0), 'f', 6, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

func (q *ProbeQuery) bounds() (*QueryBounds, error) {
	if !(q.start >= 0 && q.start <= 315_360_000) {
		return nil, Invalid("Probe start must be between 0 and 315360000 seconds")
	}
	b := &QueryBounds{Start: q.start, OutputBytes: q.outputBytes, Timeout: q.timeout}
	var end string
	switch {
	case q.packets == 0 && q.seconds >= 0.000001 && q.seconds <= 300:
		b.Duration = new(q.seconds)
		end = trimSeconds(q.seconds)
	case q.packets >= 1 && q.packets <= 100_000:
		b.Packets = new(q.packets)
		end = "#" + strconv.Itoa(q.packets)
	default:
		return nil, Invalid("Probe interval requires 1 microsecond to 300 seconds or 1 to 100000 packets")
	}
	if q.outputBytes < 1 || q.outputBytes > 16<<20 || !(q.timeout > 0 && q.timeout <= 120) {
		return nil, Invalid("Probe limits require 1 to 16777216 output bytes and a positive timeout up to 120 seconds")
	}
	b.Interval = trimSeconds(q.start) + "%+" + end
	return b, nil
}

var (
	indexPattern    = regexp.MustCompile(`^[0-9]{1,6}$`)
	selectorPattern = regexp.MustCompile(`^[vVasdt](?::[0-9]{1,6})?$`)
	fieldPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

func (q *ProbeQuery) entryArgs(args []string) ([]string, error) {
	if q.sections == nil {
		return args, nil
	}
	if len(q.sections) > 9 {
		return nil, Invalid("Select between 1 and 9 FFprobe sections")
	}
	var entries []string
	for i, s := range q.sections {
		for _, earlier := range q.sections[:i] {
			if earlier.name == s.name {
				return nil, Invalid("Duplicate FFprobe section")
			}
		}
		switch s.name {
		case "format", "format_tags":
			args = append(args, "-show_format")
		case "chapter", "chapter_tags":
			args = append(args, "-show_chapters")
		case "stream", "stream_tags", "stream_disposition", "packet", "frame":
		default:
			return nil, Invalid("Unknown FFprobe section")
		}
		valid := len(s.fields) >= 1 && len(s.fields) <= 64
		for _, f := range s.fields {
			valid = valid && fieldPattern.MatchString(f)
		}
		if !valid {
			return nil, Invalid("Each FFprobe section requires 1 to 64 valid field names")
		}
		entries = append(entries, s.name+"="+strings.Join(s.fields, ","))
	}
	return append(args, "-show_entries", strings.Join(entries, ":")), nil
}

// Get runs the query within its budget and the engine's process limits.
func (q *ProbeQuery) Get() (*ProbeResult, error) {
	bounds, err := q.bounds()
	if err != nil {
		return nil, err
	}
	args := []string{"-read_intervals", bounds.Interval, "-show_streams"}
	if q.selector != nil {
		if !indexPattern.MatchString(*q.selector) && !selectorPattern.MatchString(*q.selector) {
			return nil, Invalid("Invalid FFprobe stream selector")
		}
		args = append(args, "-select_streams", *q.selector)
	}
	switch q.mode {
	case modePackets:
		args = append(args, "-show_packets")
	case modeFrames, modeKeyframes:
		args = append(args, "-show_frames")
	}
	if q.mode == modeKeyframes {
		args = append(args, "-skip_frame", "nokey")
	}
	if q.countFrames {
		args = append(args, "-count_frames")
	}
	if q.countPackets {
		args = append(args, "-count_packets")
	}
	if args, err = q.entryArgs(args); err != nil {
		return nil, err
	}
	return withBudget(q.media.Engine, time.Duration(q.timeout*float64(time.Second)), func(engine *Engine) (*ProbeResult, error) {
		return readSections(q.media, engine, args, bounds)
	})
}
