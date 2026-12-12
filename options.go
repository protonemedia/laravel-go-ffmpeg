package ffmpeg

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// The scope and arity checks for caller-supplied FFmpeg argument lists. The lists match
// Laravel Rust's and Laravel PHP's allowlists.

type optionScope int

const (
	scopeInput optionScope = iota
	scopeOutput
	scopeGlobal
)

var patterns sync.Map

func matches(pattern, value string) bool {
	re, ok := patterns.Load(pattern)
	if !ok {
		re, _ = patterns.LoadOrStore(pattern, regexp.MustCompile(pattern))
	}
	return re.(*regexp.Regexp).MatchString(value)
}

func listed(list, name string) bool { return slices.Contains(strings.Fields(list), name) }

const (
	reservedOptions = "i y n progress stats stdin loglevel v hide_banner xerror protocol_whitelist map map_metadata map_chapters filter filter_complex filter_script filter_complex_script lavfi vf af pass passlogfile"
	switchOptions   = "accurate_seek an auto_conversion_filters autorotate autoscale benchmark benchmark_all bitexact copy_unknown copyinkf copyts debug_ts display_hflip display_vflip dn dump find_stream_info fix_sub_duration fix_sub_duration_heartbeat force_fps hex hide_banner hwaccels ignore_unknown n print_graphs re recast_media report shortest sn start_at_zero stats stdin vn vstats xerror y"
	globalOptions   = "filter_threads filter_complex_threads init_hw_device filter_hw_device"
	inputOptions    = "probesize analyzeduration thread_queue_size hwaccel hwaccel_device hwaccel_output_format ignore_loop"
	videoOptions    = "preset tune profile level pix_fmt maxrate minrate bufsize g keyint_min sc_threshold bf refs x264-params x265-params svtav1-params cpu-used deadline row-mt rc cq rc-lookahead spatial-aq temporal-aq aq-strength color_primaries color_trc colorspace color_range"
	audioOptions    = "ar ac q sample_fmt channel_layout compression_level strict"
	otherOptions    = "f movflags fps_mode threads disposition streamid tag r fpsmax shortest c bsf avoid_negative_ts max_muxing_queue_size muxdelay muxpreload flush_packets video_track_timescale frag_duration min_frag_duration cluster_time_limit cluster_size_limit write_crc32"
)

func encoderOption(name, kind string) bool {
	if kind == "v" {
		return listed(videoOptions, name)
	}
	return listed(audioOptions, name)
}

func validateOptions(tokens []string, scope optionScope, restricted bool) error {
	seen := map[string]bool{}
	devices := map[string]bool{}
	var filterDevice *string
	for i := 0; i < len(tokens); i++ {
		flag := tokens[i]
		body, ok := strings.CutPrefix(flag, "-")
		if !ok {
			return Invalid("Expected an FFmpeg option starting with '-'")
		}
		parts := strings.Split(body, ":")
		name := parts[0]
		var stream, track *string
		if len(parts) > 1 {
			stream = &parts[1]
		}
		if len(parts) > 2 {
			track = &parts[2]
		}
		if !matches(`^[a-z0-9_][a-z0-9_-]*$`, name) || (stream != nil && !listed("a v s d t", *stream)) ||
			(track != nil && !digits(*track)) || len(parts) > 3 {
			return Invalidf("Invalid FFmpeg option %s", flag)
		}
		positive := strings.TrimPrefix(name, "no")
		if listed(reservedOptions, name) || listed(reservedOptions, positive) {
			return Invalidf("%s is controlled by the package", flag)
		}
		var allowed bool
		switch scope {
		case scopeInput:
			allowed = listed(inputOptions, name) && stream == nil
		case scopeGlobal:
			allowed = listed(globalOptions, name) && stream == nil
		default:
			allowed = listed(videoOptions, name) || listed(audioOptions, name) || listed(otherOptions, name)
		}
		if restricted && (!allowed || !validStream(name, stream)) {
			return Invalidf("Unsupported FFmpeg option %s in this scope", flag)
		}
		if restricted && seen[flag] && !listed("streamid init_hw_device", name) {
			return Invalidf("Repeated option %s", flag)
		}
		seen[flag] = true
		if listed(switchOptions, name) || listed(switchOptions, positive) {
			continue
		}
		if i+1 >= len(tokens) {
			return Invalidf("%s requires a value", flag)
		}
		i++
		value := tokens[i]
		if strings.ContainsAny(value, "\n\r\x00") {
			return Invalidf("%s requires a single argument", flag)
		}
		if rest, ok := strings.CutPrefix(value, "-"); ok && !(rest != "" && (rest[0] == '.' || (rest[0] >= '0' && rest[0] <= '9'))) {
			return Invalidf("%s requires a single argument", flag)
		}
		if !restricted {
			continue
		}
		if !validValue(name, value, stream) {
			return Invalidf("Invalid value for %s", flag)
		}
		switch name {
		case "init_hw_device":
			_, device, _ := strings.Cut(value, "=")
			id := device
			if j := strings.IndexAny(device, "@:"); j >= 0 {
				id = device[:j]
			}
			if _, parent, ok := strings.Cut(device, "@"); (ok && !devices[parent]) || devices[id] {
				return Invalid("Duplicate or undefined hardware device")
			}
			devices[id] = true
		case "filter_hw_device":
			filterDevice = &value
		}
	}
	if filterDevice != nil && !devices[*filterDevice] {
		return Invalid("Filter hardware device has not been declared")
	}
	return nil
}

