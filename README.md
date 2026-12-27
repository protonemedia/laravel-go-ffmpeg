# FFmpeg for Laravel Go

> [!IMPORTANT]
> **FFmpeg for Laravel Go is in beta.** Its public API may change before the first stable release.

Encode video, process audio, and publish adaptive streams in a Laravel Go application. You may export between Laravel disks, dispatch a conversion to a worker, or process local files with the synchronous media API.

## Documentation

The [documentation](https://protone.media/open-source-docs/laravel-ffmpeg) covers encoding, transforms, streaming, queued exports, and testing your application. Each example has a **Laravel Go** tab, next to tabs for [Laravel FFmpeg](https://github.com/protonemedia/laravel-ffmpeg) on Laravel PHP and [FFmpeg for Laravel Rust](https://github.com/protonemedia/laravel-rust-ffmpeg).

## Installation

Install Go 1.27 or later and matching FFmpeg and FFprobe releases, version 9.0 or later. The module works with Laravel Go 0.4 through 0.7. Add the beta to your application:

```sh
go get github.com/protonemedia/laravel-go-ffmpeg@v0.1.0-beta.4
```

## Contributing and Security

See [CONTRIBUTING](CONTRIBUTING.md) and [CHANGELOG](CHANGELOG.md). Report security issues as described in [SECURITY](SECURITY.md).

## License

The [MIT license](LICENSE.md).
