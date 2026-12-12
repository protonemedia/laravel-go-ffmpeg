package ffmpeg

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type sourceKind int

const (
	sourceFile sourceKind = iota
	sourcePrepared
	sourceURL
	sourceRTSP
	sourceLive
)

type source struct {
	kind      sourceKind
	path      string
	label     string
	url       *url.URL
	transport string
	timeoutUS uint64
}

// Media is an input opened by an [Engine]: a local file, a URL, a camera, or a prepared
// download, image sequence or concat list. Copies keep a prepared input's private
// workspace alive until the last one is unreachable.
type Media struct {
	// Engine probes and processes this input. RTSP and live sources get a copy with
	// credential redaction turned on.
	Engine    *Engine
	source    source
	origin    *origin
	transport []string
	options   []string
	workspace *Workspace
}

type origin struct {
	id    uint64
	label string
}

func newMedia(engine *Engine, s source) *Media {
	return &Media{Engine: engine, source: s}
}

func (m *Media) clone() *Media {
	c := *m
	c.transport = slices.Clone(m.transport)
	c.options = slices.Clone(m.options)
	return &c
}

func prepared(engine *Engine, w *Workspace, path, label string, transport []string) *Media {
	m := newMedia(engine, source{kind: sourcePrepared, path: path, label: label})
	m.workspace = w
	m.transport = transport
	return m
}

// Open opens a trusted local file in place, including a local playlist next to its
// segments. The file is read when the media is probed or processed.
func (e *Engine) Open(path string) *Media {
	return newMedia(e, source{kind: sourceFile, path: path})
}

// OpenURL streams a standalone HTTP(S) input through FFmpeg with a per-input protocol allowlist.
func (e *Engine) OpenURL(rawURL string) (*Media, error) {
	u, err := parseMediaURL(rawURL, []string{"https", "http"}, false)
	if err != nil {
		return nil, err
	}
	if err := standalonePath(u.Path); err != nil {
		return nil, err
	}
	return newMedia(e, source{kind: sourceURL, url: u}), nil
}

// DownloadURL stages an authenticated download in a private file before FFmpeg reads it.
// It rejects redirects, partial responses and manifests.
func (e *Engine) DownloadURL(rawURL string, headers http.Header) (*Media, error) {
	u, err := parseMediaURL(rawURL, []string{"https", "http"}, false)
	if err != nil {
		return nil, err
	}
	if err := standalonePath(u.Path); err != nil {
		return nil, err
	}
	var pairs []string
	for name, values := range headers {
		for _, value := range values {
			for _, b := range []byte(value) {
				if b < 32 || b == 127 {
					return nil, Invalid("HTTP header values must be single-line text without control characters")
				}
			}
			pairs = append(pairs, strings.ToLower(name)+"\x00"+value)
		}
	}
	slices.Sort(pairs)
	w, err := NewWorkspace(e)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(w.Path(), "download")
	if err := e.check(); err != nil {
		return nil, err
	}
	timeout, err := e.ioTimeout(60 * time.Second)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, Invalid("Could not initialize the HTTP client")
	}
	request.Header = headers.Clone()
	response, err := client.Do(request)
	if err != nil {
		return nil, Invalid("Could not download the media input")
	}
	defer response.Body.Close()
	if err := e.stageResponse(target, response.StatusCode, response.ContentLength, response.Body); err != nil {
		return nil, err
	}
	m := prepared(e, w, target, "[download]", nil)
	m.origin = &origin{hashOf("download", u.String(), pairs), "[download]"}
	return m, nil
}

