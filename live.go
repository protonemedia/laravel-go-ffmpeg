package ffmpeg

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// LiveStatus is the state of a live HLS session, reported in each [LiveResult].
type LiveStatus string

// The states of a live HLS session.
const (
	// LiveRunning means the session is still publishing. Only the publish callback sees it.
	LiveRunning LiveStatus = "Running"
	// LiveCompleted means the source ended cleanly, and the playlist ends with EXT-X-ENDLIST.
	LiveCompleted LiveStatus = "Completed"
	// LiveCancelled means the stop handle or a cancellation callback ended the session. The
	// last playlist stays playable without an end marker.
	LiveCancelled LiveStatus = "Cancelled"
	// LiveTimedOut means the session timeout or the process deadline elapsed. The last
	// playlist stays playable without an end marker.
	LiveTimedOut LiveStatus = "TimedOut"
)

// LiveResult is a snapshot of a live session's published playlist window.
type LiveResult struct {
	// Playlist is the path of the published index.m3u8 in the destination directory.
	Playlist string
	// Segments holds the paths of the segments listed in the current playlist, oldest first.
	Segments []string
	// Status is the session state when the snapshot was taken.
	Status LiveStatus
	// Attempts is the number of FFmpeg runs so far, counting the first run and each reconnect.
	Attempts int
	// PublishedSegments is the total number of segments published since the session
	// started, including expired ones.
	PublishedSegments int
	// FirstSequence is the media sequence number of the oldest listed segment, or nil
	// before the first segment.
	FirstSequence *int
	// LastSequence is the media sequence number of the newest listed segment, or nil
	// before the first segment.
	LastSequence *int
}

// LiveHLS publishes one H.264/AAC MPEG-TS rendition and updates a sliding-window playlist
// while FFmpeg runs. [Media.LiveHLS] creates it.
type LiveHLS struct {
	media        *Media
	seconds      float64
	window       int
	retries      int
	delay        time.Duration
	reconnectEOF bool
	timeout      time.Duration
	stopped      atomic.Bool
	cancel       func() bool
	callback     func(*LiveResult) error
}

// LiveHLS starts a live HLS session that publishes segmentSeconds segments (0.1 to 3,600)
// and lists the most recent window segments (2 to 1,000) in its playlist.
func (m *Media) LiveHLS(segmentSeconds float64, window int) *LiveHLS {
	return &LiveHLS{media: m, seconds: segmentSeconds, window: window}
}

// Retry restarts FFmpeg up to max times (at most 10,000) after a process failure, waiting
// delay (at most an hour) before each restart. With reconnectOnEOF, a clean end of input
// also restarts. A restart continues the segment sequence and marks a discontinuity.
// Retries are off by default.
func (l *LiveHLS) Retry(max int, delay time.Duration, reconnectOnEOF bool) *LiveHLS {
	l.retries, l.delay, l.reconnectEOF = max, delay, reconnectOnEOF
	return l
}

// Timeout ends the session with [LiveTimedOut] once duration has elapsed. The duration must
// be positive. Without it, only the engine's deadline limits the session.
func (l *LiveHLS) Timeout(duration time.Duration) *LiveHLS {
	l.timeout = max(duration, -1)
	if duration == 0 {
		l.timeout = -1
	}
	return l
}

// OnPublish calls callback with a [LiveRunning] snapshot after each playlist update, once
// the playlist and its segments are readable. An error from the callback stops the session.
func (l *LiveHLS) OnPublish(callback func(*LiveResult) error) *LiveHLS {
	l.callback = callback
	return l
}

// CancelWhen polls check while the session runs, and ends it with [LiveCancelled] when it
// returns true.
func (l *LiveHLS) CancelWhen(check func() bool) *LiveHLS { l.cancel = check; return l }

// Stop asks the session to stop from another goroutine. It ends with [LiveCancelled] at its
// next check.
func (l *LiveHLS) Stop() { l.stopped.Store(true) }

func (l *LiveHLS) check(start time.Time) error {
	if l.stopped.Load() || (l.cancel != nil && l.cancel()) {
		return &Error{Kind: ErrCancelled}
	}
	if l.timeout > 0 && time.Since(start) >= l.timeout {
		return &Error{Kind: ErrTimeout, Limit: "live session"}
	}
	return l.media.Engine.check()
}

