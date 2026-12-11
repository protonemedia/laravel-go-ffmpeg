package ffmpeg

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Versions holds the display versions of the configured binaries, from the first line of
// -version.
type Versions struct {
	// FFmpeg is FFmpeg's release number, such as 9.0.2, or its build token when it has no
	// release number. It is unknown when the banner can't be read.
	FFmpeg string `json:"ffmpeg"`
	// FFprobe is FFprobe's release number or build token, read like FFmpeg.
	FFprobe string `json:"ffprobe"`
}

// Protocols lists the protocol names of a binary's -protocols listing, sorted and deduplicated.
type Protocols struct {
	// Input lists the protocols the binary can read from.
	Input []string `json:"input"`
	// Output lists the protocols the binary can write to.
	Output []string `json:"output"`
}

// TemporaryRoot is the result of the write check under the temporary files root.
type TemporaryRoot struct {
	// Writable is always true in a returned report, because a failed check returns an error.
	Writable bool `json:"writable"`
}

// Hardware explains what the hardware listings do and don't prove.
type Hardware struct {
	// DeviceUsabilityTested is always false: the report lists compiled-in accelerators
	// without opening a device.
	DeviceUsabilityTested bool `json:"device_usability_tested"`
	// Note says that devices, drivers and permissions need a separate check.
	Note string `json:"note"`
}

// Capabilities lists the compiled features of the configured FFmpeg and FFprobe binaries.
// It encodes to the same JSON as Laravel Rust's report.
type Capabilities struct {
	// Versions holds the display versions of both binaries.
	Versions Versions `json:"versions"`
	// Encoders lists the names from ffmpeg -encoders, sorted.
	Encoders []string `json:"encoders"`
	// Muxers lists the names from ffmpeg -muxers, sorted, with aliases listed separately.
	Muxers []string `json:"muxers"`
	// Filters lists the names from ffmpeg -filters, sorted.
	Filters []string `json:"filters"`
	// BitstreamFilters lists the names from ffmpeg -bsfs, sorted.
	BitstreamFilters []string `json:"bitstream_filters"`
	// HardwareAccelerators lists the methods from ffmpeg -hwaccels, sorted. It may be empty.
	HardwareAccelerators []string `json:"hardware_accelerators"`
	// Protocols lists the protocols from ffmpeg -protocols.
	Protocols Protocols `json:"protocols"`
	// FFprobeProtocols lists the protocols from ffprobe -protocols.
	FFprobeProtocols Protocols `json:"ffprobe_protocols"`
	// TemporaryRoot is the result of the temporary files root write check.
	TemporaryRoot TemporaryRoot `json:"temporary_root"`
	// Hardware notes the limits of the hardware listings.
	Hardware Hardware `json:"hardware"`
}

// Doctor inspects both binaries and checks a write and removal under the temporary files root.
func (e *Engine) Doctor() (*Capabilities, error) { return e.Capabilities() }

// Capabilities inspects both binaries and checks the temporary root, like [Engine.Doctor].
// The whole inspection runs within 120 seconds or the engine's timeout, whichever is
// shorter, and each listing within 15 seconds and 2 MiB of output.
func (e *Engine) Capabilities() (*Capabilities, error) {
	return withBudget(e, 120*time.Second, inspectCapabilities)
}

