package pdbr

import (
	"context"
	"time"

	"github.com/suprbdev/pdbcore/tune"
)

// TuneOptions are the inputs of [App.Tune] that cannot be detected.
type TuneOptions struct {
	// Goal is what the suggestions aim for; "" is tune.Balanced.
	Goal tune.Goal
	// DBCPUs is the database server's CPU count, 0 when unknown.
	DBCPUs int
	// Replicas is the number of pdbr instances sharing the database, 0 when
	// unknown.
	Replicas int
}

// Tune suggests values for the settings that depend on where pdbr runs and
// what it is for: database.max_conns, GOMAXPROCS, GOGC, GOMEMLIMIT and jit.
// It reads the cgroup limits and environment of the current process, so call
// it in the process or container that serves, and the database's connection
// limits and settings over one connection of the pool. When the database
// cannot be read, the report says so and the suggestions rest on the rest.
//
// Tune changes nothing, neither in the process nor in the database.
func (a *App) Tune(ctx context.Context, o TuneOptions) *tune.Report {
	in := tune.Input{
		Goal:             o.Goal,
		Host:             tune.DetectHost(),
		DBCPUs:           o.DBCPUs,
		Replicas:         o.Replicas,
		MaxConns:         int(a.Config.Database.MaxConns),
		MetricsNamespace: "pdbr",
	}
	var readErr error
	if readErr = a.Connect(ctx); readErr == nil {
		timeout := a.Config.Database.ConnectTimeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		dctx, cancel := context.WithTimeout(ctx, timeout)
		s, err := tune.DetectServer(dctx, a.pool)
		cancel()
		if readErr = err; err == nil {
			in.Server = &s
		}
	}
	r := tune.Suggest(in)
	if readErr != nil {
		r.Warn("the database could not be read (%v): its connection limits and jit are not taken into account", readErr)
	}
	return r
}