func (e *Engine) stageResponse(target string, status int, length int64, body io.Reader) error {
	if status != http.StatusOK {
		return Invalid("Media download requires a complete HTTP 200 response")
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ioError(err)
	}
	defer out.Close()
	var total int64
	buf := make([]byte, 65536)
	for {
		if err := e.check(); err != nil {
			return err
		}
		n, err := body.Read(buf)
		if n > 0 {
			total += int64(n)
			if _, werr := out.Write(buf[:n]); werr != nil {
				return ioError(werr)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return Invalid("Could not read the HTTP response")
		}
	}
	if total == 0 || (length >= 0 && total != length) {
		return Invalid("Incomplete media download")
	}
	return rejectManifestContent(target)
}

// OpenRTSP opens an RTSP camera over tcp or udp. The timeout, at most 300 seconds, becomes
// FFmpeg's socket timeout and caps the process timeout. The URL may contain credentials;
// credential redaction is always on for this input.
func (e *Engine) OpenRTSP(rawURL, transport string, timeout time.Duration) (*Media, error) {
	u, err := parseMediaURL(rawURL, []string{"rtsp"}, true)
	if err != nil {
		return nil, err
	}
	if (transport != "tcp" && transport != "udp") || timeout <= 0 || timeout > 300*time.Second {
		return nil, Invalid("RTSP requires tcp or udp and a positive timeout of at most 300 seconds")
	}
	engine := e.clone()
	if engine.Config.Timeout <= 0 || timeout < engine.Config.Timeout {
		engine.Config.Timeout = timeout
	}
	engine.Config.RedactCredentials = true
	return newMedia(engine, source{kind: sourceRTSP, url: u, transport: transport,
		timeoutUS: max(uint64(timeout.Microseconds()), 1)}), nil
}

// LiveSource opens a continuous HTTP(S) or RTSP stream, such as the source of a live HLS
// session, with a 15-second network timeout and credential redaction always on. HTTP
// sources are limited to the MPEG-TS, Matroska, WebM, MOV and FLV formats.
func (e *Engine) LiveSource(rawURL string) (*Media, error) {
	u, err := parseMediaURL(rawURL, []string{"http", "https", "rtsp"}, false)
	if err != nil {
		return nil, err
	}
	engine := e.clone()
	engine.Config.RedactCredentials = true
	return newMedia(engine, source{kind: sourceLive, url: u}), nil
}

// OpenSequence reads exactly count contiguous PNG or JPEG files, numbered from start. The
// pattern has one %d or %0Nd in its file name, and rate is a positive decimal or rational
// such as 30000/1001.
func (e *Engine) OpenSequence(pattern string, count int, rate string, start int) (*Media, error) {
	seq, err := newSequence(pattern, count, rate, start)
	if err != nil {
		return nil, err
	}
	w, err := NewWorkspace(e)
	if err != nil {
		return nil, err
	}
	for offset := range count {
		if err := e.check(); err != nil {
			return nil, err
		}
		if err := linkOrCopy(seq.source(offset), filepath.Join(w.Path(), seq.stagedName(offset))); err != nil {
			return nil, err
		}
	}
	return seq.finish(e, w)
}

type sequence struct {
	parent, prefix, suffix string
	width                  int
	ext                    string
	start, count           int
	rate                   string
}

var (
	ratePattern     = regexp.MustCompile(`^\d+(?:\.\d+|/[1-9]\d*)?$`)
	sequencePattern = regexp.MustCompile(`^([^%]*)%(?:0([1-9][0-9]?))?d([^%]*)$`)
)

func newSequence(pattern string, count int, rate string, start int) (*sequence, error) {
	if count <= 0 || start < 0 || start > int(^uint(0)>>1)-(count-1) {
		return nil, Invalid("Invalid image sequence range")
	}
	if !ratePattern.MatchString(rate) || !positiveParts(rate) {
		return nil, Invalid("Image sequence frame rate must be a positive decimal or rational")
	}
	name := filepath.Base(pattern)
	if pattern == "" || strings.HasSuffix(pattern, "/") {
		return nil, Invalid("Missing image sequence filename")
	}
	m := sequencePattern.FindStringSubmatch(name)
	if m == nil {
		return nil, Invalid("Expected one %d or %0Nd placeholder")
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	parent := filepath.Dir(pattern)
	if strings.Contains(parent, "%") || (ext != "png" && ext != "jpg" && ext != "jpeg") {
		return nil, Invalid("Expected a PNG or JPEG sequence with a placeholder in its filename")
	}
	width, _ := strconv.Atoi(m[2])
	return &sequence{parent: parent, prefix: m[1], suffix: m[3], width: width, ext: ext,
		start: start, count: count, rate: rate}, nil
}

func positiveParts(rate string) bool {
	for part := range strings.SplitSeq(rate, "/") {
		f, err := strconv.ParseFloat(part, 64)
		if err != nil || !(f > 0) || f-f != 0 {
			return false
		}
	}
	return true
}

func (s *sequence) source(offset int) string {
	return filepath.Join(s.parent, fmt.Sprintf("%s%0*d%s", s.prefix, s.width, s.start+offset, s.suffix))
}

func (s *sequence) stagedName(offset int) string {
	return fmt.Sprintf("image-%08d.%s", offset, s.ext)
}

func (s *sequence) finish(e *Engine, w *Workspace) (*Media, error) {
	var first [2]uint32
	for offset := range s.count {
		if err := e.check(); err != nil {
			return nil, err
		}
		size, err := imageSize(filepath.Join(w.Path(), s.stagedName(offset)), s.ext)
		if err != nil {
			return nil, Invalidf("Sequence image %d has an invalid %s header", offset, s.ext)
		}
		if size[0] == 0 || size[1] == 0 || (offset > 0 && size != first) {
			return nil, Invalidf("Sequence image %d has inconsistent dimensions", offset)
		}
		first = size
	}
	target := filepath.Join(w.Path(), "image-%08d."+s.ext)
	transport := []string{"-f", "image2", "-pattern_type", "sequence", "-framerate", s.rate,
		"-start_number", "0", "-start_number_range", "1"}
	m := prepared(e, w, target, "[image sequence]", transport)
	m.origin = &origin{hashOf("sequence", s.parent, s.prefix, s.suffix, s.width, s.ext, s.start, s.count, s.rate), "[image sequence]"}
	return m, nil
}

// LocalPath returns the local path FFmpeg reads: the opened file, or the staged file or
// manifest of a prepared input. It returns false for URL, RTSP and live sources.
func (m *Media) LocalPath() (string, bool) {
	if m.source.kind == sourceFile || m.source.kind == sourcePrepared {
		return m.source.path, true
	}
	return "", false
}

// IsRTSP reports whether this is a camera opened with [Engine.OpenRTSP].
func (m *Media) IsRTSP() bool { return m.source.kind == sourceRTSP }

// HasInputOptions reports whether [Media.WithInputOptions] added options to this input.
func (m *Media) HasInputOptions() bool { return len(m.options) > 0 }

// Label returns a display name that hides URLs: the local file path, or a placeholder such
// as [url], [RTSP camera], [download] or [concat]. Probe results use it as the format's filename.
func (m *Media) Label() string {
	if m.origin != nil {
		return m.origin.label
	}
	switch m.source.kind {
	case sourceFile:
		return m.source.path
	case sourceURL:
		return "[url]"
	case sourceRTSP:
		return "[RTSP camera]"
	case sourceLive:
		return "[live source]"
	}
	return m.source.label
}

// Identity returns a hash of the source, its input options and the FFprobe binary. Probe
// caches and probed stream maps use it to recognize the same input. Don't persist it.
func (m *Media) Identity() uint64 {
	var src uint64
	if m.origin != nil {
		src = m.origin.id
	} else {
		s := m.source
		u := ""
		if s.url != nil {
			u = s.url.String()
		}
		src = hashOf(int(s.kind), s.path, s.label, u, s.transport, s.timeoutUS)
	}
	return hashOf(src, m.options, m.transport, m.Engine.Config.FFprobe)
}

// WithInputOptions returns a copy with options placed before this input's -i, such as
// -hwaccel cuda or -probesize. It fails for options outside the input allowlist under
// Config.RestrictOptions, and always for package-controlled flags.
func (m *Media) WithInputOptions(options ...string) (*Media, error) {
	c := m.clone()
	c.options = append(c.options, options...)
	if err := validateOptions(c.options, scopeInput, c.Engine.Config.RestrictOptions); err != nil {
		return nil, err
	}
	return c, nil
}

// HardwareDecoding returns a copy that decodes this input with a hardware accelerator
// (-hwaccel, with -hwaccel_device and -hwaccel_output_format when set). It replaces earlier
// hardware decoding settings and fails for values outside the input option rules.
func (m *Media) HardwareDecoding(decoding *HardwareDecoding) (*Media, error) {
	if decoding == nil {
		return nil, Invalid("Expected hardware decoding settings")
	}
	tokens := []string{"-hwaccel", decoding.kind}
	if decoding.device != nil {
		tokens = append(tokens, "-hwaccel_device", *decoding.device)
	}
	if decoding.outputFormat != nil {
		tokens = append(tokens, "-hwaccel_output_format", *decoding.outputFormat)
	}
	if err := validateOptions(tokens, scopeInput, true); err != nil {
		return nil, err
	}
	c := m.clone()
	c.options = dropOptions(c.options, func(flag, _ string) bool {
		return listed("-hwaccel -hwaccel_device -hwaccel_output_format", flag)
	})
	return c.WithInputOptions(tokens...)
}

// HardwareDecoding holds the hardware decoding settings of an input for
// [Media.HardwareDecoding]. Start one with [NewHardwareDecoding].
type HardwareDecoding struct {
	kind                 string
	device, outputFormat *string
}

// NewHardwareDecoding returns settings that decode with the accelerator kind, such as cuda,
// vaapi or qsv.
func NewHardwareDecoding(kind string) *HardwareDecoding { return &HardwareDecoding{kind: kind} }

// Device selects the accelerator's device, such as 0 or /dev/dri/renderD128.
func (h *HardwareDecoding) Device(device string) *HardwareDecoding { h.device = &device; return h }

// OutputFormat keeps decoded frames in this format, such as cuda, so they stay in device
// memory for hardware filters and encoders.
func (h *HardwareDecoding) OutputFormat(format string) *HardwareDecoding {
	h.outputFormat = &format
	return h
}

// InputArgs returns the FFmpeg arguments that open this input, ending with -i and its path
// or URL. They include a protocol allowlist, transport options and the input options. It
// fails when a local file is missing.
func (m *Media) InputArgs() ([]string, error) { return m.args(false, -1) }

// ProbeArgs returns the FFprobe arguments for this input. Like [Media.InputArgs], but only
// -analyzeduration and -probesize are kept from the input options.
func (m *Media) ProbeArgs() ([]string, error) { return m.args(true, -1) }

// InspectInputArgs returns the arguments of [Media.InputArgs] with the path or URL replaced
// by [input:index], without checking that a local file exists.
func (m *Media) InspectInputArgs(index int) ([]string, error) { return m.args(false, index) }

func (m *Media) args(probe bool, inspect int) ([]string, error) {
	args := []string{"-protocol_whitelist"}
	var path string
	s := m.source
	switch {
	case s.kind == sourceFile:
		args = append(args, "file")
		if inspect < 0 {
			info, err := os.Stat(s.path)
			if err != nil || !info.Mode().IsRegular() {
				return nil, Invalidf("Cannot read local media file %s", s.path)
			}
			abs, err := filepath.Abs(s.path)
			if err == nil {
				abs, err = filepath.EvalSymlinks(abs)
			}
			if err != nil {
				return nil, ioError(err)
			}
			path = abs
		}
	case s.kind == sourcePrepared:
		args = append(args, "file")
		path = s.path
	case s.kind == sourceRTSP:
		protocols := "tcp,udp,rtp"
		if s.transport == "tcp" {
			protocols = "tcp"
		}
		args = append(args, protocols, "-rtsp_transport", s.transport, "-timeout", strconv.FormatUint(s.timeoutUS, 10))
		path = s.url.String()
	case s.kind == sourceLive && s.url.Scheme == "rtsp":
		args = append(args, "tcp,udp,rtp", "-rtsp_transport", "tcp", "-timeout", "15000000", "-format_whitelist", "rtsp")
		path = s.url.String()
	default:
		protocols := "http,tcp"
		if s.url.Scheme == "https" {
			protocols = "https,tls,tcp"
		}
		args = append(args, protocols, "-rw_timeout", "15000000")
		if s.url.Scheme == "https" {
			args = append(args, "-tls_verify", "1")
		}
		if s.kind == sourceLive {
			args = append(args, "-format_whitelist", "mpegts,matroska,webm,mov,flv")
		}
		path = s.url.String()
	}
	args = append(args, m.transport...)
	if probe {
		for i := 0; i+1 < len(m.options); i++ {
			if m.options[i] == "-analyzeduration" || m.options[i] == "-probesize" {
				args = append(args, m.options[i], m.options[i+1])
			}
		}
	} else {
		args = append(args, m.options...)
	}
	if inspect >= 0 {
		path = fmt.Sprintf("[input:%d]", inspect)
	}
	return append(args, "-i", path), nil
}

// Concat joins this input and the following ones losslessly with FFmpeg's concat demuxer.
// It checks that their stream layouts match before it writes the manifest.
func (m *Media) Concat(following ...*Media) (*Media, error) {
	if len(following) == 0 {
		return nil, Invalid("Concat needs at least two inputs")
	}
	w, err := NewWorkspace(m.Engine)
	if err != nil {
		return nil, err
	}
	manifest := filepath.Join(w.Path(), "inputs.ffconcat")
	list := strings.Builder{}
	list.WriteString("ffconcat version 1.0\n")
	fields := []string{"codec_type", "codec_name", "codec_tag_string", "profile", "level", "time_base",
		"width", "height", "pix_fmt", "sample_aspect_ratio", "r_frame_rate", "sample_rate", "channels",
		"channel_layout", "extradata_size"}
	var previous string
	ids := []uint64{}
	for index, media := range append([]*Media{m}, following...) {
		ids = append(ids, media.Identity())
		path, ok := media.LocalPath()
		if !ok || len(media.transport) > 0 || len(media.options) > 0 {
			return nil, Invalid("Concat requires standalone local inputs without extra options")
		}
		if err := standalonePath(path); err != nil {
			return nil, err
		}
		if err := rejectManifestContent(path); err != nil {
			return nil, err
		}
		probe, err := media.Probe()
		if err != nil {
			return nil, err
		}
		startOK := true
		if v, ok := probe.Get("format.start_time"); ok {
			startOK = jsonNumber(v) == 0
		}
		duration, ok := probe.Duration()
		if !ok || !(duration > 0) || duration-duration != 0 {
			return nil, Invalid("Concat requires inputs with a finite positive duration")
		}
		var layout strings.Builder
		for _, stream := range probe.Streams() {
			for _, f := range fields {
				v, _ := stream.Get(f)
				fmt.Fprintf(&layout, "%v\x00", v)
			}
			layout.WriteByte('\n')
		}
		if layout.Len() == 0 || !startOK || (index > 0 && previous != layout.String()) {
			return nil, Invalidf("Concat input %d has incompatible streams or start time", index)
		}
		previous = layout.String()
		name := fmt.Sprintf("part-%d", index)
		if err := linkOrCopy(path, filepath.Join(w.Path(), name)); err != nil {
			return nil, err
		}
		fmt.Fprintf(&list, "file '%s'\nduration %.6f\n", name, duration)
	}
	if err := os.WriteFile(manifest, []byte(list.String()), 0o600); err != nil {
		return nil, ioError(err)
	}
	c := prepared(m.Engine, w, manifest, "[concat]", []string{"-f", "concat", "-safe", "1"})
	c.origin = &origin{hashOf("concat", ids), "[concat]"}
	return c, nil
}

// jsonNumber reads a number that FFprobe writes as a string or a number, or NaN.
func jsonNumber(v any) float64 {
	switch n := v.(type) {
	case string:
		if f, err := strconv.ParseFloat(n, 64); err == nil {
			return f
		}
	case float64:
		return n
	}
	return nan()
}

func hashOf(values ...any) uint64 {
	h := fnv.New64a()
	for _, v := range values {
		fmt.Fprintf(h, "%T:%v\x1f", v, v)
	}
	return h.Sum64()
}

func parseMediaURL(input string, schemes []string, credentials bool) (*url.URL, error) {
	bad := Invalid("Invalid media URL scheme, credentials, fragment or control characters")
	for _, b := range []byte(input) {
		if b <= 32 || b == 127 {
			return nil, bad
		}
	}
	_, address, ok := strings.Cut(input, "://")
	if !ok {
		return nil, bad
	}
	authority := address
	if i := strings.IndexAny(address, "/?#"); i >= 0 {
		authority = address[:i]
	}
	if authority == "" || strings.Contains(input, `\`) || (!credentials && strings.Contains(authority, "@")) {
		return nil, bad
	}
	u, err := url.Parse(input)
	if err != nil {
		return nil, bad
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if !slices.Contains(schemes, u.Scheme) || u.Hostname() == "" || u.Fragment != "" ||
		strings.HasSuffix(input, "#") || (!credentials && u.User != nil) {
		return nil, bad
	}
	return u, nil
}

func standalonePath(path string) error {
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(path), ".")) {
	case "m3u8", "m3u", "mpd", "ffconcat":
		return Invalid("This input requires a standalone media file")
	}
	return nil
}

var manifestPattern = regexp.MustCompile(`(?i)^(?:\x{feff})?\s*(?:#EXTM3U|ffconcat\s)|<(?:\w+:)?MPD(?:\s|>)`)

func rejectManifestContent(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return ioError(err)
	}
	defer f.Close()
	prefix, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return ioError(err)
	}
	if manifestPattern.MatchString(strings.ToValidUTF8(string(prefix), "�")) {
		return Invalid("Cannot stage a manifest as a standalone media file")
	}
	return nil
}

func linkOrCopy(from, to string) error {
	info, err := os.Stat(from)
	if err != nil || !info.Mode().IsRegular() {
		return Invalidf("Missing media input %s", from)
	}
	// A hard link keeps the bytes if the caller renames or removes the input during the operation.
	if os.Link(from, to) == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return ioError(err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ioError(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return ioError(err)
	}
	return ioError(out.Close())
}

// imageSize reads only the image header, because starting FFprobe for every frame makes
// long timelapses impractical.
func imageSize(path, ext string) ([2]uint32, error) {
	f, err := os.Open(path)
	if err != nil {
		return [2]uint32{}, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	if ext == "png" {
		var header [24]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return [2]uint32{}, err
		}
		if string(header[:16]) != "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR" {
			return [2]uint32{}, errors.New("invalid PNG header")
		}
		return [2]uint32{binary.BigEndian.Uint32(header[16:20]), binary.BigEndian.Uint32(header[20:24])}, nil
	}
	short := func() (uint16, error) {
		var b [2]byte
		_, err := io.ReadFull(r, b[:])
		return binary.BigEndian.Uint16(b[:]), err
	}
	if v, err := short(); err != nil || v != 0xffd8 {
		return [2]uint32{}, errors.New("invalid JPEG header")
	}
	for {
		var marker [2]byte
		if _, err := io.ReadFull(r, marker[:]); err != nil {
			return [2]uint32{}, err
		}
		if marker[0] != 0xff {
			return [2]uint32{}, errors.New("invalid JPEG marker")
		}
		for marker[1] == 0xff {
			b, err := r.ReadByte()
			if err != nil {
				return [2]uint32{}, err
			}
			marker[1] = b
		}
		m := marker[1]
		if m == 0xda || m == 0xd9 {
			return [2]uint32{}, errors.New("JPEG contains no frame header")
		}
		if m == 0x01 || (m >= 0xd0 && m <= 0xd7) {
			continue
		}
		length, err := short()
		if err != nil || length < 2 {
			return [2]uint32{}, errors.New("invalid JPEG segment length")
		}
		if (m >= 0xc0 && m <= 0xc3) || (m >= 0xc5 && m <= 0xc7) || (m >= 0xc9 && m <= 0xcb) || (m >= 0xcd && m <= 0xcf) {
			if length < 8 {
				return [2]uint32{}, errors.New("incomplete JPEG frame header")
			}
			if _, err := r.Discard(1); err != nil {
				return [2]uint32{}, err
			}
			height, err := short()
			if err != nil {
				return [2]uint32{}, err
			}
			width, err := short()
			if err != nil {
				return [2]uint32{}, err
			}
			return [2]uint32{uint32(width), uint32(height)}, nil
		}
		if _, err := r.Discard(int(length) - 2); err != nil {
			return [2]uint32{}, err
		}
	}
}
