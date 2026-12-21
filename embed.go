package pdbr

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/suprbdev/pdbcore/auth"
	"github.com/suprbdev/pdbcore/pgexec"

	"github.com/suprbdev/pdbr/internal/server"
)

// Types of the routes an embedder serves next to App.Handler (see
// [App.Authenticate] and [App.RunAs]).
type (
	Identity  = server.Identity
	AuthError = server.AuthError
	Querier   = pgexec.Querier
)

// ErrNotConnected is returned by [App.RunAs] before Handler, Serve or
// Connect has opened the connection pool.
var ErrNotConnected = errors.New("pdbr: the app is not connected")

// ErrNoRole is returned by [App.RunAs] for an [Identity] without a role that
// [App.Authenticate] did not return: it would run as the connection role,
// which usually bypasses row-level security.
var ErrNoRole = errors.New("pdbr: the identity has no role")

// authenticator returns the App's request authenticator, built on first use
// from the auth and roles sections; an unreadable secret file or an
// incomplete mode is an error.
func (a *App) authenticator() (*auth.Authenticator, error) {
	a.authnOnce.Do(func() { a.authn, a.authnErr = a.newAuthenticator() })
	return a.authn, a.authnErr
}

// Authenticate verifies the credentials of r as the API does and returns
// the identity it would run as. Refused credentials are an [*AuthError],
// which [WriteAuthError] answers with. It needs no prior Handler or Serve
// call.
func (a *App) Authenticate(r *http.Request) (Identity, error) {
	authn, err := a.authenticator()
	if err != nil {
		return Identity{}, err
	}
	return server.Authenticate(authn, r)
}

// WriteAuthError answers the request r that [App.Authenticate] refused with
// err, as the API does: the status, the WWW-Authenticate challenge and a
// problem+json body. An error other than an [*AuthError] is answered with
// 500 and its message left out.
func WriteAuthError(w http.ResponseWriter, r *http.Request, err error) {
	server.WriteAuthError(w, r, err)
}

// RunAs calls fn in a transaction that runs as id: its role and its claims
// are applied as for an API request, which [App.Pool] does not do. The
// transaction commits unless fn returns an error, which RunAs returns
// unchanged. It has the isolation of transactions.isolation and runs again,
// up to transactions.max_retries times, after a serialization failure or
// deadlock, so fn may be called more than once. Read-only mode does not
// apply to it.
//
// id is usually the result of [App.Authenticate]; for one the caller fills
// in, roles.allowed is not checked.
func (a *App) RunAs(ctx context.Context, id Identity, fn func(q Querier) error) error {
	if a.pool == nil {
		return ErrNotConnected
	}
	if id.Role == "" && !id.Authenticated() && a.Config.Roles.Switch {
		return ErrNoRole
	}
	iso, err := pgexec.ParseIsolation(a.Config.TX.Isolation)
	if err != nil {
		return fmt.Errorf("transactions.isolation: %w", err)
	}
	return pgexec.RunTx(ctx, a.pool, pgexec.TxOptions{
		Isolation:  iso,
		MaxRetries: a.Config.TX.MaxRetries,
		RLS:        true,
		Log:        a.Log,
	}, pgexec.Identity{
		Role:              id.Role,
		Claims:            id.Claims,
		ClaimsPrefix:      a.Config.Claims.Prefix,
		ClaimsJSONSetting: a.Config.Claims.JSONSetting,
	}, fn)
}