type liveEntry struct {
	number        int
	duration      float64
	name          string
	discontinuity bool
}

type liveSession struct {
	window          int
	dir             string
	pending         []liveEntry
	retained        []string
	attempts        int
	next            int
	discontinuities int
	target          int
}

// Run publishes index.m3u8 and its segments into destination, which must be empty, and
// blocks until the source ends, the session stops or it times out. Expired segments stay on
// disk for one more window for viewers reading the previous playlist. Source and storage
// failures return an error once applicable retries are exhausted.
func (l *LiveHLS) Run(destination string) (*LiveResult, error) {
	if err := validateSegment(l.seconds); err != nil {
		return nil, err
	}
	if l.window < 2 || l.window > 1000 || l.retries < 0 || l.retries > 10000 || l.delay < 0 || l.delay > time.Hour || l.timeout < 0 {
		return nil, Invalid("Invalid live HLS window, retry policy or timeout")
	}
	start := time.Now()
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return nil, ioError(err)
	}
	lock := filepath.Join(destination, ".live-hls.lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		return nil, ioError(err)
	}
	defer os.Remove(lock)
	entries, err := os.ReadDir(destination)
	if err != nil {
		return nil, ioError(err)
	}
	if len(entries) != 1 {
		return nil, Invalid("Live HLS requires an empty destination directory")
	}
	state := &liveSession{window: l.window, dir: destination, target: int(max(math.Ceil(l.seconds), 1))}
	err = l.session(state, start)
	status := LiveCompleted
	switch {
	case err == nil:
	case errors.Is(err, ErrTimeout):
		status = LiveTimedOut
	case errors.Is(err, ErrCancelled):
		status = LiveCancelled
	default:
		return nil, err
	}
	return state.snapshot(status), nil
}

func (l *LiveHLS) session(state *liveSession, start time.Time) error {
	if err := l.check(start); err != nil {
		return err
	}
	engine := l.media.Engine
	if err := engine.reportPhase(PhaseStaging); err != nil {
		return err
	}
	work, err := NewWorkspace(engine)
	if err != nil {
		return err
	}
	defer work.Close()
	for {
		state.attempts++
		startNumber := state.next
		stage := filepath.Join(work.Path(), fmt.Sprintf("attempt-%d", state.attempts))
		if err := os.Mkdir(stage, 0o700); err != nil {
			return ioError(err)
		}
		playlist := filepath.Join(stage, "local.m3u8")
		input, err := l.media.InputArgs()
		if err != nil {
			return err
		}
		var args []string
		if u, err := url.Parse(input[len(input)-1]); err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "rtsp") {
			args = append(args, "-re")
		}
		args = append(args, input...)
		args = append(args, "-map", "0:v:0?", "-map", "0:a:0?", "-sn", "-dn", "-c:v", "libx264", "-preset", "veryfast",
			"-tune", "zerolatency", "-c:a", "aac", "-af", "aresample=async=1")
		args = keyframes(args, "-force_key_frames", l.seconds)
		// The staged playlist keeps 30 seconds beyond the window, so a slow poll or publish
		// callback does not lose segments before they are published.
		staged := strconv.Itoa(l.window + int(math.Ceil(30/l.seconds)))
		args = append(args, "-flags:v", "+cgop", "-f", "hls", "-hls_time", formatFloat(l.seconds), "-hls_list_size", staged,
			"-hls_delete_threshold", staged, "-hls_flags", "delete_segments+temp_file", "-start_number", strconv.Itoa(startNumber),
			"-hls_segment_filename", filepath.Join(stage, "segment-%012d.ts"), playlist)
		tick := func() error {
			if err := l.check(start); err != nil {
				return err
			}
			if err := state.poll(work, playlist, startNumber, l.callback); err != nil {
				return err
			}
			return l.check(start)
		}
		var observerErr error
		_, result := engine.RunMonitored(args, func() error {
			if err := tick(); err != nil {
				observerErr = err
				return err
			}
			return nil
		})
		if observerErr != nil {
			return observerErr
		}
		// After a fast exit the final playlist may have been renamed since the last tick.
		if result == nil || errors.Is(result, ErrProcess) {
			if err := tick(); err != nil {
				return err
			}
		}
		switch {
		case result == nil && (!l.reconnectEOF || state.attempts > l.retries):
			if err := engine.reportPhase(PhaseValidation); err != nil {
				return err
			}
			if state.next == startNumber {
				return Invalid("Live source produced no segments")
			}
			if err := engine.reportPhase(PhasePublication); err != nil {
				return err
			}
			return state.publish(work, true)
		case result == nil:
		case errors.Is(result, ErrProcess) && state.attempts <= l.retries:
		default:
			return result
		}
		if err := os.RemoveAll(stage); err != nil {
			return ioError(err)
		}
		for waiting := time.Now(); time.Since(waiting) < l.delay; {
			if err := l.check(start); err != nil {
				return err
			}
			time.Sleep(min(l.delay-time.Since(waiting), 50*time.Millisecond))
		}
	}
}

