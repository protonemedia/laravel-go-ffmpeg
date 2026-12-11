package ffmpeg

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

type resourceKind int

const (
	resourceFile resourceKind = iota
	resourceText
	resourceSubtitle
)

type resource struct {
	kind resourceKind
	path string
	text string
}

func (r resource) extension() string {
	if r.kind == resourceText {
		return "txt"
	}
	ext := strings.TrimPrefix(filepath.Ext(r.path), ".")
	if ext == "" || len(ext) > 32 || !matches(`^[A-Za-z0-9]+$`, ext) {
		return "bin"
	}
	return ext
}

// Resource declares a local font or LUT file that a filter references as {{name}}, the
// whole value of drawtext's fontfile or lut3d's file option. The file is copied into the
// private workspace before encoding. Names must be distinct identifiers, and every
// declared resource must be used.
func (o *Output) Resource(name, path string) *Output {
	return o.declare(name, resource{kind: resourceFile, path: path})
}

// SubtitleResource declares a standalone subtitle file for the subtitles filter's filename
// option, referenced as {{name}}. FFprobe must find only subtitle streams in it.
func (o *Output) SubtitleResource(name, path string) *Output {
	return o.declare(name, resource{kind: resourceSubtitle, path: path})
}

// TextResource declares literal text for the drawtext filter's textfile option, referenced
// as {{name}}. The filter must also set expansion=none, and the text can't contain NUL.
func (o *Output) TextResource(name, text string) *Output {
	return o.declare(name, resource{kind: resourceText, text: text})
}

func (o *Output) declare(name string, r resource) *Output {
	c := o.composition()
	if _, taken := c.resources[name]; taken || !matches(`^[A-Za-z][A-Za-z0-9_]*$`, name) {
		o.settings.fail("Resource names must be distinct identifiers")
	}
	c.resources[name] = r
	return o
}

// DrawText draws text literally with the font file at font, at font size size, x, y pixels
// from the top-left corner, in color, such as white or #RRGGBB. The font and text are
// staged privately. It needs an FFmpeg build with the drawtext filter.
func (o *Output) DrawText(text, font string, size, x, y int, color string) *Output {
	return o.change(func(s *settings) {
		if size <= 0 || !validColor(color) {
			s.fail("Invalid text size or color")
			return
		}
		f := localResource(s, resource{kind: resourceFile, path: font})
		t := localResource(s, resource{kind: resourceText, text: text})
		s.requireVideo = true
		s.video.filters = append(s.video.filters, fmt.Sprintf(
			"drawtext=fontfile=%s:textfile=%s:expansion=none:reload=0:fontsize=%d:x=%d:y=%d:fontcolor=%s", f, t, size, x, y, color))
	})
}

// BurnSubtitles renders the standalone subtitle file at path, such as an SRT file, into the
// video. The file is staged privately. It needs an FFmpeg build with the subtitles filter.
func (o *Output) BurnSubtitles(path string) *Output {
	return o.change(func(s *settings) {
		r := localResource(s, resource{kind: resourceSubtitle, path: path})
		s.requireVideo = true
		s.video.filters = append(s.video.filters, "subtitles=filename="+r)
	})
}

// LUT3D applies the 3D color lookup table at path, such as a .cube file, with the lut3d
// filter. The file is staged privately.
func (o *Output) LUT3D(path string) *Output {
	return o.change(func(s *settings) {
		r := localResource(s, resource{kind: resourceFile, path: path})
		s.requireVideo = true
		s.video.filters = append(s.video.filters, "lut3d=file="+r)
	})
}

func localResource(s *settings, r resource) string {
	n := len(s.resources)
	s.resources = append(s.resources, r)
	return fmt.Sprintf("{{_local%d}}", n)
}

type stagedResource struct {
	resource resource
	path     string
}

type resources struct {
	items map[string]stagedResource
	used  map[string]bool
}

func newResources(named map[string]resource, outputs []destination, root string) *resources {
	r := &resources{items: map[string]stagedResource{}, used: map[string]bool{}}
	register := func(id string, res resource) {
		path := filepath.Join(root, fmt.Sprintf("resource-%d.%s", len(r.items), res.extension()))
		if root == "" {
			path = fmt.Sprintf("resource-%d.%s", len(r.items), res.extension())
		}
		r.items[id] = stagedResource{res, path}
	}
	names := make([]string, 0, len(named))
	for name := range named {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		register(name, named[name])
	}
	for i, out := range outputs {
		for j, res := range out.settings.resources {
			register(fmt.Sprintf("%d:_local%d", i, j), res)
		}
	}
	return r
}

func (r *resources) validateUsage() error {
	ids := make([]string, 0, len(r.items))
	for id := range r.items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if !r.used[id] {
			return Invalidf("Unused filter resource %s", id)
		}
		if item := r.items[id]; item.resource.kind == resourceText && strings.Contains(item.resource.text, "\x00") {
			return Invalid("Text resources cannot contain NUL")
		}
	}
	return nil
}

