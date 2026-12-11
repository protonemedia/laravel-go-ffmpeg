package ffmpeg

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config holds the binary paths, process limits and safety settings of an [Engine].
// [DefaultConfig] reads several of them from environment variables.
type Config struct {
	// FFmpeg is the path or command name of the FFmpeg binary. Defaults to FFMPEG_BINARIES,
	// or ffmpeg looked up on the PATH.
	FFmpeg string
	// FFprobe is the path or command name of the FFprobe binary. Defaults to FFPROBE_BINARIES,
	// or ffprobe looked up on the PATH.
	FFprobe string
	// Threads is passed to FFmpeg's -threads option for each run and output, unless the
	// output options set -threads. Zero lets FFmpeg choose. Defaults to 12.
	Threads int
	// VerifyVersion checks before running a binary that FFmpeg and FFprobe report the same
	// release, 9.0 or later. Defaults to true; FFMPEG_VERIFY_VERSION=false turns it off.
	VerifyVersion bool
	// RestrictOptions limits caller-supplied input, output and global options to the
	// package's allowlists. Defaults to true. Package-controlled flags such as -i and -map
	// stay reserved either way.
	RestrictOptions bool
	// RedactCredentials replaces HTTP(S) and RTSP URLs with [url] and removes URL
	// credentials and sensitive query values from diagnostics and process summaries.
	// Defaults to true; FFMPEG_REDACT_CREDENTIALS set to 0, false or off turns it off.
	RedactCredentials bool
	// Timeout is the maximum run time of each FFmpeg or FFprobe process; zero disables it.
	// Defaults to one hour. HTTP downloads use it as well, capped at 60 seconds.
	Timeout time.Duration
	// IdleTimeout stops a process that writes nothing to stdout or stderr for this long;
	// zero disables it. When set, FFmpeg also writes -progress records.
	IdleTimeout time.Duration
	// TemporaryFilesRoot is the directory in which private workspaces are created. Defaults
	// to FFMPEG_TEMPORARY_FILES_ROOT, or the system temporary directory.
	TemporaryFilesRoot string
	// MaxOutputBytes is the maximum number of bytes captured from one process's standard
	// output; more fails with ErrOutputLimit. Defaults to 16 MiB.
	MaxOutputBytes int
}

// DefaultConfig returns the default settings, reading FFMPEG_BINARIES, FFPROBE_BINARIES,
// FFMPEG_VERIFY_VERSION, FFMPEG_REDACT_CREDENTIALS and FFMPEG_TEMPORARY_FILES_ROOT from the
// process environment.
func DefaultConfig() Config {
	return configFrom(os.LookupEnv)
}

func configFrom(lookup func(string) (string, bool)) Config {
	text := func(name, fallback string) string {
		if v, ok := lookup(name); ok && v != "" {
			return v
		}
		return fallback
	}
	flag := func(name string) bool {
		v, ok := lookup(name)
		if !ok {
			return true
		}
		switch strings.ToLower(v) {
		case "0", "false", "off":
			return false
		}
		return true
	}
	return Config{
		FFmpeg:             text("FFMPEG_BINARIES", "ffmpeg"),
		FFprobe:            text("FFPROBE_BINARIES", "ffprobe"),
		Threads:            12,
		VerifyVersion:      flag("FFMPEG_VERIFY_VERSION"),
		RestrictOptions:    true,
		RedactCredentials:  flag("FFMPEG_REDACT_CREDENTIALS"),
		Timeout:            time.Hour,
		TemporaryFilesRoot: text("FFMPEG_TEMPORARY_FILES_ROOT", os.TempDir()),
		MaxOutputBytes:     16 << 20,
	}
}

// ProgressPhase is the current stage of an operation. Two-pass encoding reports two
// encoding passes.
type ProgressPhase string

