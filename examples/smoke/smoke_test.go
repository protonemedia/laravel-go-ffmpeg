package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// app is the built smoke application, serving on base with one queue worker.
type app struct {
	root, binary, base string
	env                []string
}

// start builds the application into a fresh root, migrates and seeds it, and runs its
// server and queue worker until the test ends.
func start(t *testing.T) *app {
	t.Helper()
	root := t.TempDir()
	a := &app{root: root, binary: filepath.Join(root, "smoke")}
	run(t, "", nil, "go", "build", "-o", a.binary, ".")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	a.base = fmt.Sprintf("http://127.0.0.1:%d", port)

	key := make([]byte, 32)
	rand.Read(key)
	a.env = append(os.Environ(),
		"APP_KEY=base64:"+base64.StdEncoding.EncodeToString(key),
		"APP_ENV=local",
		"APP_URL="+a.base,
		"DATABASE_URL=sqlite:storage/database.sqlite",
		"CACHE_STORE=database",
		"QUEUE_CONNECTION=database",
		"LOG_CHANNEL=stderr",
		"OTEL_SDK_DISABLED=true",
	)
	for _, dir := range []string{"storage/logs", "storage/app/assets"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "storage/database.sqlite"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// An opaque orange 48x48 logo, so the scaled overlay's size shows in the pixels.
	run(t, root, nil, "ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=orange:s=48x48",
		"-frames:v", "1", "storage/app/assets/logo.png")
	run(t, root, a.env, a.binary, "migrate", "-q")
	run(t, root, a.env, a.binary, "db:seed", "-q")

	a.background(t, "worker", "queue:work", "--concurrency", "2")
	a.background(t, "server", "serve", "--port", fmt.Sprint(port))
	eventually(t, 30*time.Second, func() bool {
		response, err := http.Get(a.base + "/up")
		if err == nil {
			response.Body.Close()
		}
		return err == nil && response.StatusCode == http.StatusOK
	})
	return a
}

func (a *app) background(t *testing.T, name string, args ...string) {
	t.Helper()
	log, err := os.Create(filepath.Join(a.root, "storage/logs", name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(a.binary, args...)
	command.Dir, command.Env, command.Stdout, command.Stderr = a.root, a.env, log, log
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Kill()
		command.Wait()
		log.Close()
		if t.Failed() {
			output, _ := os.ReadFile(log.Name())
			t.Logf("%s log:\n%s", name, output)
		}
	})
}

func run(t *testing.T, dir string, env []string, name string, args ...string) []byte {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir, command.Env = dir, env
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, output)
	}
	return output
}

func eventually(t *testing.T, timeout time.Duration, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); !done(); time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// client is a browser-like session that sends Laravel's XSRF header.
type client struct {
	t    *testing.T
	app  *app
	http *http.Client
}

func (a *app) login(t *testing.T, user int) *client {
	jar, _ := cookiejar.New(nil)
	c := &client{t: t, app: a, http: &http.Client{Jar: jar}}
	if response := c.do("GET", fmt.Sprintf("/login/%d", user), nil, ""); response.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", response.StatusCode)
	}
	return c
}

func (c *client) do(method, path string, body io.Reader, contentType string, headers ...string) *http.Response {
	c.t.Helper()
	target := path
	if strings.HasPrefix(path, "/") {
		target = c.app.base + path
	}
	request, err := http.NewRequest(method, target, body)
	if err != nil {
		c.t.Fatal(err)
	}
	request.Header.Set("Accept", "application/json")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	base, _ := url.Parse(c.app.base)
	for _, cookie := range c.http.Jar.Cookies(base) {
		if cookie.Name == "XSRF-TOKEN" {
			token, _ := url.QueryUnescape(cookie.Value)
			request.Header.Set("X-XSRF-TOKEN", token)
		}
	}
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := c.http.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { response.Body.Close() })
	return response
}

func (c *client) post(path string) *http.Response { return c.do("POST", path, nil, "") }

func (c *client) body(response *http.Response) []byte {
	c.t.Helper()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return data
}

func (c *client) json(response *http.Response, into any) {
	c.t.Helper()
	data := c.body(response)
	if response.StatusCode >= 300 {
		c.t.Fatalf("%s: %d %s", response.Request.URL.Path, response.StatusCode, data)
	}
	if err := json.Unmarshal(data, into); err != nil {
		c.t.Fatalf("%v: %s", err, data)
	}
}