// dropOptions returns tokens without the option and value pairs for which drop reports true.
// A value never starts with a non-numeric -, so a flag can't be mistaken for one.
func dropOptions(tokens []string, drop func(flag, value string) bool) []string {
	var out []string
	for i := 0; i < len(tokens); i++ {
		if i+1 < len(tokens) && drop(tokens[i], tokens[i+1]) {
			i++
			continue
		}
		out = append(out, tokens[i])
	}
	return out
}

func digits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func positiveFloat(s string) bool {
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && finite(f) && f > 0
}

func bitrate(s string) bool {
	return matches(`^[0-9]+(?:\.[0-9]+[kKmMgG]|[kKmMgG])?$`, s) && positiveFloat(strings.TrimRight(s, "kKmMgG"))
}

func validStream(name string, stream *string) bool {
	if stream == nil {
		return true
	}
	if listed("avoid_negative_ts muxdelay muxpreload flush_packets video_track_timescale frag_duration min_frag_duration cluster_time_limit cluster_size_limit write_crc32 shortest f streamid", name) {
		return false
	}
	if listed("x264-params x265-params svtav1-params cpu-used deadline row-mt rc cq rc-lookahead spatial-aq temporal-aq aq-strength color_primaries color_trc colorspace color_range fpsmax", name) {
		return *stream == "v"
	}
	if listed("compression_level sample_fmt channel_layout strict", name) {
		return *stream == "a"
	}
	return true
}