// The phases of an operation, in the order they run.
const (
	// PhaseStaging prepares the private workspace and staged inputs.
	PhaseStaging ProgressPhase = "staging"
	// PhaseProbing reads the inputs' streams with FFprobe before encoding.
	PhaseProbing ProgressPhase = "probing"
	// PhaseAnalysis runs an FFmpeg measurement pass, such as loudness or volume analysis.
	PhaseAnalysis ProgressPhase = "analysis"
	// PhaseEncoding runs an FFmpeg encoding pass.
	PhaseEncoding ProgressPhase = "encoding"
	// PhaseValidation checks the encoded files before publication.
	PhaseValidation ProgressPhase = "validation"
	// PhasePublication copies the validated files to their destinations.
	PhasePublication ProgressPhase = "publication"
)

// Progress is one update for a progress observer. A phase change arrives as a record with
// only the phase and pass set. FFmpeg records arrive at most every 100 ms, apart from the
// end-of-pass record.
type Progress struct {
	// Phase is the stage this update belongs to.
	Phase ProgressPhase `json:"phase"`
	// Frame is the number of frames FFmpeg has output in this pass, when reported.
	Frame *uint64 `json:"frame"`
	// Time is the furthest observed output timestamp in the current pass.
	Time time.Duration `json:"time"`
	// ElapsedSeconds is the elapsed media time of this record, when known.
	ElapsedSeconds *float64 `json:"elapsed_seconds"`
	// Percentage is the completion of the current pass from 0 to 100, known only when the
	// input duration could be estimated.
	Percentage *float64 `json:"percentage"`
	// RemainingSeconds estimates the seconds left in the current pass.
	RemainingSeconds *float64 `json:"remaining_seconds"`
	// FPS is the number of frames per second the encoder processes, as FFmpeg reports it.
	FPS *float64 `json:"fps"`
	// Speed is the processing speed as a multiple of real time.
	Speed *float64 `json:"speed"`
	// Finished is true for FFmpeg's end-of-pass record. Validation and publication may still follow.
	Finished bool `json:"finished"`
	// Pass is the number of the current pass, starting at 1.
	Pass int `json:"pass"`
	// TotalPasses is the number of passes in this run: 2 for two-pass encoding, otherwise 1.
	TotalPasses int `json:"total_passes"`
}

// IsEncoding reports whether this update belongs to PhaseEncoding.
func (p Progress) IsEncoding() bool { return p.Phase == PhaseEncoding }

type progressPass struct {
	phase       ProgressPhase
	duration    float64
	pass, total int
}

func singlePass(phase ProgressPhase) progressPass {
	return progressPass{phase: phase, pass: 1, total: 1}
}

func (p progressPass) marker() Progress {
	return Progress{Phase: p.phase, Pass: p.pass, TotalPasses: p.total}
}

// ProcessSummary is the diagnostic record of one completed child process, including
// unsuccessful exits.
type ProcessSummary struct {
	// Command is the binary's file name followed by its arguments, with URLs redacted when
	// Config.RedactCredentials is on.
	Command []string
	// Elapsed is the wall-clock time from launch to exit.
	Elapsed time.Duration
	// ExitCode is the exit status, or nil when a signal terminated the process.
	ExitCode *int
	// Diagnostics holds the last 64 KiB of standard error, redacted like ErrProcess diagnostics.
	Diagnostics string
}

// ProcessOutput is the captured output of a successful FFmpeg or FFprobe run.
type ProcessOutput struct {
	// Elapsed is the wall-clock time from launch to exit.
	Elapsed time.Duration
	// Stdout holds everything the process wrote to standard output, at most Config.MaxOutputBytes.
	Stdout []byte
	// Stderr holds the last 64 KiB of standard error, redacted when Config.RedactCredentials
	// is on. FFmpeg writes its measurements here.
	Stderr string
}

type versionCache struct {
	mu     sync.Mutex
	bins   [2]string
	output [2]string
	ok     bool
}

// Engine runs the FFmpeg and FFprobe binaries and opens media for processing. Methods such
// as [Engine.OnProgress] return a configured copy; copies share the cached version check.
type Engine struct {
	// Config holds the binary paths and limits of every process this engine starts.
	Config   Config
	versions *versionCache
	progress func(Progress)
	listener func(ProcessSummary)
	cancel   func() bool
	deadline time.Time
}

