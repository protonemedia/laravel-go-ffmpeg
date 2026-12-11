package ffmpeg

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.laravel.com/queue"
	"go.laravel.com/storage"
)

// CompositionOutput is one destination of a [CompositionPlan] with its encoding recipe, stream
// maps and filters. Create it with [Output.To] or [NewCompositionOutput].
type CompositionOutput struct {
	destination   DiskPath
	recipe        *OutputRecipe
	maps          []string
	metadata      sourceSelection
	chapters      sourceSelection
	beforeFilters []ResourceFilter
	filters       []ResourceFilter
}

// sourceSelection keeps the recipe's source, or overrides it with an input or with none.
type sourceSelection struct {
	set   bool
	input *int
}

func (s sourceSelection) override() *sourceOverride {
	if !s.set {
		return nil
	}
	return &sourceOverride{input: s.input}
}

// MarshalJSON encodes "recipe", "omit" or {"input": n}.
func (s sourceSelection) MarshalJSON() ([]byte, error) {
	switch {
	case !s.set:
		return []byte(`"recipe"`), nil
	case s.input == nil:
		return []byte(`"omit"`), nil
	}
	return json.Marshal(map[string]int{"input": *s.input})
}

// UnmarshalJSON decodes "recipe", "omit" or {"input": n}.
func (s *sourceSelection) UnmarshalJSON(data []byte) error {
	var name string
	if json.Unmarshal(data, &name) == nil {
		switch name {
		case "recipe":
			*s = sourceSelection{}
			return nil
		case "omit":
			*s = sourceSelection{set: true}
			return nil
		}
		return Invalidf("Unknown source selection %q", name)
	}
	var input struct {
		Input int `json:"input"`
	}
	if err := json.Unmarshal(data, &input, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	*s = sourceSelection{set: true, input: &input.Input}
	return nil
}

// To validates the settings as a recipe and assigns a named-disk destination for a
// composition.
func (o *Output) To(destination DiskPath) (*CompositionOutput, error) {
	recipe, err := o.Recipe()
	if err != nil {
		return nil, err
	}
	return NewCompositionOutput(destination, recipe), nil
}

// ToDisk assigns a destination by disk name and key.
func (o *Output) ToDisk(disk, path string) (*CompositionOutput, error) {
	destination, err := NewDiskPath(disk, path)
	if err != nil {
		return nil, err
	}
	return o.To(destination)
}

// NewCompositionOutput writes destination with recipe, keeping the recipe's metadata and
// chapter settings unless a different input is selected.
func NewCompositionOutput(destination DiskPath, recipe *OutputRecipe) *CompositionOutput {
	return &CompositionOutput{destination: destination, recipe: recipe}
}

// Map adds an FFmpeg stream map, such as 1:a:0 or a graph label like [preview], after any maps
// in the recipe.
func (c *CompositionOutput) Map(spec string) *CompositionOutput {
	c.maps = append(c.maps, spec)
	return c
}

// MetadataFrom copies global metadata from the input with this zero-based index. Nil omits
// metadata.
func (c *CompositionOutput) MetadataFrom(input *int) *CompositionOutput {
	c.metadata = sourceSelection{set: true, input: input}
	return c
}

// ChaptersFrom copies chapters from the input with this zero-based index. Nil omits chapters.
func (c *CompositionOutput) ChaptersFrom(input *int) *CompositionOutput {
	c.chapters = sourceSelection{set: true, input: input}
	return c
}

// BeforeFilters applies a resource filter before the recipe's filters, in registration order.
func (c *CompositionOutput) BeforeFilters(filter ResourceFilter) *CompositionOutput {
	c.beforeFilters = append(c.beforeFilters, filter)
	return c
}

// Filter applies a resource filter after the recipe's filters, in registration order.
func (c *CompositionOutput) Filter(filter ResourceFilter) *CompositionOutput {
	c.filters = append(c.filters, filter)
	return c
}

// Destination returns the output's location.
func (c *CompositionOutput) Destination() DiskPath { return c.destination }

type compositionOutputJSON struct {
	Destination   DiskPath         `json:"destination"`
	Recipe        *OutputRecipe    `json:"recipe"`
	Maps          []string         `json:"maps"`
	Metadata      sourceSelection  `json:"metadata"`
	Chapters      sourceSelection  `json:"chapters"`
	BeforeFilters []ResourceFilter `json:"before_filters,omitempty"`
	Filters       []ResourceFilter `json:"filters"`
}

// MarshalJSON encodes the output in the Laravel Rust crate's shape.
func (c *CompositionOutput) MarshalJSON() ([]byte, error) {
	return json.Marshal(compositionOutputJSON{c.destination, c.recipe, nonNil(c.maps), c.metadata, c.chapters, c.beforeFilters, nonNil(c.filters)})
}

// UnmarshalJSON decodes an output and validates its recipe.
func (c *CompositionOutput) UnmarshalJSON(data []byte) error {
	var decoded compositionOutputJSON
	if err := json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if decoded.Recipe == nil {
		return Invalid("A composition output requires a recipe")
	}
	*c = CompositionOutput{decoded.Destination, decoded.Recipe, decoded.Maps, decoded.Metadata, decoded.Chapters, decoded.BeforeFilters, decoded.Filters}
	return nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// ResourceFilter is a video filter that reads named [Resource]s of the plan. Resource names
// start with an ASCII letter and contain only letters, digits and _. The filters are
// [LUT3DFilter], [BurnSubtitlesFilter] and [DrawTextFilter].
type ResourceFilter struct {
	kind string
	name string
	draw *DrawText
}

// DrawText holds the settings of [DrawTextFilter].
type DrawText struct {
	// Font names the file resource holding the font.
	Font string `json:"font"`
	// Text names the resource holding the text, usually a text resource.
	Text string `json:"text"`
	// Size is the font size passed to fontsize. It must be positive.
	Size int `json:"size"`
	// X is the horizontal offset in pixels from the frame's left edge.
	X int `json:"x"`
	// Y is the vertical offset in pixels from the frame's top edge.
	Y int `json:"y"`
	// Color is a name, such as white, or hex #RRGGBB or 0xRRGGBB with an optional alpha byte.
	Color string `json:"color"`
}

// LUT3DFilter applies the 3D lookup table in the file resource name with FFmpeg's lut3d
// filter.
func LUT3DFilter(name string) ResourceFilter { return ResourceFilter{kind: "lut3d", name: name} }

// BurnSubtitlesFilter draws the subtitle resource name onto the video with FFmpeg's subtitles
// filter.
func BurnSubtitlesFilter(name string) ResourceFilter {
	return ResourceFilter{kind: "burn_subtitles", name: name}
}

// DrawTextFilter draws text with FFmpeg's drawtext filter, without expanding %{...} sequences.
func DrawTextFilter(settings DrawText) ResourceFilter {
	return ResourceFilter{kind: "draw_text", draw: &settings}
}

// MarshalJSON encodes the filter tagged by its type.
func (f ResourceFilter) MarshalJSON() ([]byte, error) {
	if f.kind == "draw_text" {
		return marshalTagged(f.kind, f.draw)
	}
	return marshalTagged(f.kind, map[string]string{"name": f.name})
}

// UnmarshalJSON decodes a filter tagged by its type.
func (f *ResourceFilter) UnmarshalJSON(data []byte) error {
	tag, rest, err := tagOf(data)
	if err != nil {
		return err
	}
	strict := json.RejectUnknownMembers(true)
	switch tag {
	case "lut3d", "burn_subtitles":
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rest, &named, strict); err != nil {
			return err
		}
		*f = ResourceFilter{kind: tag, name: named.Name}
	case "draw_text":
		var draw DrawText
		if err := json.Unmarshal(rest, &draw, strict); err != nil {
			return err
		}
		*f = ResourceFilter{kind: tag, draw: &draw}
	default:
		return Invalidf("Unknown resource filter %q", tag)
	}
	return nil
}

func (f ResourceFilter) expression() (string, error) {
	name := func(s string) (string, error) {
		if s == "" || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') {
			return "", Invalid("Invalid filter resource name")
		}
		for _, c := range []byte(s) {
			if !isASCIIAlnum(c) && c != '_' {
				return "", Invalid("Invalid filter resource name")
			}
		}
		return "{{" + s + "}}", nil
	}
	switch f.kind {
	case "lut3d":
		n, err := name(f.name)
		return "lut3d=file=" + n, err
	case "burn_subtitles":
		n, err := name(f.name)
		return "subtitles=filename=" + n, err
	case "draw_text":
		d := f.draw
		if d.Size <= 0 || !validColor(d.Color) {
			return "", Invalid("Invalid queued drawtext settings")
		}
		font, err := name(d.Font)
		if err != nil {
			return "", err
		}
		text, err := name(d.Text)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("drawtext=fontfile=%s:textfile=%s:expansion=none:reload=0:fontsize=%d:x=%d:y=%d:fontcolor=%s", font, text, d.Size, d.X, d.Y, d.Color), nil
	}
	return "", Invalid("Unknown resource filter")
}