func inspectCapabilities(engine *Engine) (*Capabilities, error) {
	ffmpeg, ffprobe, err := engine.Versions()
	if err != nil {
		return nil, binaryError(err)
	}
	c := &Capabilities{Versions: Versions{versionToken(ffmpeg, "ffmpeg"), versionToken(ffprobe, "ffprobe")}}
	engine = engine.clone()
	if engine.Config.Timeout <= 0 || engine.Config.Timeout > 15*time.Second {
		engine.Config.Timeout = 15 * time.Second
	}
	engine.Config.MaxOutputBytes = min(engine.Config.MaxOutputBytes, 2<<20)
	listing := func(flag string) (string, error) { return capture(engine.FFmpegInfo("-hide_banner", flag)) }
	for _, l := range []struct {
		kind listKind
		flag string
		into *[]string
	}{
		{listEncoders, "-encoders", &c.Encoders},
		{listMuxers, "-muxers", &c.Muxers},
		{listFilters, "-filters", &c.Filters},
		{listBsfs, "-bsfs", &c.BitstreamFilters},
		{listHwaccels, "-hwaccels", &c.HardwareAccelerators},
	} {
		text, err := listing(l.flag)
		if err != nil {
			return nil, err
		}
		if *l.into, err = parseList(l.kind, text); err != nil {
			return nil, err
		}
	}
	text, err := listing("-protocols")
	if err != nil {
		return nil, err
	}
	if c.Protocols, err = parseProtocols(text); err != nil {
		return nil, err
	}
	if text, err = capture(engine.RunProbe("-hide_banner", "-protocols")); err != nil {
		return nil, err
	}
	if c.FFprobeProtocols, err = parseProtocols(text); err != nil {
		return nil, err
	}
	probe, err := os.CreateTemp(engine.Config.TemporaryFilesRoot, ".tmp")
	if err == nil {
		_, err = probe.Write([]byte("ok"))
		err = errors.Join(err, probe.Close(), os.Remove(probe.Name()))
	}
	if err != nil {
		//lint:ignore ST1005 the message matches Laravel Rust's
		return nil, &Error{Kind: ErrIO, Err: errors.New("Cannot write to the temporary media root")}
	}
	c.TemporaryRoot = TemporaryRoot{Writable: true}
	c.Hardware = Hardware{Note: "The listings describe compiled-in support. Device, driver, permission and runtime availability require a separate check."}
	return c, nil
}

// Available lists the names in one category: encoders, muxers, filters, bitstream_filters,
// hardware_accelerators, input_protocols, output_protocols, ffprobe_input_protocols or
// ffprobe_output_protocols. It fails for any other category.
func (c *Capabilities) Available(category string) ([]string, error) {
	switch category {
	case "encoders":
		return c.Encoders, nil
	case "muxers":
		return c.Muxers, nil
	case "filters":
		return c.Filters, nil
	case "bitstream_filters":
		return c.BitstreamFilters, nil
	case "hardware_accelerators":
		return c.HardwareAccelerators, nil
	case "input_protocols":
		return c.Protocols.Input, nil
	case "output_protocols":
		return c.Protocols.Output, nil
	case "ffprobe_input_protocols":
		return c.FFprobeProtocols.Input, nil
	case "ffprobe_output_protocols":
		return c.FFprobeProtocols.Output, nil
	}
	return nil, Invalid("Unknown capability category")
}

// Has reports whether the category lists exactly this name. It returns false for an
// unknown category.
func (c *Capabilities) Has(category, name string) bool {
	list, err := c.Available(category)
	return err == nil && slices.Contains(list, name)
}

var requirementName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// Missing returns the required names each category lacks, keyed by category. Satisfied
// categories are left out, so an empty map means everything is available. It fails for an
// unknown category or a name that isn't 1 to 128 ASCII letters, digits, _, . or -.
func (c *Capabilities) Missing(requirements map[string][]string) (map[string][]string, error) {
	missing := map[string][]string{}
	categories := make([]string, 0, len(requirements))
	for category := range requirements {
		categories = append(categories, category)
	}
	slices.Sort(categories)
	for _, category := range categories {
		available, err := c.Available(category)
		if err != nil {
			return nil, err
		}
		for _, name := range requirements[category] {
			if !requirementName.MatchString(name) {
				return nil, Invalid("Invalid capability requirement name")
			}
			if !slices.Contains(available, name) {
				missing[category] = append(missing[category], name)
			}
		}
	}
	return missing, nil
}

// Require returns nil when every required name is available, and an error otherwise. It
// takes the same requirements as [Capabilities.Missing].
func (c *Capabilities) Require(requirements map[string][]string) error {
	missing, err := c.Missing(requirements)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return Invalid("Required compiled-in media capabilities are missing")
	}
	return nil
}

func binaryError(err error) error {
	var e *Error
	if errors.As(err, &e) {
		switch e.Kind {
		case ErrProcess:
			return Invalid("Cannot inspect media binary capabilities")
		case ErrIO:
			//lint:ignore ST1005 the message matches Laravel Rust's
			return &Error{Kind: ErrIO, Err: errors.New("Cannot inspect configured media binary")}
		}
	}
	return err
}