// NewEngine returns an engine with [DefaultConfig].
func NewEngine() *Engine {
	return NewEngineWith(DefaultConfig())
}

// NewEngineWith returns an engine with this configuration and no progress observer, process
// listener, cancellation check or deadline.
func NewEngineWith(config Config) *Engine {
	return &Engine{Config: config, versions: &versionCache{}}
}

func (e *Engine) clone() *Engine {
	c := *e
	return &c
}

// OnProgress returns a copy that calls observer with the phase changes and FFmpeg progress
// of every operation, replacing an earlier observer. With an observer, FFmpeg runs with
// -progress pipe:2 and exports probe local inputs to estimate a percentage.
func (e *Engine) OnProgress(observer func(Progress)) *Engine {
	c := e.clone()
	c.progress = observer
	return c
}

// OnProcess returns a copy that receives a process summary after each exit. An operation
// may involve several probes and encodes.
func (e *Engine) OnProcess(listener func(ProcessSummary)) *Engine {
	c := e.clone()
	c.listener = listener
	return c
}

// Record runs operation with a copy of the engine that collects the summary of every
// process it starts, without sharing them with concurrent operations.
func (e *Engine) Record(operation func(*Engine) error) ([]ProcessSummary, error) {
	var mu sync.Mutex
	var log []ProcessSummary
	earlier := e.listener
	err := operation(e.OnProcess(func(summary ProcessSummary) {
		if earlier != nil {
			earlier(summary)
		}
		mu.Lock()
		log = append(log, summary)
		mu.Unlock()
	}))
	mu.Lock()
	defer mu.Unlock()
	return log, err
}

// CancelWhen returns a copy with another cancellation check, polled between steps and while
// a process runs. Once it returns true, the running process is killed and the operation
// fails with ErrCancelled. Earlier checks stay active.
func (e *Engine) CancelWhen(check func() bool) *Engine {
	c := e.clone()
	earlier := e.cancel
	c.cancel = func() bool { return (earlier != nil && earlier()) || check() }
	return c
}

// WithDeadline returns a copy with one shared wall-clock deadline for every subprocess of
// an operation. An earlier deadline wins.
func (e *Engine) WithDeadline(deadline time.Time) *Engine {
	c := e.clone()
	if c.deadline.IsZero() || deadline.Before(c.deadline) {
		c.deadline = deadline
	}
	return c
}

func (e *Engine) check() error {
	if e.cancel != nil && e.cancel() {
		return &Error{Kind: ErrCancelled}
	}
	if !e.deadline.IsZero() && !time.Now().Before(e.deadline) {
		return &Error{Kind: ErrTimeout, Limit: "operation"}
	}
	return nil
}

func (e *Engine) ioTimeout(maximum time.Duration) (time.Duration, error) {
	if err := e.check(); err != nil {
		return 0, err
	}
	timeout := maximum
	if e.Config.Timeout > 0 {
		timeout = min(e.Config.Timeout, maximum)
	}
	if !e.deadline.IsZero() {
		timeout = min(timeout, max(time.Until(e.deadline), 0))
	}
	return timeout, nil
}

func (e *Engine) reportPhase(phase ProgressPhase) error {
	return e.notifyPass(singlePass(phase))
}

func (e *Engine) notifyPass(pass progressPass) error {
	if err := e.check(); err != nil {
		return err
	}
	if e.progress != nil {
		e.progress(pass.marker())
		return e.check()
	}
	return nil
}