// Resource is a file or text that [ResourceFilter]s reference by name. Register it with
// [CompositionPlan.Resource]. The worker stages it in its private workspace. Create it with
// [FileResource], [SubtitleResource] or [TextResource].
type Resource struct {
	kind    string
	path    DiskPath
	content string
}

// FileResource is a disk file, such as a LUT or font.
func FileResource(path DiskPath) Resource { return Resource{kind: "file", path: path} }

// SubtitleResource is a standalone subtitle file. Staging fails unless it contains only
// subtitle streams.
func SubtitleResource(path DiskPath) Resource { return Resource{kind: "subtitle", path: path} }

// TextResource is inline text written to a file on the worker. It may not contain NUL.
func TextResource(content string) Resource { return Resource{kind: "text", content: content} }

// MarshalJSON encodes the resource tagged by its type.
func (r Resource) MarshalJSON() ([]byte, error) {
	if r.kind == "text" {
		return marshalTagged(r.kind, map[string]string{"content": r.content})
	}
	return marshalTagged(r.kind, map[string]DiskPath{"path": r.path})
}

// UnmarshalJSON decodes a resource tagged by its type.
func (r *Resource) UnmarshalJSON(data []byte) error {
	tag, rest, err := tagOf(data)
	if err != nil {
		return err
	}
	var fields struct {
		Path    *DiskPath `json:"path"`
		Content *string   `json:"content"`
	}
	if err := json.Unmarshal(rest, &fields, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	switch {
	case (tag == "file" || tag == "subtitle") && fields.Path != nil && fields.Content == nil:
		*r = Resource{kind: tag, path: *fields.Path}
	case tag == "text" && fields.Content != nil && fields.Path == nil:
		*r = Resource{kind: tag, content: *fields.Content}
	default:
		return Invalidf("Invalid %q resource", tag)
	}
	return nil
}

// Edge places an [Overlay] on one axis. Create it with [Near], [Far] or [Centered].
type Edge struct {
	side   string
	margin int
}

// Near places the overlay margin pixels from the left or top edge.
func Near(margin int) Edge { return Edge{"near", margin} }

// Far places the overlay margin pixels from the right or bottom edge.
func Far(margin int) Edge { return Edge{"far", margin} }

// Centered centers the overlay on this axis.
func Centered() Edge { return Edge{side: "center"} }

// MarshalJSON encodes "center", {"near": n} or {"far": n}.
func (e Edge) MarshalJSON() ([]byte, error) {
	if e.side == "center" {
		return []byte(`"center"`), nil
	}
	return json.Marshal(map[string]int{e.side: e.margin})
}

// UnmarshalJSON decodes "center", {"near": n} or {"far": n}.
func (e *Edge) UnmarshalJSON(data []byte) error {
	var name string
	if json.Unmarshal(data, &name) == nil {
		if name != "center" {
			return Invalidf("Unknown edge %q", name)
		}
		*e = Centered()
		return nil
	}
	var sides map[string]int
	if err := json.Unmarshal(data, &sides); err != nil || len(sides) != 1 {
		return Invalid("Expected one edge")
	}
	for side, margin := range sides {
		if side != "near" && side != "far" || margin < 0 {
			return Invalidf("Unknown edge %q", side)
		}
		*e = Edge{side, margin}
	}
	return nil
}

// Overlay is a watermark image from a named disk, drawn over the primary input's video in every
// output.
type Overlay struct {
	// Image is the location of a PNG or JPEG image, or a GIF.
	Image DiskPath `json:"image"`
	// Horizontal is the horizontal placement. Defaults to the right edge with no margin.
	Horizontal Edge `json:"horizontal"`
	// Vertical is the vertical placement. Defaults to the bottom edge with no margin.
	Vertical Edge `json:"vertical"`
	// Size is the scaled size as [width, height] in pixels. A nil side keeps the aspect
	// ratio, but at least one side must be set. Nil keeps the image size. [Overlay.ScaledTo] sets it.
	Size *[2]*int `json:"size"`
	// Opacity runs from 0 (transparent) to 1 (opaque). Defaults to 1.
	Opacity float64 `json:"opacity"`
	// Looping repeats a GIF for the length of the video. Only GIF images may loop.
	Looping bool `json:"looping"`
}

// NewOverlay places image in the bottom-right corner at full opacity, without scaling or
// looping.
func NewOverlay(image DiskPath) Overlay {
	return Overlay{Image: image, Horizontal: Far(0), Vertical: Far(0), Opacity: 1}
}

// ScaledTo returns a copy of the overlay scaled to width by height pixels. A zero dimension
// keeps the image's aspect ratio, as in [Watermark.Size], so at least one must be positive.
func (o Overlay) ScaledTo(width, height int) Overlay {
	side := func(n int) *int {
		if n == 0 {
			return nil
		}
		return &n
	}
	o.Size = &[2]*int{side(width), side(height)}
	return o
}

func (o Overlay) position() *Watermark {
	mark := NewWatermark().Center()
	switch o.Horizontal.side {
	case "near":
		mark.Left(o.Horizontal.margin)
	case "far":
		mark.Right(o.Horizontal.margin)
	}
	switch o.Vertical.side {
	case "near":
		mark.Top(o.Vertical.margin)
	case "far":
		mark.Bottom(o.Vertical.margin)
	}
	if o.Size != nil {
		side := func(n *int) int {
			if n == nil {
				return 0
			}
			if *n == 0 {
				return -1
			}
			return *n
		}
		mark.Size(side(o.Size[0]), side(o.Size[1]))
	}
	return mark.Opacity(o.Opacity).Looping(o.Looping)
}

// CompositionPlan is a serializable multi-input, multi-output encode on named disks. Inputs
// are numbered in the order added, starting at 0. Every output names its destination disk,
// stream maps and recipe, and all outputs are validated before the first upload. Disk
// locations are resolved when the worker runs.
type CompositionPlan struct {
	inputs    []DiskPath
	outputs   []*CompositionOutput
	graph     []string
	resources map[string]Resource
	overlays  []Overlay
	cover     *DiskPath
	invalid   string
}

// NewCompositionPlan starts a plan with input as input 0.
func NewCompositionPlan(input DiskPath) *CompositionPlan {
	return &CompositionPlan{inputs: []DiskPath{input}, resources: map[string]Resource{}}
}

// Input adds an input.
func (p *CompositionPlan) Input(input DiskPath) *CompositionPlan {
	p.inputs = append(p.inputs, input)
	return p
}

// Output adds an output. One FFmpeg run encodes every output, and all outputs must use the
// same pass count.
func (p *CompositionPlan) Output(output *CompositionOutput) *CompositionPlan {
	p.outputs = append(p.outputs, output)
	return p
}

// FilterComplex appends a filter graph. Repeated calls are joined with ;. Queued graphs may only
// use self-contained filters; attach files with [ResourceFilter]s instead.
func (p *CompositionPlan) FilterComplex(graph string) *CompositionPlan {
	p.graph = append(p.graph, graph)
	return p
}

// Resource registers a named resource for [ResourceFilter]s. A duplicate name fails
// validation, and so does a resource that no filter uses.
func (p *CompositionPlan) Resource(name string, resource Resource) *CompositionPlan {
	if _, taken := p.resources[name]; taken && p.invalid == "" {
		p.invalid = "Duplicate resource name"
	}
	p.resources[name] = resource
	return p
}

// Watermark adds an image overlay. Overlays are drawn in the order added.
func (p *CompositionPlan) Watermark(overlay Overlay) *CompositionPlan {
	p.overlays = append(p.overlays, overlay)
	return p
}

// CoverArt attaches a PNG or JPEG image as cover art. A second cover fails validation.
func (p *CompositionPlan) CoverArt(image DiskPath) *CompositionPlan {
	if p.cover != nil && p.invalid == "" {
		p.invalid = "Only one cover image can be attached"
	}
	p.cover = &image
	return p
}

func (p *CompositionPlan) locations() []DiskPath {
	out := slices.Clone(p.inputs)
	for _, o := range p.overlays {
		out = append(out, o.Image)
	}
	if p.cover != nil {
		out = append(out, *p.cover)
	}
	for _, name := range slices.Sorted(mapsKeys(p.resources)) {
		if r := p.resources[name]; r.kind != "text" {
			out = append(out, r.path)
		}
	}
	return out
}

func (p *CompositionPlan) destinations(parent string) []string {
	var out []string
	for i, o := range p.outputs {
		out = append(out, filepath.Join(parent, fmt.Sprintf("output-%d.%s", i, o.destination.extension())))
	}
	return out
}

// Validate checks the plan without reading any file: locations, distinct destinations, output
// containers, pass counts, graphs and the FFmpeg arguments the plan would produce.
func (p *CompositionPlan) Validate() error {
	if p.invalid != "" {
		return Invalid(p.invalid)
	}
	if len(p.inputs) == 0 || len(p.outputs) == 0 {
		return Invalid("A composition needs at least one source and one output")
	}
	engine := NewEngine()
	sources := map[DiskPath]*Media{}
	for _, path := range p.locations() {
		if err := path.Validate(); err != nil {
			return err
		}
		if err := standalonePath(path.Path); err != nil {
			return err
		}
		if sources[path] == nil {
			sources[path] = engine.Open(path.Path)
		}
	}
	destinations := map[DiskPath]bool{}
	for _, output := range p.outputs {
		path := output.destination
		if err := path.Validate(); err != nil {
			return err
		}
		// Use the ordinary durable encoder's single-file muxer rules.
		if err := validateOperation(EncodeOperation{}, path); err != nil {
			return err
		}
		if sources[path] != nil || destinations[path] {
			return Invalid("Composition destinations must be distinct from all inputs and each other")
		}
		destinations[path] = true
		if output.recipe.twoPass != p.outputs[0].recipe.twoPass {
			return Invalid("All outputs must use the same pass count")
		}
	}
	for _, g := range p.graph {
		if err := validateQueueGraph(g); err != nil {
			return err
		}
	}
	export, err := p.build(sources, p.destinations(""))
	if err != nil {
		return err
	}
	_, err = export.Inspect()
	return err
}

func (p *CompositionPlan) build(sources map[DiskPath]*Media, outputs []string) (*Output, error) {
	media := func(path DiskPath) (*Media, error) {
		if m := sources[path]; m != nil {
			return m, nil
		}
		return nil, Invalid("Missing staged composition resource")
	}
	first, err := media(p.inputs[0])
	if err != nil {
		return nil, err
	}
	export := first.Export()
	for _, input := range p.inputs[1:] {
		m, err := media(input)
		if err != nil {
			return nil, err
		}
		export.Input(m)
	}
	for _, name := range slices.Sorted(mapsKeys(p.resources)) {
		resource := p.resources[name]
		if resource.kind == "text" {
			export.TextResource(name, resource.content)
			continue
		}
		m, err := media(resource.path)
		if err != nil {
			return nil, err
		}
		file, ok := m.LocalPath()
		if !ok {
			return nil, Invalid("Expected a locally staged filter file")
		}
		if resource.kind == "file" {
			export.Resource(name, file)
		} else {
			export.SubtitleResource(name, file)
		}
	}
	for _, overlay := range p.overlays {
		m, err := media(overlay.Image)
		if err != nil {
			return nil, err
		}
		export.Watermark(m, overlay.position())
	}
	if p.cover != nil {
		m, err := media(*p.cover)
		if err != nil {
			return nil, err
		}
		export.CoverArt(m)
	}
	for _, g := range p.graph {
		export.FilterComplex(g)
	}
	if p.outputs[0].recipe.twoPass {
		export.TwoPass()
	}
	for i, output := range p.outputs {
		var before, after []string
		for _, f := range output.beforeFilters {
			e, err := f.expression()
			if err != nil {
				return nil, err
			}
			before = append(before, e)
		}
		for _, f := range output.filters {
			e, err := f.expression()
			if err != nil {
				return nil, err
			}
			after = append(after, e)
		}
		out := output.recipe.apply(NewOutput(), output.metadata.override(), output.chapters.override(), before)
		for _, m := range output.maps {
			out.Map(m)
		}
		for _, f := range after {
			out.VideoFilter(f)
		}
		export.WithOutput(outputs[i], out)
	}
	return export, nil
}

type compositionPlanJSON struct {
	Inputs    []DiskPath           `json:"inputs"`
	Outputs   []*CompositionOutput `json:"outputs"`
	Graph     []string             `json:"graph"`
	Resources map[string]Resource  `json:"resources"`
	Overlays  []Overlay            `json:"overlays"`
	Cover     *DiskPath            `json:"cover"`
}

// MarshalJSON encodes the plan in the Laravel Rust crate's shape.
func (p *CompositionPlan) MarshalJSON() ([]byte, error) {
	return json.Marshal(compositionPlanJSON{p.inputs, p.outputs, nonNil(p.graph), p.resources, nonNil(p.overlays), p.cover}, json.Deterministic(true))
}

// UnmarshalJSON decodes a plan and validates it.
func (p *CompositionPlan) UnmarshalJSON(data []byte) error {
	var decoded compositionPlanJSON
	if err := json.Unmarshal(data, &decoded, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	plan := &CompositionPlan{inputs: decoded.Inputs, outputs: decoded.Outputs, graph: decoded.Graph,
		resources: decoded.Resources, overlays: decoded.Overlays, cover: decoded.Cover}
	if plan.resources == nil {
		plan.resources = map[string]Resource{}
	}
	if err := plan.Validate(); err != nil {
		return err
	}
	*p = *plan
	return nil
}

// Run renders and publishes the composition with the [MediaService] of ctx's application.
func (p *CompositionPlan) Run(ctx context.Context) (*DiskExportResult, error) {
	return From(ctx).Compose(ctx, p)
}

// Queue validates the composition and dispatches it to the configured queue.
func (p *CompositionPlan) Queue(ctx context.Context) (queue.JobID, error) {
	job, err := NewCompositionJob(ctx, p)
	if err != nil {
		return "", err
	}
	return pending(ctx).Dispatch(ctx, job)
}

// Compose stages each distinct disk object once, encodes all outputs together and verifies
// them before publishing.
func (s *MediaService) Compose(ctx context.Context, plan *CompositionPlan) (*DiskExportResult, error) {
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	for _, output := range plan.outputs {
		path := output.destination
		if path.Disk == s.config.ResultsDisk && strings.HasPrefix(path.Path, "ffmpeg/jobs/") {
			return nil, Invalid("Job receipt paths are reserved on the results disk")
		}
	}
	sources := map[DiskPath]*Media{}
	for _, path := range plan.locations() {
		if sources[path] != nil {
			continue
		}
		staged, err := s.Open(ctx, path)
		if err != nil {
			return nil, err
		}
		defer staged.workspace.Close()
		sources[path] = staged.Media
	}
	work, err := NewWorkspace(sources[plan.inputs[0]].Engine)
	if err != nil {
		return nil, err
	}
	defer work.Close()
	paths := plan.destinations(work.Path())
	export, err := plan.build(sources, paths)
	if err != nil {
		return nil, err
	}
	exported, err := export.SaveOutputs()
	if err != nil {
		return nil, err
	}
	if !slices.Equal(paths, exported.Files) {
		return nil, Invalid("Unexpected composition inventory")
	}
	local, err := localDisk(ctx, work.Path())
	if err != nil {
		return nil, err
	}
	result := &DiskExportResult{Files: []DiskPath{}}
	for i, file := range paths {
		info, err := os.Stat(file)
		if err != nil {
			return nil, ioError(err)
		}
		if result.Bytes+uint64(info.Size()) < result.Bytes {
			return nil, Invalid("Composition size exceeds supported range")
		}
		result.Bytes += uint64(info.Size())
		destination := plan.outputs[i].destination
		if err := local.CopyToDisk(ctx, filepath.Base(file), storage.Use(destination.Disk), destination.Path); err != nil {
			return nil, &DiskPublicationError{Destination: destination, Published: result.Files, Err: err}
		}
		result.Artifacts = append(result.Artifacts, Artifact[DiskPath]{Path: destination, Bytes: uint64(info.Size()), Role: RoleOutput, Owned: true})
		result.Files = append(result.Files, destination)
	}
	result.Output = result.Files[0]
	return result, nil
}

// QueueComposition validates the plan and dispatches it to the configured queue, like
// [CompositionPlan.Queue].
func (s *MediaService) QueueComposition(ctx context.Context, plan *CompositionPlan) (queue.JobID, error) {
	return plan.Queue(ctx)
}

// CompositionJob runs a [CompositionPlan] on a worker and records its [JobResult] under the
// job ID.
type CompositionJob struct {
	// Plan holds the plan encrypted with the application key.
	Plan string `json:"plan"`
	// Options holds the retry and timeout settings read when the job was created.
	Options queue.Options `json:"options"`
}

// NewCompositionJob validates the plan and wraps it in a job, encrypting the plan with the
// application key.
func NewCompositionJob(ctx context.Context, plan *CompositionPlan) (CompositionJob, error) {
	if err := plan.Validate(); err != nil {
		return CompositionJob{}, err
	}
	sealed, err := seal(ctx, plan)
	if err != nil {
		return CompositionJob{}, err
	}
	return CompositionJob{Plan: sealed, Options: From(ctx).config.jobOptions()}, nil
}

// JobName names the job in queue payloads.
func (CompositionJob) JobName() string { return "laravel-ffmpeg.compose.v1" }

// JobOptions returns the retry and timeout settings.
func (j CompositionJob) JobOptions() queue.Options { return j.Options }

// Handle composes the plan and records the receipt, unless an earlier delivery completed it.
func (j CompositionJob) Handle(ctx context.Context) error {
	service := From(ctx)
	attempt := queue.AttemptOf(ctx)
	plan, err := unseal[CompositionPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	return withExportLock(ctx, "job:"+string(attempt.ID()), service.config.workerTimeout(), func(ctx context.Context) error {
		if done, err := service.completed(ctx, attempt.ID()); done || err != nil {
			return err
		}
		result, err := service.Compose(ctx, plan)
		if err != nil {
			return err
		}
		return service.record(ctx, attempt.ID(), JobResult{Completed: &CompletedJob{Attempt: attempt.Number(), Result: *result}})
	})
}

// Failed records the failed receipt, unless an earlier delivery completed the job.
func (j CompositionJob) Failed(ctx context.Context, failure error) error {
	plan, err := unseal[CompositionPlan](ctx, j.Plan)
	if err != nil {
		return err
	}
	return From(ctx).recordFailure(ctx, queue.AttemptOf(ctx), plan.outputs[0].destination, failure)
}
