# Changelog

<a name="unreleased"></a>

## Unreleased

## 0.1.0-beta.4 - 2026-12-27

- Support Laravel Go 0.6 and 0.7. The module still accepts Laravel Go 0.4 and 0.5.

## 0.1.0-beta.3 - 2026-12-22

- Require Laravel Go 0.4 or later, and support Laravel Go 0.5.
- Accept `model.FromRoute[Lesson]` in `ModelPlayback` on Laravel Go 0.4 and later. The route parameter is optional, as it is for `model.FromRoute`, so `ffmpeg.ModelPlayback(model.FromRoute[Lesson])` reads `{lesson}`. A custom loader takes `parameter ...string`.

## 0.1.0-beta.2 - 2026-12-12

- Add `Output.Subtitle` to set the subtitle codec (`-c:s`).
- Add `Output.PixelFormat` and `Track.PixelFormat` to set the video pixel format (`-pix_fmt`), replacing the `yuv420p` default of libx264.
- Add `Output.AudioChannels` to set the channel count of every audio track (`-ac`).
- Add `Output.FastStart` to move the index of an MP4, M4V, M4A, MOV or 3GP file to its start (`-movflags +faststart`). Other destinations are rejected.
- Add `Output.KeyframeInterval` and `Track.KeyframeInterval` for a fixed keyframe interval (`-g`, `-keyint_min` and `-sc_threshold 0`). DASH representations reject keyframe interval settings.
- Add `Media.HardwareDecoding` and `NewHardwareDecoding` to decode an input with a hardware accelerator (`-hwaccel`, `-hwaccel_device` and `-hwaccel_output_format`).
- Add `Output.HardwareDevice` and `NewHardwareDevice` to declare hardware devices (`-init_hw_device`) and the filter graph's device (`-filter_hw_device`).
- Keep live HLS sessions running when a poll or an `OnPublish` callback falls behind FFmpeg. Before, a delay longer than the window failed the session with a sequence gap error.

## 0.1.0-beta.1 - 2026-12-12

- Add `NewEngine` and `Engine.Open`, `OpenURL`, `DownloadURL`, `OpenRTSP`, `OpenSequence`, `OpenUpload` and `LiveSource` to open local files, URLs, cameras, image sequences and request uploads.
- Add `Media.Probe`, `ProbeQuery` and `ProbeCached` to read stream metadata, with an application-owned `ProbeCache`.
- Add `Media.Export` to set codecs, map tracks, attach art, apply filters and write multiple outputs, with `Inspect` to read the arguments first.
- Add `Frame`, `Frames`, `Storyboard`, `Still`, `Gif`, `Speed`, `MixAudio`, `BackgroundMusic`, `Waveform`, `WaveformPeaks`, `NormalizeLoudness`, `VolumeDetect`, `Concat` and `ConcatTranscoded`.
- Add `HLS`, `DASH`, `LiveHLS`, `MergeHLS` and `OpenPresentation` to package, combine and inventory adaptive streams, with AES key rotation and private key storage.
- Add `Engine.OnProgress`, `CancelWhen`, `WithDeadline`, `Record` and `Doctor`.
- Add `New` to install the package in a Laravel Go application, with the `ffmpeg:doctor` command and `FFMPEG_*` environment configuration.
- Add `From(ctx)` to export between Laravel disks with `FromDisk`, `FromDefault`, `OpenDisk` and `OpenDefault`, and to run or queue an `ExportPlan` or `CompositionPlan`. `MediaService.Result` reads a queued job's receipt.
- Add `NewParallelHLS` to encode HLS variants as a Laravel batch and finalize a versioned master.
- Add `PlaybackRoutes`, `ModelPlayback`, `StaticPlayback` and `PlaybackURL` to serve signed HLS playback from Laravel storage.
- Accept a nil configure function in `MediaService.NormalizeLoudness`, `WaveformPeaks` and `Storyboard` to keep their defaults.
- Add `Overlay.ScaledTo` to scale a composition watermark, with `0` keeping the aspect ratio.