// Versions returns the -version output of FFmpeg and FFprobe, in that order. The output is
// cached per pair of binary paths. With Config.VerifyVersion, it fails with ErrVersion
// unless both report the same release, 9.0 or later.
func (e *Engine) Versions() (ffmpeg, ffprobe string, err error) {
	bins := [2]string{e.Config.FFmpeg, e.Config.FFprobe}
	cache := e.versions
	if cache == nil {
		cache = &versionCache{}
	}
	cache.mu.Lock()
	output, cached := cache.output, cache.ok && cache.bins == bins
	cache.mu.Unlock()
	if !cached {
		for i, bin := range bins {
			out, err := e.execute(bin, []string{"-version"}, nil, nil)
			if err != nil {
				return "", "", err
			}
			output[i] = string(bytes.ToValidUTF8(out.Stdout, []byte("\uFFFD")))
		}
		cache.mu.Lock()
		cache.bins, cache.output, cache.ok = bins, output, true
		cache.mu.Unlock()
	}
	if e.Config.VerifyVersion {
		a, err := release(output[0], "ffmpeg")
		if err != nil {
			return "", "", err
		}
		b, err := release(output[1], "ffprobe")
		if err != nil {
			return "", "", err
		}
		if a != b {
			return "", "", &Error{Kind: ErrVersion, Message: "FFmpeg " + a + " and FFprobe " + b + " must match"}
		}
	}
	return output[0], output[1], nil
}

func (e *Engine) verify() error {
	if err := e.check(); err != nil {
		return err
	}
	if e.Config.VerifyVersion {
		_, _, err := e.Versions()
		return err
	}
	return nil
}

// FFmpegInfo runs FFmpeg with exactly these arguments for an informational query, such as
// -encoders. Unlike [Engine.Run], it adds no default flags, threads or progress.
func (e *Engine) FFmpegInfo(args ...string) (*ProcessOutput, error) {
	if err := e.verify(); err != nil {
		return nil, err
	}
	return e.execute(e.Config.FFmpeg, args, nil, nil)
}

// RunProbe runs FFprobe with exactly these arguments and returns its raw output.
func (e *Engine) RunProbe(args ...string) (*ProcessOutput, error) {
	if err := e.verify(); err != nil {
		return nil, err
	}
	return e.execute(e.Config.FFprobe, args, nil, nil)
}

// Run executes trusted, application-supplied FFmpeg arguments. For validated options, use
// a media builder.
func (e *Engine) Run(args ...string) (*ProcessOutput, error) {
	return e.RunMonitored(args, nil)
}

// RunMonitored runs FFmpeg like [Engine.Run] and calls tick about every 100 ms while it
// runs. An error from tick stops the process and is returned.
func (e *Engine) RunMonitored(args []string, tick func() error) (*ProcessOutput, error) {
	return e.runInPass(args, singlePass(PhaseEncoding), tick)
}

func (e *Engine) runPass(args []string, phase ProgressPhase, duration float64, pass, total int) (*ProcessOutput, error) {
	if !(duration > 0) || duration > 1e300 {
		duration = 0
	}
	return e.runInPass(args, progressPass{phase: phase, duration: duration, pass: pass, total: total}, nil)
}

func (e *Engine) runInPass(args []string, pass progressPass, tick func() error) (*ProcessOutput, error) {
	if err := e.notifyPass(pass); err != nil {
		return nil, err
	}
	if err := e.verify(); err != nil {
		return nil, err
	}
	argv := []string{"-hide_banner", "-nostdin", "-nostats", "-xerror", "-y"}
	if e.progress != nil || e.Config.IdleTimeout > 0 {
		argv = append(argv, "-progress", "pipe:2")
	}
	if e.Config.Threads > 0 {
		argv = append(argv, "-threads", strconv.Itoa(e.Config.Threads))
	}
	argv = append(argv, args...)
	// FFmpeg reads large graphs from a file, which avoids platform argv limits.
	var graphs *Workspace
	defer func() {
		if graphs != nil {
			graphs.Close()
		}
	}()
	for i := 0; i+1 < len(argv); i++ {
		flag := argv[i]
		if (flag == "-filter_complex" || flag == "-vf" || flag == "-af" || flag == "-filter" ||
			strings.HasPrefix(flag, "-filter:")) && len(argv[i+1]) > 16384 {
			if graphs == nil {
				w, err := NewWorkspace(e)
				if err != nil {
					return nil, err
				}
				graphs = w
			}
			path := filepath.Join(graphs.Path(), "filter-"+strconv.Itoa(i)+".txt")
			if err := os.WriteFile(path, []byte(argv[i+1]), 0o600); err != nil {
				return nil, ioError(err)
			}
			argv[i] = "-/" + flag[1:]
			argv[i+1] = path
		}
	}
	var observed *progressPass
	if e.progress != nil {
		observed = &pass
	}
	return e.execute(e.Config.FFmpeg, argv, observed, tick)
}

