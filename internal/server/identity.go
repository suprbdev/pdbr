package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/suprbdev/pdbcore/auth"
	"github.com/suprbdev/pdbcore/pgexec"
)

// Identity is who a request runs as: the database role and the claims
// exposed to row-level security.
type Identity struct {
	// Claims are the verified claims of the credentials.
	Claims map[string]any
	// Role is the database role, "" when requests run as the connection
	// role.
	Role string

	authenticated bool
}

// Authenticated reports whether the identity comes from Authenticate, so
// that an empty Role is what the configuration asks for.
func (id Identity) Authenticated() bool { return id.authenticated }

type identityKey struct{}

// IdentityFrom returns the request identity set by the auth middleware.
func IdentityFrom(ctx context.Context) Identity {
	id, _ := ctx.Value(identityKey{}).(Identity)
	return id
}

// AuthError is the refusal of a request's credentials.
type AuthError struct {
	// Status is the HTTP status to answer with: 401 or 403.
	Status int
	// Code is the problem's code: auth_required, invalid_token or
	// role_not_allowed.
	Code string
	// Challenge is the value of the response's WWW-Authenticate header.
	Challenge string

	err error
}

func (e *AuthError) Error() string { return e.err.Error() }

// Unwrap returns the authenticator's error, which wraps one of
// auth.ErrAuthRequired, auth.ErrInvalidToken and auth.ErrRoleNotAllowed.
func (e *AuthError) Unwrap() error { return e.err }

// invalidRoleError refuses a role that is not a valid name for one.
type invalidRoleError struct{ role string }

func (e *invalidRoleError) Error() string { return fmt.Sprintf("role %q is not allowed", e.role) }
func (e *invalidRoleError) Unwrap() error { return auth.ErrRoleNotAllowed }

// Authenticate verifies the credentials of r and returns its identity, or
// an *AuthError when they are refused or name a role that can never be
// assumed.
func Authenticate(authn *auth.Authenticator, r *http.Request) (Identity, error) {
	claims, role, err := authn.Authenticate(r)
	if err == nil && role != "" && !pgexec.ValidRole(role) {
		err = &invalidRoleError{role: role}
	}
	if err == nil {
		return Identity{Claims: claims, Role: role, authenticated: true}, nil
	}
	status, code := http.StatusUnauthorized, CodeInvalidToken
	switch {
	case errors.Is(err, auth.ErrRoleNotAllowed):
		status, code = http.StatusForbidden, CodeRoleNotAllowed
	case errors.Is(err, auth.ErrAuthRequired):
		code = CodeAuthRequired
	}
	return Identity{}, &AuthError{Status: status, Code: code, Challenge: auth.Challenge(err), err: err}
}

// WriteAuthError answers a request that Authenticate refused with err, as
// the API does: the status, the WWW-Authenticate challenge and a
// problem+json body. Any error but an *AuthError is answered with 500 and
// its message left out.
func WriteAuthError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *AuthError
	if !errors.As(err, &ae) {
		WriteProblem(w, r, http.StatusInternalServerError, CodeInternal, "internal error")
		return
	}
	if ae.Challenge != "" {
		w.Header().Set("WWW-Authenticate", ae.Challenge)
	}
	WriteProblem(w, r, ae.Status, ae.Code, ae.Error())
}
