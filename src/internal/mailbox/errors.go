package mailbox

import "errors"

var (
	// ErrNotFound reports that a referenced mailbox or mail does not exist.
	ErrNotFound = errors.New("mailbox: not found")
	// ErrValidation reports a rejected input (empty body, size cap, depth cap).
	ErrValidation = errors.New("mailbox: validation error")
)