var urlPattern = regexp.MustCompile(`(?i)\b(?:https?|rtsps?)://[^\s'"><]+`)

// Redact replaces every HTTP(S) and RTSP(S) URL in text with [url] when
// Config.RedactCredentials is on. Otherwise it returns the text unchanged.
func (e *Engine) Redact(text string) string {
	if !e.Config.RedactCredentials {
		return text
	}
	return urlPattern.ReplaceAllString(text, "[url]")
}

// RedactArgs applies [Engine.Redact] to each argument.
func (e *Engine) RedactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = e.Redact(arg)
	}
	return out
}

type chunk struct {
	stdout bool
	data   []byte
	err    error
}

const keepDiagnostics = 65536

func (e *Engine) execute(binary string, args []string, pass *progressPass, tick func() error) (*ProcessOutput, error) {
	if err := e.check(); err != nil {
		return nil, err
	}
	cmd := exec.Command(binary, args...)
	cmd.Stdin = nil
	isolate(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, ioError(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, ioError(err)
	}
	if err := cmd.Start(); err != nil {
		return nil, &Error{Kind: ErrIO, Err: errors.New("Could not launch the configured media binary: " + err.Error())}
	}
	running := true
	defer func() {
		if running {
			kill(cmd)
		}
	}()
	chunks := make(chan chunk, 16)
	var readers sync.WaitGroup
	for _, pipe := range []struct {
		r      io.Reader
		stdout bool
	}{{stdout, true}, {stderr, false}} {
		readers.Go(func() {
			buf := make([]byte, 8192)
			for {
				n, err := pipe.r.Read(buf)
				if n > 0 {
					chunks <- chunk{stdout: pipe.stdout, data: bytes.Clone(buf[:n])}
				}
				if err == io.EOF {
					return
				}
				if err != nil {
					chunks <- chunk{stdout: pipe.stdout, err: err}
					return
				}
			}
		})
	}
	exited := make(chan error, 1)
	go func() {
		readers.Wait()
		close(chunks)
		exited <- cmd.Wait()
	}()

	start := time.Now()
	lastOutput, lastTick := start, time.Time{}
	var out []byte
	var diagnostics []byte
	var parser *progressParser
	if pass != nil {
		parser = newProgressParser(*pass)
	}
	eof := false
	var waitErr error
	done := false
	for {
		if err := e.check(); err != nil {
			return nil, err
		}
		if e.Config.Timeout > 0 && time.Since(start) >= e.Config.Timeout {
			return nil, &Error{Kind: ErrTimeout, Limit: "process"}
		}
		if e.Config.IdleTimeout > 0 && time.Since(lastOutput) >= e.Config.IdleTimeout {
			return nil, &Error{Kind: ErrTimeout, Limit: "idle"}
		}
		if tick != nil && (lastTick.IsZero() || time.Since(lastTick) >= 100*time.Millisecond) {
			if err := tick(); err != nil {
				return nil, err
			}
			lastTick = time.Now()
		}
		if !eof {
			select {
			case c, ok := <-chunks:
				if !ok {
					eof = true
					break
				}
				if c.err != nil {
					return nil, ioError(c.err)
				}
				lastOutput = time.Now()
				if c.stdout {
					if len(c.data) > max(e.Config.MaxOutputBytes-len(out), 0) {
						return nil, &Error{Kind: ErrOutputLimit, Bytes: e.Config.MaxOutputBytes}
					}
					out = append(out, c.data...)
				} else {
					diagnostics = append(diagnostics, c.data...)
					if extra := len(diagnostics) - keepDiagnostics; extra > 0 {
						diagnostics = diagnostics[extra:]
					}
					if parser != nil {
						if err := parser.push(c.data); err != nil {
							return nil, err
						}
					}
				}
			case <-time.After(20 * time.Millisecond):
			}
		} else if !done {
			select {
			case waitErr = <-exited:
				done = true
			case <-time.After(10 * time.Millisecond):
			}
		}
		if parser != nil && e.progress != nil {
			if eof {
				if err := parser.finish(); err != nil {
					return nil, err
				}
			}
			parser.notify(e.progress, eof)
			if err := e.check(); err != nil {
				return nil, err
			}
		}
		if !(done && eof) {
			continue
		}
		running = false
		text := e.Redact(string(bytes.ToValidUTF8(diagnostics, []byte("\uFFFD"))))
		if e.Config.RedactCredentials {
			text = redactURLParts(text, args)
		}
		elapsed := time.Since(start)
		tool := filepath.Base(binary)
		var code *int
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() >= 0 {
			code = new(cmd.ProcessState.ExitCode())
		}
		if e.listener != nil {
			e.listener(ProcessSummary{
				Command:     append([]string{tool}, e.RedactArgs(args)...),
				Elapsed:     elapsed,
				ExitCode:    code,
				Diagnostics: text,
			})
		}
		if signal, ok := signalOf(cmd.ProcessState); ok {
			return nil, &Error{Kind: ErrInterrupted, Tool: tool, Signal: signal}
		}
		if waitErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				return nil, ioError(waitErr)
			}
			return nil, &Error{Kind: ErrProcess, Tool: tool, Code: code, Diagnostics: text}
		}
		return &ProcessOutput{Stdout: out, Stderr: text, Elapsed: elapsed}, nil
	}
}

