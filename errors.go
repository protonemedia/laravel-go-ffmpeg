package ffmpeg

import (
	"errors"
	"fmt"
	"strings"
)

// Kind classifies an [Error].
type Kind int

// The kinds of [Error] that media operations return, from validation through publication.
const (
	// ErrInvalid is a rejected setting, option, path or input, or an encoded output that
	// failed validation. The message describes the problem.
	ErrInvalid Kind = iota + 1
	// ErrIO is a filesystem or process I/O failure, including a binary that can't be launched.
	ErrIO
	// ErrJSON is JSON that can't be parsed or written, such as FFprobe output or a stored inventory.
	ErrJSON
	// ErrProcess is FFmpeg or FFprobe exiting with a nonzero status.
	ErrProcess
	// ErrTimeout is an expired time limit. Error.Limit names it: process, idle or operation.
	ErrTimeout
	// ErrInterrupted is a signal that terminated FFmpeg or FFprobe.
	ErrInterrupted
	// ErrCancelled is a cancellation check, such as Engine.CancelWhen, that requested a stop.
	ErrCancelled
	// ErrPublication is a failed publication after earlier outputs reached their destinations.
	ErrPublication
	// ErrProgress is a malformed FFmpeg -progress record.
	ErrProgress
	// ErrOutputLimit is a process that wrote more than Config.MaxOutputBytes to standard output.
	ErrOutputLimit
	// ErrVersion is a binary that doesn't report release 9.0 or later, or FFmpeg and
	// FFprobe binaries that report different releases.
	ErrVersion
)

// Error is the error that media operations return. Compare its kind with errors.Is,
// as in errors.Is(err, ffmpeg.ErrCancelled).
type Error struct {
	// Kind classifies the error.
	Kind Kind
	// Message describes an ErrInvalid or ErrVersion error.
	Message string
	// Tool is the file name of the binary that failed or was interrupted, such as ffmpeg.
	Tool string
	// Code is the exit status of a failed process, or nil when the platform reports none.
	Code *int
	// Diagnostics holds the last 64 KiB of a failed process's standard error, redacted
	// when Config.RedactCredentials is on.
	Diagnostics string
	// Limit names an expired time limit: process, idle or operation.
	Limit string
	// Signal is the number of the signal that terminated the process.
	Signal int
	// Published lists the destinations written before a publication failed. They stay in place.
	Published []string
	// Phase is the phase of the pass that wrote a malformed progress record.
	Phase ProgressPhase
	// Bytes is the standard output limit that a process exceeded.
	Bytes int
	// Err is the underlying error of an ErrIO, ErrJSON or ErrPublication error.
	Err error
}

// Invalid returns an ErrInvalid error with this message.
func Invalid(message string) *Error {
	return &Error{Kind: ErrInvalid, Message: message}
}

// Invalidf returns an ErrInvalid error with a formatted message.
func Invalidf(format string, args ...any) *Error {
	return Invalid(fmt.Sprintf(format, args...))
}

func ioError(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	return &Error{Kind: ErrIO, Err: err}
}

// Error returns the message, worded as Laravel Rust words the same error.
func (e *Error) Error() string {
	switch e.Kind {
	case ErrInvalid:
		return e.Message
	case ErrIO:
		return e.Err.Error()
	case ErrJSON:
		return "Invalid media JSON: " + e.Err.Error()
	case ErrProcess:
		code := "None"
		if e.Code != nil {
			code = fmt.Sprintf("Some(%d)", *e.Code)
		}
		return fmt.Sprintf("%s failed (%s): %s", e.Tool, code, e.Diagnostics)
	case ErrTimeout:
		return fmt.Sprintf("The media operation exceeded its %s timeout", e.Limit)
	case ErrInterrupted:
		return fmt.Sprintf("%s was interrupted by signal %d", e.Tool, e.Signal)
	case ErrCancelled:
		return "The media operation was cancelled"
	case ErrPublication:
		return fmt.Sprintf("Publication failed after writing [%s]: %v", strings.Join(e.Published, ", "), e.Err)
	case ErrProgress:
		return fmt.Sprintf("Invalid FFmpeg progress record during %s: %s", e.Phase, e.Message)
	case ErrOutputLimit:
		return fmt.Sprintf("Process output exceeded the configured limit of %d bytes", e.Bytes)
	case ErrVersion:
		return "Binary version check failed: " + e.Message
	}
	return "unknown media error"
}

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// Is reports whether target is this error's Kind, so errors.Is(err, ffmpeg.ErrTimeout) works.
func (e *Error) Is(target error) bool {
	k, ok := target.(Kind)
	return ok && k == e.Kind
}

// Error returns the kind's name, so a Kind can be the target of errors.Is.
func (k Kind) Error() string {
	return [...]string{"unknown", "invalid", "io", "json", "process", "timeout", "interrupted",
		"cancelled", "publication", "progress", "output limit", "version"}[min(int(k), 11)]
}