func validValue(name, v string, stream *string) bool {
	switch name {
	case "filter_threads", "filter_complex_threads", "probesize", "thread_queue_size", "g", "keyint_min", "refs", "ar", "ac", "threads", "max_muxing_queue_size", "video_track_timescale", "frag_duration", "min_frag_duration", "cluster_time_limit", "cluster_size_limit":
		return digits(v) && strings.Trim(v, "0") != ""
	case "analyzeduration", "sc_threshold", "bf", "q", "cpu-used", "rc-lookahead", "aq-strength", "compression_level":
		return digits(v)
	case "ignore_loop", "row-mt", "spatial-aq", "temporal-aq", "flush_packets", "write_crc32":
		return listed("0 1", v)
	case "init_hw_device":
		return matches(`^(cuda|vaapi|qsv|vulkan|videotoolbox|d3d11va)=[A-Za-z][A-Za-z0-9_]*(?::(?:[0-9]+|/dev/dri/renderD[0-9]+)|@[A-Za-z][A-Za-z0-9_]*)?$`, v)
	case "filter_hw_device":
		return matches(`^[A-Za-z][A-Za-z0-9_]*$`, v)
	case "hwaccel":
		return listed("cuda vaapi qsv vulkan videotoolbox d3d11va dxva2", v)
	case "hwaccel_device":
		return matches(`^[A-Za-z0-9_/.:][A-Za-z0-9_/.:-]*$`, v)
	case "maxrate", "minrate", "bufsize", "fpsmax", "r":
		head, _, _ := strings.Cut(v, "/")
		return matches(`^[0-9]+(?:\.[0-9]+)?(?:[kKmMgG]|/[1-9][0-9]*)?$`, v) && positiveFloat(strings.TrimRight(head, "kKmMgG"))
	case "f":
		return stream == nil && listed("mp4 mov matroska webm mpegts mp3 adts ogg wav flac avi nut", v)
	case "fps_mode":
		return listed("passthrough cfr vfr auto", v)
	case "c":
		return stream != nil && *stream == "s" && matches(`^[a-zA-Z0-9_]+$`, v)
	case "streamid":
		return matches(`^[0-9]+:[0-9]+$`, v)
	case "x264-params", "x265-params", "svtav1-params":
		return validParams(name, v)
	case "deadline":
		return listed("best good realtime", v)
	case "rc":
		return listed("constqp vbr cbr", v)
	case "cq":
		f, err := strconv.ParseFloat(v, 64)
		return err == nil && f >= 0 && f <= 63
	case "color_primaries":
		return listed("bt709 bt470m bt470bg smpte170m smpte240m film bt2020 smpte428 smpte431 smpte432 unspecified", v)
	case "color_trc":
		return listed("bt709 gamma22 gamma28 smpte170m smpte240m linear iec61966-2-1 bt2020-10 bt2020-12 smpte2084 arib-std-b67 unspecified", v)
	case "colorspace":
		return listed("rgb bt709 bt470bg smpte170m smpte240m bt2020nc bt2020c unspecified", v)
	case "color_range":
		return listed("tv pc limited full unspecified", v)
	case "sample_fmt":
		return listed("u8 s16 s32 s64 flt dbl u8p s16p s32p s64p fltp dblp", v)
	case "channel_layout":
		return listed("mono stereo 2.1 3.0 4.0 quad 5.0 5.1 5.1(side) 7.1 7.1(wide)", v)
	case "bsf":
		if stream != nil && !listed("a v", *stream) {
			return false
		}
		for f := range strings.SplitSeq(v, ",") {
			if !listed("aac_adtstoasc h264_mp4toannexb hevc_mp4toannexb extract_extradata remove_extra vp9_superframe av1_frame_merge null", f) {
				return false
			}
		}
		return true
	case "avoid_negative_ts":
		return listed("auto disabled make_non_negative make_zero", v)
	case "muxdelay", "muxpreload":
		return matches(`^[0-9]+(?:\.[0-9]+)?$`, v)
	case "strict":
		return v == "experimental"
	}
	return matches(`^[A-Za-z0-9_.,+][A-Za-z0-9_.,+-]*$`, v)
}

func validParams(name, v string) bool {
	const common = "keyint min-keyint scenecut bframes b-adapt ref rc-lookahead aq-mode aq-strength qcomp psy-rd deblock vbv-maxrate vbv-bufsize vbv-init crf qp open-gop repeat-headers aud annexb weightp weightb"
	seen := map[string]bool{}
	for p := range strings.SplitSeq(v, ":") {
		key, value, ok := strings.Cut(p, "=")
		if !ok {
			return false
		}
		allowed := listed(common, key) || (name == "x265-params" && listed("pools frame-threads wpp sao rect amp rd ctu log-level", key))
		if name == "svtav1-params" {
			allowed = key == "lp"
		}
		f, err := strconv.ParseFloat(value, 64)
		if !allowed || seen[key] || !matches(`^-?[0-9]+(?:\.[0-9]+)?$`, value) || err != nil || !finite(f) {
			return false
		}
		seen[key] = true
	}
	return true
}