func (r *resources) stage(engine *Engine) error {
	for _, item := range r.items {
		switch item.resource.kind {
		case resourceText:
			if err := os.WriteFile(item.path, []byte(item.resource.text), 0o600); err != nil {
				return ioError(err)
			}
		default:
			if err := copyFile(item.resource.path, item.path); err != nil {
				return err
			}
			if item.resource.kind != resourceSubtitle {
				continue
			}
			meta, err := engine.Open(item.path).Probe()
			if err != nil {
				return err
			}
			ok := len(meta.Streams()) > 0
			for _, s := range meta.Streams() {
				ok = ok && s.isType("subtitle")
			}
			if !ok {
				return Invalid("Expected a standalone subtitle resource")
			}
		}
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return ioError(err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return ioError(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return ioError(err)
	}
	return ioError(out.Close())
}

func (r *resources) compile(expression string, output int) (string, error) {
	if err := validateFilter(expression); err != nil {
		return "", err
	}
	if !strings.Contains(expression, "{{") && !strings.Contains(expression, "}}") {
		return expression, nil
	}
	var b strings.Builder
	for _, part := range splitTopLevel(expression, ",;") {
		compiled, err := r.filter(part.text, output)
		if err != nil {
			return "", err
		}
		b.WriteString(compiled)
		if part.separator != 0 {
			b.WriteRune(part.separator)
		}
	}
	return b.String(), nil
}

func (r *resources) filter(expression string, output int) (string, error) {
	if !strings.Contains(expression, "{{") && !strings.Contains(expression, "}}") {
		return expression, nil
	}
	invalid := Invalid("Invalid filter resource placeholder")
	prefix, args, ok := strings.Cut(expression, "=")
	if !ok {
		return "", invalid
	}
	name := prefix[strings.LastIndex(prefix, "]")+1:]
	name, _, _ = strings.Cut(strings.TrimSpace(name), "@")
	label := ""
	if i := strings.Index(args, "["); i >= 0 {
		args, label = args[:i], args[i:]
	}
	keys := map[string]string{}
	parts := splitTopLevel(args, ":")
	for _, part := range parts {
		key, value, ok := strings.Cut(part.text, "=")
		if _, dup := keys[key]; !ok || dup {
			return "", invalid
		}
		keys[key] = value
	}
	var out []string
	for _, part := range parts {
		key, value, _ := strings.Cut(part.text, "=")
		if !strings.Contains(value, "{{") && !strings.Contains(value, "}}") {
			out = append(out, part.text)
			continue
		}
		ref, opened := strings.CutPrefix(value, "{{")
		ref, closed := strings.CutSuffix(ref, "}}")
		if !opened || !closed {
			return "", invalid
		}
		id := ref
		if strings.HasPrefix(ref, "_local") {
			if output < 0 {
				return "", invalid
			}
			id = fmt.Sprintf("%d:%s", output, ref)
		}
		item, ok := r.items[id]
		if !ok {
			return "", invalid
		}
		kind := item.resource.kind
		valid := false
		switch {
		case name == "drawtext" && key == "fontfile" && kind == resourceFile, name == "lut3d" && key == "file" && kind == resourceFile:
			valid = true
		case name == "drawtext" && key == "textfile" && kind == resourceText:
			reload, hasReload := keys["reload"]
			_, hasText := keys["text"]
			valid = keys["expansion"] == "none" && (!hasReload || reload == "0") && !hasText
		case name == "subtitles" && key == "filename" && kind == resourceSubtitle:
			_, hasF := keys["f"]
			valid = !hasF
		}
		if !valid {
			return "", invalid
		}
		out = append(out, key+"="+escapeFilterPath(item.path))
		r.used[id] = true
	}
	return prefix + "=" + strings.Join(out, ":") + label, nil
}

type splitPart struct {
	text      string
	separator rune
}

// splitTopLevel splits on top-level separators only. FFmpeg owns the filter grammar.
func splitTopLevel(s, separators string) []splitPart {
	var parts []splitPart
	start := 0
	quoted, escaped := false, false
	for i, c := range s {
		switch {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '\'':
			quoted = !quoted
		case !quoted && strings.ContainsRune(separators, c):
			parts = append(parts, splitPart{s[start:i], c})
			start = i + len(string(c))
		}
	}
	return append(parts, splitPart{s[start:], 0})
}

func escapeFilterPath(s string) string {
	esc := func(v, special string) string {
		var b strings.Builder
		for _, c := range v {
			if unicode.IsSpace(c) || strings.ContainsRune(special, c) {
				b.WriteByte('\\')
			}
			b.WriteRune(c)
		}
		return b.String()
	}
	return esc(esc(s, `\': `), `\'[],; `)
}