// Some protocols log a query value or username separately from the URL.
func redactURLParts(text string, args []string) string {
	for _, arg := range args {
		u, err := url.Parse(arg)
		if err != nil {
			continue
		}
		switch u.Scheme {
		case "http", "https", "rtsp", "rtsps":
		default:
			continue
		}
		if u.User != nil {
			if name := u.User.Username(); name != "" {
				text = strings.ReplaceAll(text, name, "[redacted]")
			}
			if password, ok := u.User.Password(); ok && password != "" {
				text = strings.ReplaceAll(text, password, "[redacted]")
			}
		}
		for _, pair := range strings.Split(u.RawQuery, "&") {
			key, value, _ := strings.Cut(pair, "=")
			key, _ = url.QueryUnescape(key)
			value, _ = url.QueryUnescape(value)
			if value == "" {
				continue
			}
			lower := strings.ToLower(key)
			sensitive := len(value) >= 16
			for _, k := range []string{"token", "key", "pass", "auth", "sig", "credential"} {
				sensitive = sensitive || strings.Contains(lower, k)
			}
			if sensitive {
				text = strings.ReplaceAll(text, value, "[redacted]")
			}
		}
	}
	return text
}

// changesDuration reports whether a filter alters time, which makes a duration estimate
// from the container unreliable.
func changesDuration(filter string) bool {
	for part := range strings.SplitSeq(filter, ",") {
		name := strings.TrimSpace(part)
		if i := strings.IndexAny(name, "=@"); i >= 0 {
			name = name[:i]
		}
		switch name {
		case "adelay", "atempo", "setpts", "asetpts", "trim", "atrim", "tpad", "apad", "loop", "aloop", "concat":
			return true
		}
	}
	return false
}

var versionPattern = regexp.MustCompile(`^(ffmpeg|ffprobe) version n?([0-9]+\.[0-9]+(?:\.[0-9]+)?)(?:\s|-|$)`)

func release(output, tool string) (string, error) {
	if m := versionPattern.FindStringSubmatch(output); m != nil && m[1] == tool {
		major, _, _ := strings.Cut(m[2], ".")
		if n, err := strconv.ParseUint(major, 10, 32); err == nil && n >= 9 {
			return m[2], nil
		}
	}
	return "", &Error{Kind: ErrVersion, Message: tool + " must report release 9.0 or later"}
}

