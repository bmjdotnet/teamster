package subscribe

import (
	"context"
	"errors"
)

// Identity is what a credential proves. Session is the only routing key and it
// comes from here, never from the request body. Generation is the principal: an
// opaque, monotonically increasing issuance number from the authenticator, never
// from the client.
type Identity struct {
	Session    string
	Generation uint64
}

var (
	ErrUnauthenticated = errors.New("subscribe: invalid credential")
)

// Authenticator turns a bearer value into an Identity.
//
// The only implementation is Credentials. Roster bearer tokens are deliberately
// not accepted: they never expire and registerPeer used to return the raw value
// to the model, so every one ever minted sits in a session transcript on disk.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Identity, error)
}