func requireInputProtocols(engine *Engine, whitelist string) error {
	if whitelist == "file" {
		return nil
	}
	engine = engine.clone()
	engine.Config.MaxOutputBytes = min(engine.Config.MaxOutputBytes, 65536)
	text, err := capture(engine.RunProbe("-hide_banner", "-protocols"))
	if err != nil {
		return err
	}
	input, _, err := protocolDirections(text)
	if err != nil {
		return err
	}
	names := strings.Fields(input)
	for required := range strings.SplitSeq(whitelist, ",") {
		if !slices.Contains(names, required) {
			return Invalid("FFprobe lacks a required input protocol")
		}
	}
	return nil
}

func capture(output *ProcessOutput, err error) (string, error) {
	if err != nil {
		return "", binaryError(err)
	}
	if !utf8.Valid(output.Stdout) {
		return "", Invalid("Invalid media capability listing")
	}
	return string(output.Stdout), nil
}

var (
	releaseToken = regexp.MustCompile(`^[0-9]+\.[0-9]+(?:\.[0-9]+)?$`)
	buildToken   = regexp.MustCompile(`^[A-Za-z0-9_.+~-]{1,64}$`)
)

// versionToken keeps only the display token; the engine validates the version.
func versionToken(text, tool string) string {
	words := strings.Fields(text)
	if len(words) < 3 || words[0] != tool || words[1] != "version" {
		return "unknown"
	}
	token := words[2]
	release, _, _ := strings.Cut(strings.TrimPrefix(token, "n"), "-")
	if releaseToken.MatchString(release) {
		return release
	}
	if buildToken.MatchString(token) {
		return token
	}
	return "unknown"
}

type listKind int

const (
	listEncoders listKind = iota
	listMuxers
	listFilters
	listBsfs
	listHwaccels
)

var listings = map[listKind]struct {
	headers []string
	row     *regexp.Regexp
}{
	listEncoders: {[]string{"Encoders:"}, regexp.MustCompile(`^\s*[VAS][A-Z.]{5}\s+([A-Za-z0-9_,-]+)\s+\S`)},
	listMuxers:   {[]string{"Formats:", "File formats:", "Muxers:"}, regexp.MustCompile(`^\s*D?Ed?\s+([A-Za-z0-9_,-]+)\s+\S`)},
	listFilters:  {[]string{"Filters:"}, regexp.MustCompile(`^\s*[TSC.]{2,3}\s+([A-Za-z0-9_]+)\s+\S+\s+\S`)},
	listBsfs:     {[]string{"Bitstream filters:"}, regexp.MustCompile(`^\s*([A-Za-z0-9_]+)\s*$`)},
	listHwaccels: {[]string{"Hardware acceleration methods:"}, regexp.MustCompile(`^\s*([A-Za-z0-9_]+)\s*$`)},
}

func parseList(kind listKind, output string) ([]string, error) {
	lines := strings.Split(strings.TrimLeft(output, " \t\r\n"), "\n")
	l := listings[kind]
	if !slices.Contains(l.headers, strings.TrimRight(lines[0], " \t\r")) {
		return nil, Invalid("Invalid media capability listing")
	}
	names := []string{}
	for _, line := range lines[1:] {
		if m := l.row.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil {
			for name := range strings.SplitSeq(m[1], ",") {
				if name != "" {
					names = append(names, name)
				}
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 && kind != listHwaccels {
		return nil, Invalid("Empty media capability listing")
	}
	return names, nil
}

func protocolDirections(output string) (string, string, error) {
	_, directions, ok := strings.Cut(output, "Input:")
	if !ok {
		return "", "", Invalid("Invalid media protocol listing")
	}
	input, out, ok := strings.Cut(directions, "Output:")
	if !ok {
		return "", "", Invalid("Invalid media protocol listing")
	}
	return input, out, nil
}

var protocolName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func parseProtocols(output string) (Protocols, error) {
	input, out, err := protocolDirections(output)
	if err != nil {
		return Protocols{}, err
	}
	names := func(section string) ([]string, error) {
		list := strings.Fields(section)
		for _, name := range list {
			if !protocolName.MatchString(name) {
				return nil, Invalid("Invalid media protocol listing")
			}
		}
		slices.Sort(list)
		list = slices.Compact(list)
		if len(list) == 0 {
			return nil, Invalid("Invalid media protocol listing")
		}
		return list, nil
	}
	in, err := names(input)
	if err != nil {
		return Protocols{}, err
	}
	o, err := names(out)
	if err != nil {
		return Protocols{}, err
	}
	return Protocols{Input: in, Output: o}, nil
}
