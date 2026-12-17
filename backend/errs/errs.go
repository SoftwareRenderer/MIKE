// Package errs holds the sentinel errors that cross package boundaries. A producer wraps one of these
// sentinels, and the transport maps it to an HTTP status in one place, `httputil.Fail()`, so a producer
// never chooses a status and a handler never compares error strings. Only a classification a caller acts
// on belongs here.
package errs

import (
	"context"
	"errors"
)

// ErrNotFound marks that the thing this request names does not exist. The transport answers 404, retries
// nothing and reports no fault. A producer wraps it with the entity name, so the message stays readable
// while IsNotFound still matches.
var ErrNotFound = errors.New("not found")

// IsNotFound reports whether err declares a missing thing at any wrap depth. A
// nil err never does.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// ErrConflict is the outcome where the thing exists and its state forbids this action. The caller caused
// it and can fix it, so the transport answers 409 with the producer's sentence. A handler that reads only
// `err != nil` answers 500 for a fault the person caused and can act on.
var ErrConflict = errors.New("conflict")

// IsConflict reports whether err declares a state clash.
func IsConflict(err error) bool {
	return errors.Is(err, ErrConflict)
}

// Conflict states a conflict in the words a person reads ("task already running"). The result classifies
// as ErrConflict at any wrap depth while keeping that sentence as its message, which is what lets a
// producer's sentinel be both a classification and the browser's text:
//
//	var ErrTaskAlreadyRunning = errs.Conflict("task already running")
func Conflict(message string) error {
	return &classifiedError{message: message, class: ErrConflict}
}

// ErrCanceled is spelled context.Canceled so a producer that already returns it
// (a client that went away, a shutdown that cancelled the work) classifies without
// changing what it returns. Cancellation is not a server fault: it is logged at
// debug and answered outside the 5xx class, so a closed browser tab is not a
// failure an operator must chase.
var ErrCanceled = context.Canceled

// IsCanceled reports whether the work stopped because it was cancelled.
func IsCanceled(err error) bool {
	return errors.Is(err, ErrCanceled)
}

// errOperation is the outcome where MIKE could not do what the request asked: a git subprocess failed,
// the store refused a read, a registry did not answer. It is a server fault, so the transport answers
// 500, and MIKE writes the browser's sentence itself: the cause carries git's stderr, a driver message and
// absolute host paths, which belong in the log. Unlike the sentinels above, which a producer wraps onto
// its own entity name, this one has one producer, `Operation()`, and one read, `IsOperation()`.
var errOperation = errors.New("operation failed")

// IsOperation reports whether err declares a server fault.
func IsOperation(err error) bool {
	return errors.Is(err, errOperation)
}

// Operation states a server fault in the words the caller may see: "<operation>
// failed". The cause is kept for the log and is never the response body:
//
//	return errs.Operation("git log", err)   // browser: "git log failed" — log: git's stderr
//
// The cause is not unwrapped: an operation that failed because a lookup found
// nothing still failed, and answering 404 would report a broken repository as "no
// such task".
func Operation(operation string, cause error) error {
	return &classifiedError{message: operation + " failed", class: errOperation, cause: cause}
}

// OperationNaming states a server fault and names the reason to the caller too, for the faults a person
// can only act on once they read what the subprocess said — a branch another checkout holds has to be
// released by them. `Operation()` is the rule for a fault the caller can do nothing with, and keeps the
// reason in the log alone.
func OperationNaming(operation, reason string, cause error) error {
	return &classifiedError{message: operation + " failed: " + reason, class: errOperation, cause: cause}
}

// Cause returns what `Operation()` wrapped, or nil when err carries no cause. A
// transport logs this; a handler must not answer with it.
func Cause(err error) error {
	if c, ok := errors.AsType[*classifiedError](err); ok {
		return c.cause
	}
	return nil
}

// classifiedError carries one classification and the sentence the caller sees, and
// keeps them apart: errors.Is matches the class, Error returns the message.
type classifiedError struct {
	message string
	class   error
	cause   error
}

func (c *classifiedError) Error() string { return c.message }
func (c *classifiedError) Unwrap() error { return c.class }

// Message returns the sentence a classified error carries for the caller, or ""
// when err is not one of this package's classified errors. A transport answers
// with this rather than err.Error(): a wrapped chain ("start task: open
// /home/x/.git/index.lock: file exists") carries paths and driver text that belong
// in the log, not the browser.
func Message(err error) string {
	if c, ok := errors.AsType[*classifiedError](err); ok {
		return c.message
	}
	return ""
}