func (s *liveSession) snapshot(status LiveStatus) *LiveResult {
	r := &LiveResult{Playlist: filepath.Join(s.dir, "index.m3u8"), Status: status, Attempts: s.attempts, PublishedSegments: s.next}
	for _, e := range s.pending {
		r.Segments = append(r.Segments, filepath.Join(s.dir, e.name))
	}
	if len(s.pending) > 0 {
		r.FirstSequence, r.LastSequence = new(s.pending[0].number), new(s.pending[len(s.pending)-1].number)
	}
	return r
}

func (s *liveSession) poll(work *Workspace, file string, start int, callback func(*LiveResult) error) error {
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return ioError(err)
	}
	text, err := readPlaylist(file)
	if err != nil {
		return err
	}
	lines := textLines(text)
	number := -1
	for _, line := range lines {
		if v, ok := strings.CutPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && digits(v) {
				number = n
			}
			break
		}
	}
	if number < 0 {
		return Invalid("Invalid live media sequence")
	}
	duration := math.NaN()
	var expired []string
	changed := false
	for _, line := range lines {
		if extinf, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			value, _, _ := strings.Cut(extinf, ",")
			if duration, err = strconv.ParseFloat(value, 64); err != nil {
				duration = math.NaN()
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		d := duration
		duration = math.NaN()
		if !finite(d) || d <= 0 {
			return Invalid("Invalid live segment duration")
		}
		if line != fmt.Sprintf("segment-%012d.ts", number) || number < start || number > s.next {
			return Invalid("Unexpected live segment or sequence gap")
		}
		if number == s.next {
			if err := work.Publish(filepath.Join(filepath.Dir(file), line), filepath.Join(s.dir, line)); err != nil {
				return err
			}
			s.pending = append(s.pending, liveEntry{number, d, line, number == start && start > 0})
			s.next++
			changed = true
			s.target = max(s.target, int(math.Round(d)))
			if len(s.pending) > s.window {
				old := s.pending[0]
				s.pending = s.pending[1:]
				if old.discontinuity {
					s.discontinuities++
				}
				s.retained = append(s.retained, old.name)
				if len(s.retained) > s.window {
					expired = append(expired, s.retained[0])
					s.retained = s.retained[1:]
				}
			}
		}
		number++
	}
	if !changed {
		return nil
	}
	if err := s.publish(work, false); err != nil {
		return err
	}
	for _, name := range expired {
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
			return ioError(err)
		}
	}
	if callback != nil {
		return callback(s.snapshot(LiveRunning))
	}
	return nil
}

func (s *liveSession) publish(work *Workspace, finished bool) error {
	if len(s.pending) == 0 {
		return Invalid("Cannot publish an empty live window")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n",
		s.target, s.pending[0].number, s.discontinuities)
	for _, e := range s.pending {
		if e.discontinuity {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", e.duration, e.name)
	}
	if finished {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	local := filepath.Join(work.Path(), "published.m3u8")
	if err := os.WriteFile(local, []byte(b.String()), 0o600); err != nil {
		return ioError(err)
	}
	return work.Publish(local, filepath.Join(s.dir, "index.m3u8"))
}
