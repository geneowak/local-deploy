package deploy

import "errors"

// Error kinds. Commands mark the errors they return with a kind, which errors.Is matches,
// so that callers can tell failures apart, for example to choose an exit code. Marking
// does not change the error's message.
var (
	// ErrPreflight marks a check that failed before anything changed: project files, the
	// site's identity and ports, required env keys, or the host's readiness.
	ErrPreflight = errors.New("pre-flight check failed")
	// ErrRelease marks a release that failed to start, run its release command or become
	// healthy. It was undone: the live release kept serving.
	ErrRelease = errors.New("the release failed; the live release is unchanged")
	// ErrPolicy marks a command that a rule refused, such as the driver's rollback policy.
	// Declined confirmations are ui.ErrAborted and ui.ErrNotInteractive instead.
	ErrPolicy = errors.New("refused")
)

// kindError is err marked with kind.
type kindError struct{ err, kind error }

func (e kindError) Error() string   { return e.err.Error() }
func (e kindError) Unwrap() []error { return []error{e.err, e.kind} }

// mark returns err marked with kind; nil stays nil.
func mark(kind, err error) error {
	if err == nil {
		return nil
	}
	return kindError{err: err, kind: kind}
}

// Refused marks err as a refusal (ErrPolicy). Callers outside this package use it for
// their own rules, such as what may run in CI.
func Refused(err error) error { return mark(ErrPolicy, err) }
