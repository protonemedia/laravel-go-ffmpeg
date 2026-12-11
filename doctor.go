package ffmpeg

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strings"

	"encoding/json/jsontext"
	json "encoding/json/v2"

	"go.laravel.com/console"
)

// doctorCommand checks the configured FFmpeg, FFprobe and workspace.
type doctorCommand struct {
	json     bool
	encoder  []string
	muxer    []string
	filter   []string
	protocol []string
	bsf      []string
	hwaccel  []string
	require  []string
}

func (*doctorCommand) Name() string { return "ffmpeg:doctor" }

func (*doctorCommand) Description() string {
	return "Check the configured FFmpeg, FFprobe, and workspace"
}

func (d *doctorCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&d.json, "json", false, "Print the capabilities as JSON")
	list := func(target *[]string, name, usage string) {
		add := func(value string) error { *target = append(*target, value); return nil }
		flags.Func(name, usage, add)
		flags.Func("require-"+name, "Same as --"+name, add)
	}
	list(&d.encoder, "encoder", "Require an encoder, such as libx264")
	list(&d.muxer, "muxer", "Require a muxer, such as mp4")
	list(&d.filter, "filter", "Require a filter, such as scale")
	list(&d.protocol, "protocol", "Require an input protocol in FFmpeg and FFprobe, such as https")
	list(&d.bsf, "bsf", "Require a bitstream filter, such as h264_mp4toannexb")
	list(&d.hwaccel, "hwaccel", "Require a hardware accelerator, such as cuda")
	flags.Func("require", "Require a capability as `CATEGORY=NAME`", func(value string) error {
		d.require = append(d.require, value)
		return nil
	})
}

func (d *doctorCommand) Run(ctx context.Context, c *console.Console) error {
	capabilities, err := From(ctx).Doctor(ctx)
	if err != nil {
		if d.json {
			line, _ := json.Marshal(map[string]string{"error": err.Error()})
			c.Line(string(line))
			return &console.ExitError{Code: 1}
		}
		return err
	}
	requirements := map[string][]string{}
	add := func(category string, names ...string) {
		if len(names) > 0 {
			requirements[category] = append(requirements[category], names...)
		}
	}
	add("encoders", d.encoder...)
	add("muxers", d.muxer...)
	add("filters", d.filter...)
	add("input_protocols", d.protocol...)
	add("ffprobe_input_protocols", d.protocol...)
	add("bitstream_filters", d.bsf...)
	add("hardware_accelerators", d.hwaccel...)
	for _, spec := range d.require {
		category, name, ok := strings.Cut(spec, "=")
		if !ok {
			return Invalid("--require expects CATEGORY=NAME")
		}
		add(category, name)
	}
	missing, err := capabilities.Missing(requirements)
	if err != nil {
		return err
	}
	if d.json {
		report, err := json.Marshal(capabilities)
		if err != nil {
			return err
		}
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(report, &fields); err != nil {
			return err
		}
		if fields["missing"], err = json.Marshal(missing, json.Deterministic(true)); err != nil {
			return err
		}
		out, err := json.Marshal(fields, json.Deterministic(true))
		if err != nil {
			return err
		}
		value := jsontext.Value(out)
		if err := value.Indent(); err != nil {
			return err
		}
		c.Line(string(value))
	} else {
		c.Line(fmt.Sprintf("FFmpeg %s / FFprobe %s", capabilities.Versions.FFmpeg, capabilities.Versions.FFprobe))
		c.Line(fmt.Sprintf("%d encoders, %d muxers, %d filters. Temporary directory is writable.",
			len(capabilities.Encoders), len(capabilities.Muxers), len(capabilities.Filters)))
		for _, category := range slices.Sorted(maps.Keys(missing)) {
			c.Error(fmt.Sprintf("Missing %s: %s", category, strings.Join(missing[category], ", ")))
		}
	}
	if len(missing) > 0 {
		return &console.ExitError{Code: 1}
	}
	return nil
}