func (c *client) upload(file string) *http.Response {
	c.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("video", filepath.Base(file))
	data, err := os.ReadFile(file)
	if err != nil {
		c.t.Fatal(err)
	}
	part.Write(data)
	form.Close()
	return c.do("POST", "/lessons", &body, form.FormDataContentType())
}

type lessonPage struct {
	Lesson struct {
		Thumbnail *string `json:"thumbnail"`
	} `json:"lesson"`
	Playback *string `json:"playback"`
}

func (c *client) show(id int64) lessonPage {
	var page lessonPage
	c.json(c.do("GET", fmt.Sprintf("/lessons/%d", id), nil, ""), &page)
	return page
}

// playback waits until the lesson has a signed playback URL.
func (c *client) playback(id int64) string {
	c.t.Helper()
	var signed string
	eventually(c.t, 60*time.Second, func() bool {
		if page := c.show(id); page.Playback != nil {
			signed = *page.Playback
		}
		return signed != ""
	})
	return signed
}

// lines returns the URIs of a playlist, resolved against its URL.
func lines(playlist []byte, from string) []string {
	base, _ := url.Parse(from)
	var uris []string
	scanner := bufio.NewScanner(bytes.NewReader(playlist))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, _ := url.Parse(line)
		uris = append(uris, base.ResolveReference(ref).String())
	}
	return uris
}

