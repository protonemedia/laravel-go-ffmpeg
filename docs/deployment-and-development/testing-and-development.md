# Testing and Development

The package tests generate media fixtures and inspect the files FFmpeg produces. Run the suite for your language from the package directory.

::: code-group

```bash [Laravel PHP]
.agents/setup
FFMPEG_9_FFPROBE=/opt/ffmpeg-9.0.2/bin/ffprobe vendor/bin/phpunit --order-by random \
    --display-deprecations --display-phpunit-deprecations \
    --fail-on-deprecation --fail-on-phpunit-deprecation
```

```bash [Laravel Rust]
cargo test --locked --offline --all-features
cargo test --locked --offline --no-default-features
```

```bash [Laravel Go]
go test -race ./...
(cd examples/docs && go test ./...)
```

:::

| Suite | Environment |
| --- | --- |
| Laravel PHP | Set `FFMPEG_9_FFPROBE` to FFprobe 9.0 or later with its matching `ffmpeg` beside it. PHPUnit skips the real-media tests without this setting. Font tests require `/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf`. CI tests PHP 8.4, 8.5, and 8.6 on Ubuntu 26.04 with the lowest and current stable dependencies. |
| Laravel Rust | Put matching `ffmpeg` and `ffprobe` binaries on `PATH`. On a new machine, run `cargo fetch --locked` before using `--offline`. The all-feature suite exercises disk transfers and SQLite queue workers, and compiles every Rust example in this guide. The standalone suite covers media processing without the Laravel feature. CI runs both suites with FFmpeg 9.0.2 on Ubuntu 26.04, on stable Rust and the minimum Rust version, 1.99, and against the lowest and newest laravel-rust 0.3 releases. It also checks formatting, Clippy lints, the API documentation, the packaged crate, and security advisories. |
| Laravel Go | Put matching `ffmpeg` and `ffprobe` binaries on `PATH`. The module's tests exercise disk transfers, signed playback, and parallel HLS on SQLite queue workers. The `examples/docs` module compiles every Go example in this guide. CI runs both with FFmpeg 9.0.2 on Ubuntu 26.04, against go.laravel.com 0.3.0 and the newest release. It also checks formatting, `go vet`, staticcheck, the module archive, and known vulnerabilities with govulncheck. |

See [Finding and Verifying the Executables](/installation#find-and-verify-the-executables) to check the binaries available to your test process.