type progressParser struct {
	pass         progressPass
	line         []byte
	skip         bool
	block        map[string]string
	furthest     time.Duration
	pending      *Progress
	lastDelivery time.Time
}

func newProgressParser(pass progressPass) *progressParser {
	return &progressParser{pass: pass, block: map[string]string{}}
}

var progressKeys = [][]byte{[]byte("frame="), []byte("fps="), []byte("out_time_us="), []byte("speed="), []byte("progress=")}

func (p *progressParser) push(data []byte) error {
	for _, b := range data {
		if b == '\n' {
			if !p.skip {
				if err := p.record(); err != nil {
					return err
				}
			}
			p.line = p.line[:0]
			p.skip = false
			continue
		}
		if p.skip {
			continue
		}
		if len(p.line) >= 8192 {
			// stderr also holds FFmpeg's ordinary diagnostics, which may contain a long filter string.
			for _, key := range progressKeys {
				if bytes.HasPrefix(p.line, key) {
					return &Error{Kind: ErrProgress, Phase: p.pass.phase, Message: "record exceeds 8192 bytes"}
				}
			}
			p.skip = true
			continue
		}
		p.line = append(p.line, b)
	}
	return nil
}

func (p *progressParser) record() error {
	line := strings.TrimRight(string(bytes.ToValidUTF8(p.line, []byte("\uFFFD"))), " \t\r\n")
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return nil
	}
	switch key {
	case "frame", "fps", "out_time_us", "speed":
		p.block[key] = strings.TrimSpace(value)
	case "progress":
		var finished bool
		switch value {
		case "end":
			finished = true
		case "continue":
		default:
			return &Error{Kind: ErrProgress, Phase: p.pass.phase, Message: "unknown record terminator"}
		}
		number := func(text string) (float64, bool) {
			n, err := strconv.ParseFloat(text, 64)
			return n, err == nil && n-n == 0
		}
		report := p.pass.marker()
		report.Finished = finished
		if v, ok := p.block["frame"]; ok {
			if n, err := strconv.ParseUint(v, 10, 64); err == nil {
				report.Frame = &n
			}
		}
		if v, ok := p.block["fps"]; ok {
			if n, ok := number(v); ok && n >= 0 {
				report.FPS = &n
			}
		}
		if v, ok := p.block["out_time_us"]; ok {
			if us, err := strconv.ParseInt(v, 10, 64); err == nil {
				p.furthest = max(p.furthest, time.Duration(max(us, 0))*time.Microsecond)
				report.ElapsedSeconds = new(p.furthest.Seconds())
			}
		}
		if v, ok := p.block["speed"]; ok {
			if n, ok := number(strings.TrimSuffix(v, "x")); ok && n > 0 {
				report.Speed = &n
			}
		}
		report.Time = p.furthest
		if report.ElapsedSeconds != nil && p.pass.duration > 0 {
			elapsed, duration := *report.ElapsedSeconds, p.pass.duration
			report.Percentage = new(min(max(elapsed/duration*100, 0), 100))
			if report.Speed != nil {
				if remaining := max(duration-elapsed, 0) / *report.Speed; remaining-remaining == 0 {
					report.RemainingSeconds = &remaining
				}
			}
		}
		p.pending = &report
		clear(p.block)
	}
	return nil
}

func (p *progressParser) finish() error {
	if !p.skip && len(p.line) > 0 {
		if err := p.record(); err != nil {
			return err
		}
	}
	p.line = p.line[:0]
	return nil
}

func (p *progressParser) notify(observer func(Progress), final bool) {
	if p.pending == nil {
		return
	}
	if final || p.pending.Finished || p.lastDelivery.IsZero() || time.Since(p.lastDelivery) >= 100*time.Millisecond {
		observer(*p.pending)
		p.pending = nil
		p.lastDelivery = time.Now()
	}
}
