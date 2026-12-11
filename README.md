# FFmpeg for Laravel Go

> [!IMPORTANT]
> **FFmpeg for Laravel Go is in beta.** Its public API may change before the first stable release.

Encode video, process audio, and publish adaptive streams in a Laravel Go application. You may export between Laravel disks, dispatch a conversion to a worker, or process local files with the synchronous media API.

- [Read the documentation](https://protone.media/open-source-docs/laravel-ffmpeg)
- [Installation](#installation)
- [Probe and Encode](#probe-and-encode)
- [Adaptive Streaming](#adaptive-streaming)
- [Laravel Applications](#laravel-applications)
- [Runtime and Verification](#runtime-and-verification)

<a name="documentation"></a>

## Documentation

The [guide](https://protone.media/open-source-docs/laravel-ffmpeg) walks through encoding, queuing conversions, and serving protected streams. Select the **Laravel Go** tab for Go examples.

For the PHP package, see [protonemedia/laravel-ffmpeg](https://github.com/protonemedia/laravel-ffmpeg).

To serve the guide locally, use Node 24 and pnpm 11.5.0.

```sh
pnpm install --frozen-lockfile
pnpm docs:dev
```

Run `pnpm docs:build` to generate the static site under `docs/dist/open-source-docs/laravel-ffmpeg/`.

<a name="installation"></a>

## Installation

Install Go 1.27 or later and matching FFmpeg and FFprobe releases, version 9.0 or later. Then add the beta to your application.

```sh
go get github.com/protonemedia/laravel-go-ffmpeg@v0.1.0-beta.1
```

The module requires Laravel Go 0.3. Add the package to `bootstrap/app.go` before you run `go mod tidy`, because `go mod tidy` removes a module that no code imports.

<a name="probe-and-encode"></a>

## Probe and Encode

Open a local video, read its duration, and encode H.264 video with AAC audio. For exports between Laravel storage disks, see the [encoding guide](https://protone.media/open-source-docs/laravel-ffmpeg/working-with-media/encode-and-copy).

```go
package main

import (
	"fmt"
	"log"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
)

func main() {
	media := ffmpeg.NewEngine().Open("uploads/lesson.mp4")

	metadata, err := media.Probe()
	if err != nil {
		log.Fatal(err)
	}
	if duration, ok := metadata.Duration(); ok {
		fmt.Println("Duration in seconds:", duration)
	}

	result, err := media.Export().
		Video("libx264").
		Preset("fast").
		CRF(23).
		Width(640).
		Audio("aac").
		Save("exports/lesson.mp4")
	if err != nil {
		log.Fatal(err)
	}

	for _, file := range result.Files {
		fmt.Println(file)
	}
}
```

The `Inspect` method returns the export arguments without opening the input. Use `ProbeQuery` to select streams, frames, packets, and fields and to bound the query by bytes, time, or packet count. For reusable probe results, pass an application-owned `ProbeCache` and a version key that changes with the input bytes to `ProbeCached`.

Specialized transforms also provide the `Inspect` and `InspectFor` methods. They return the ordered passes with placeholders for temporary paths and values that FFmpeg measures during execution.

| Task | Entry point |
| --- | --- |
| Open a file, HTTP(S) URL or RTSP camera | `Engine.Open`, `OpenURL`, `DownloadURL`, `OpenRTSP` |
| Build a video from a numbered image sequence | `OpenSequence(pattern, count, rate, start)` |
| Set codecs, map tracks, attach art, apply filters or write multiple outputs | `Media.Export` |
| Extract a thumbnail, frames or a WebVTT storyboard | `Frame`, `Frames`, `Storyboard` |
| Make a still video or a GIF, or change playback speed | `Still`, `Gif`, `Speed` |
| Mix or analyze audio | `MixAudio`, `BackgroundMusic`, `Waveform`, `WaveformPeaks`, `NormalizeLoudness`, `VolumeDetect` |
| Join compatible clips or normalize and re-encode them | `Concat`, `ConcatTranscoded` |
| Package streams | `HLS`, `DASH`, `LiveHLS`, `MergeHLS` |

For Laravel request uploads, pass the framework's `*web.Upload` to `Engine.OpenUpload`. For files on Laravel disks, `MediaService.OpenDefault` stages a file from the app's default disk and `MediaService.OpenSequence` stages a specific numbered range from a named disk. Disk staging accepts standalone media. Use `Engine.Open` when a local manifest needs its adjacent files.

For authenticated HTTP downloads, pass headers to `DownloadURL`. It streams into a private file and disables redirects. Direct HTTP and RTSP sources pass a protocol allowlist to the binary. Choose input URLs and raw FFmpeg expressions in trusted application code.

<a name="adaptive-streaming"></a>

## Adaptive Streaming

Assign a name and a bitrate in bits per second to each HLS variant. Store the resulting inventory to serve signed playback requests.

```go
package main

import (
	"fmt"
	"log"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
)

func main() {
	media := ffmpeg.NewEngine().Open("uploads/lesson.mp4")
	master := "private/lesson/master.m3u8"

	_, err := media.HLS(4).
		Variant(ffmpeg.NewHLSVariant("small", 800_000).Resize(640, 360)).
		Variant(ffmpeg.NewHLSVariant("large", 2_400_000).Resize(1280, 720)).
		Encrypt(ffmpeg.RotateKeysEvery(6)).
		Save(master)
	if err != nil {
		log.Fatal(err)
	}

	presentation, err := ffmpeg.OpenPresentation(master)
	if err != nil {
		log.Fatal(err)
	}
	inventory, err := presentation.Inventory()
	if err != nil {
		log.Fatal(err)
	}

	// Keep this inventory in trusted application storage for protected playback.
	fmt.Println("Inventory size in bytes:", len(inventory))
}
```

In this example the playlist, segments and AES keys all live in a private directory. Use `SaveWithPrivateKeys` and a key URL resolver to keep keys on a separate private filesystem when distributing the media files elsewhere.

HLS publishes its child artifacts under a fresh directory before replacing the entry playlist. DASH can share its fMP4 segments with an HLS playlist. For a live source, use `engine.LiveSource(url)` and then `LiveHLS(segmentSeconds, window)`. The live export supports retries, cancellation and status callbacks.

<a name="laravel-applications"></a>

## Laravel Applications

Install the package in your application's `bootstrap/app.go`.

```go
package bootstrap

import (
	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{ffmpeg.New()},
	}
}
```

Start a disk export with the `FromDefault` or `FromDisk` method of `ffmpeg.From(ctx)` in a Laravel handler, command, or job. Call `Run` to publish immediately or `Queue` to dispatch the export.

```go
package lessons

import (
	"context"

	ffmpeg "github.com/protonemedia/laravel-go-ffmpeg"
	"go.laravel.com/queue"
)

func QueueLesson(ctx context.Context) (queue.JobID, error) {
	export, err := ffmpeg.From(ctx).FromDisk("uploads", "lessons/original.mp4").
		Encode(func(o *ffmpeg.Output) *ffmpeg.Output {
			return o.Video("libx264").Width(640).CRF(23).Audio("aac")
		}).
		ToDisk("media", "lessons/encoded.mp4")
	if err != nil {
		return "", err
	}

	return export.Queue(ctx)
}
```

Queued workers need the configured binaries, the same Laravel application key, writable temporary space, and access to the named input, output and results disks. `MediaService.Result` reads a job's durable receipt. Set `FFMPEG_QUEUE_TRIES`, `FFMPEG_QUEUE_BACKOFF` and `FFMPEG_QUEUE_TIMEOUT` to override the worker policy. The default worker timeout gives the encoder 30 seconds to clean up after its process deadline.

For queued mixes, speed changes, loudness normalization and joins, pass a `TransformOperation` with a recipe such as `NewSpeedTransform(1.5)` to `ExportPlanFor`. For multiple inputs, filter graphs and multiple output disks, build a `CompositionPlan` and pass it to `MediaService.Compose` or `MediaService.QueueComposition`. A `*DiskPublicationError` carries the files already transferred when a later destination fails.

For distributed HLS, `NewParallelHLS` groups variants that share renditions, dispatches them as a Laravel batch, and finalizes a versioned master. Workers need a shared cache that supports locks as well as a shared batch repository with the queue tables. Use a private results disk, and set a key disk for encryption keys when it should be a different private disk.

`PlaybackRoutes` registers signed GET and HEAD routes. Implement `PlaybackModel` on a model and pass `ffmpeg.ModelPlayback(model.FromRoute[models.Lesson], "lesson")` to load it once and check its playback policy on every request. Use `StaticPlayback` or your own resolver function for custom authorization and inventory resolution. Direct and queued HLS plans return a `*DiskInventory` in the result's `Playback` field. Pass it to `PlaybackInventoryFromDisk` to serve the presentation from Laravel storage. Child URLs for playlists, segments, and keys inherit the entry URL's expiration.

<a name="runtime-and-verification"></a>

## Runtime and Verification

Set `FFMPEG_BINARIES` and `FFPROBE_BINARIES` to executable paths when your application or worker has a different PATH. `FFMPEG_TEMPORARY_FILES_ROOT` selects an existing writable staging directory. Diagnostics leave out URL credentials and sensitive query values unless you set `FFMPEG_REDACT_CREDENTIALS=false`. Run the registered `ffmpeg:doctor` console command or call `Engine.Doctor` to inspect installed codecs, filters, formats and protocols.

`Engine.OnProgress` receives the phase and pass number, with a percentage and remaining-time estimate when the output duration is known. `CancelWhen` stops a running process, and `WithDeadline` caps the whole operation, including multiple subprocesses. `Engine.Record` returns the subprocess summaries of an operation. Per-file publication uses a temporary file on the destination filesystem followed by a rename. A multi-file export can return an `*ffmpeg.Error` of kind `ErrPublication` with the paths already written.

Run the tests from the repository root with both binaries on PATH.

```sh
go test -race ./...
(cd examples/docs && go test ./...)
(cd examples/smoke && go test ./...)
```

The tests generate short media fixtures, run the binaries, and inspect the resulting files and manifests. The `examples/docs` module compiles every Laravel Go example in the guide. The `examples/smoke` module builds a minimal application, runs its server and a queue worker, and checks uploads, disk exports, a watermark, queued jobs, signed HLS playback and parallel HLS over HTTP.