func probe(t *testing.T, path, entries string) string {
	return strings.TrimSpace(string(run(t, "", nil, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", entries, "-of", "csv=p=0", path)))
}

func TestTheApplicationIntegratesThePackage(t *testing.T) {
	a := start(t)
	video := filepath.Join(t.TempDir(), "lesson.mp4")
	run(t, "", nil, "ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=blue:s=320x180:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=500", "-t", "3", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", video)
	owner := a.login(t, 1)
	media := func(path string) string { return filepath.Join(a.root, "storage/app/media", path) }

	var lesson struct {
		ID       int64   `json:"id"`
		Duration float64 `json:"duration"`
	}

	t.Run("ffmpeg:doctor checks the configured binaries", func(t *testing.T) {
		run(t, a.root, a.env, a.binary, "ffmpeg:doctor", "--encoder", "libx264", "--muxer", "hls")
		command := exec.Command(a.binary, "ffmpeg:doctor", "--encoder", "missing-encoder")
		command.Dir, command.Env = a.root, a.env
		if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "missing-encoder") {
			t.Fatalf("err = %v, output = %s", err, output)
		}
	})

	t.Run("an upload is probed before it is stored", func(t *testing.T) {
		owner.json(owner.upload(video), &lesson)
		if lesson.ID == 0 || lesson.Duration < 2.9 || lesson.Duration > 3.1 {
			t.Fatalf("lesson = %+v", lesson)
		}
		text := filepath.Join(t.TempDir(), "notes.mp4")
		os.WriteFile(text, []byte("not a video"), 0o644)
		if response := owner.upload(text); response.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d", response.StatusCode)
		}
	})
	if lesson.ID == 0 {
		t.FailNow()
	}

	t.Run("a disk export runs while the request waits", func(t *testing.T) {
		owner.json(owner.post(fmt.Sprintf("/lessons/%d/encode", lesson.ID)), &struct{}{})
		if got := probe(t, media(fmt.Sprintf("lessons/%d/encoded.mp4", lesson.ID)), "stream=codec_name,width"); got != "h264,320" {
			t.Fatalf("stream = %s", got)
		}
	})

	t.Run("a composition draws a scaled watermark", func(t *testing.T) {
		owner.json(owner.post(fmt.Sprintf("/lessons/%d/watermark", lesson.ID)), &struct{}{})
		pixel := func(x, y int) []byte {
			return run(t, "", nil, "ffmpeg", "-v", "error", "-i", media(fmt.Sprintf("lessons/%d/branded.mp4", lesson.ID)),
				"-frames:v", "1", "-vf", fmt.Sprintf("format=rgb24,crop=1:1:%d:%d", x, y), "-f", "rawvideo", "-")
		}
		// The 16-pixel logo covers x 296 to 311; the unscaled 48-pixel logo would reach x 264.
		if logo := pixel(304, 16); logo[0] < 200 || logo[2] > 80 {
			t.Fatalf("logo pixel = %v", logo)
		}
		if background := pixel(280, 16); background[2] < 150 {
			t.Fatalf("background pixel = %v", background)
		}
	})

	t.Run("a queued frame capture chains with an application job", func(t *testing.T) {
		if response := owner.post(fmt.Sprintf("/lessons/%d/thumbnail", lesson.ID)); response.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", response.StatusCode)
		}
		eventually(t, 60*time.Second, func() bool { return owner.show(lesson.ID).Lesson.Thumbnail != nil })
		if got := probe(t, media(fmt.Sprintf("lessons/%d/poster.jpg", lesson.ID)), "stream=width,height"); got != "320,180" {
			t.Fatalf("poster = %s", got)
		}
	})

	t.Run("a queued HLS plan plays through signed playback routes", func(t *testing.T) {
		if response := owner.post(fmt.Sprintf("/lessons/%d/hls", lesson.ID)); response.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", response.StatusCode)
		}
		signed := owner.playback(lesson.ID)
		master := owner.do("GET", signed, nil, "")
		variants := lines(owner.body(master), signed)
		if master.StatusCode != http.StatusOK || len(variants) != 2 {
			t.Fatalf("master: %d %v", master.StatusCode, variants)
		}
		segments := lines(owner.body(owner.do("GET", variants[0], nil, "")), variants[0])
		if len(segments) == 0 {
			t.Fatal("the variant playlist lists no segments")
		}
		ranged := owner.do("GET", segments[0], nil, "", "Range", "bytes=0-187")
		packet := owner.body(ranged)
		if ranged.StatusCode != http.StatusPartialContent || len(packet) != 188 || packet[0] != 0x47 {
			t.Fatalf("range: %d, %d bytes", ranged.StatusCode, len(packet))
		}

		tampered, _ := url.Parse(signed)
		query := tampered.Query()
		query.Set("expires", query.Get("expires")+"0")
		tampered.RawQuery = query.Encode()
		if status := owner.do("GET", tampered.String(), nil, "").StatusCode; status != http.StatusForbidden {
			t.Fatalf("tampered link: %d", status)
		}
		if status := a.login(t, 2).do("GET", signed, nil, "").StatusCode; status != http.StatusForbidden {
			t.Fatalf("another user: %d", status)
		}
		guest, err := http.Get(signed)
		if err != nil {
			t.Fatal(err)
		}
		guest.Body.Close()
		if guest.StatusCode != http.StatusUnauthorized && guest.StatusCode != http.StatusForbidden {
			t.Fatalf("guest: %d", guest.StatusCode)
		}
	})

	t.Run("encrypted parallel HLS serves keys from their own disk", func(t *testing.T) {
		var other struct {
			ID int64 `json:"id"`
		}
		owner.json(owner.upload(video), &other)
		if response := owner.post(fmt.Sprintf("/lessons/%d/parallel-hls", other.ID)); response.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", response.StatusCode)
		}
		signed := owner.playback(other.ID)
		variants := lines(owner.body(owner.do("GET", signed, nil, "")), signed)
		if len(variants) != 2 {
			t.Fatalf("variants = %v", variants)
		}
		playlist := owner.body(owner.do("GET", variants[1], nil, ""))
		keys := regexp.MustCompile(`#EXT-X-KEY:METHOD=AES-128,URI="([^"]+)"`).FindAllSubmatch(playlist, -1)
		if len(keys) < 2 {
			t.Fatalf("playlist has %d keys:\n%s", len(keys), playlist)
		}
		base, _ := url.Parse(variants[1])
		ref, _ := url.Parse(string(keys[0][1]))
		key := owner.do("GET", base.ResolveReference(ref).String(), nil, "")
		if data := owner.body(key); key.StatusCode != http.StatusOK || len(data) != 16 {
			t.Fatalf("key: %d, %d bytes", key.StatusCode, len(data))
		}
		if files := run(t, "", nil, "find", filepath.Join(a.root, "storage/app/keys"), "-name", "*.key"); !bytes.Contains(files, []byte(".key")) {
			t.Fatal("no keys on the keys disk")
		}
	})
}
