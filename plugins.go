package pdbr

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/suprbdev/pdbcore/confx"
	"github.com/suprbdev/pdbcore/plugin/loader"

	"github.com/suprbdev/pdbr/internal/config"
	"github.com/suprbdev/pdbr/internal/exec"
	"github.com/suprbdev/pdbr/internal/inflect"
	"github.com/suprbdev/pdbr/internal/plugins/smartcomments"
)

// readPlugins reads and checks the plugins of plugins.load, and with them
// the names in plugins.disabled. No plugin code runs.
func readPlugins(cfg config.Config) (*loader.Plugins, error) {
	loading := cfg.Plugins.PluginLoading
	if len(loading.Load) == 0 {
		return &loader.Plugins{}, nil
	}
	if err := confx.InvalidConfig(confx.ValidatePluginLoading(loading)); err != nil {
		return nil, err
	}
	p, err := loader.Read(loading, cfg.Plugins.Disabled, loader.Product{
		Name:          "pdbr",
		Kinds:         inflect.Kinds,
		Builtins:      config.BuiltinPlugins,
		SmartComments: !cfg.DisabledPlugins()[smartcomments.Name],
		Claims:        cfg.Claims,
	})
	if err != nil {
		return nil, err
	}
	known := slices.Concat(config.BuiltinPlugins, p.Names())
	return p, confx.InvalidConfig(confx.ValidatePluginNames(cfg.Plugins.Disabled, known))
}

// LoadedPlugins describes the plugins of plugins.load, or says what is wrong
// with them. It runs no plugin code.
func (a *App) LoadedPlugins() ([]LoadedPlugin, error) {
	if a.pluginsErr != nil {
		return nil, a.pluginsErr
	}
	return a.plugins.List(), nil
}

// runningPlugins returns the loaded plugins, started on first use.
func (a *App) runningPlugins(ctx context.Context) (*loader.Set, error) {
	if s := a.pluginSet.Load(); s != nil {
		return s, nil
	}
	a.pluginMu.Lock()
	defer a.pluginMu.Unlock()
	if s := a.pluginSet.Load(); s != nil {
		return s, nil
	}
	if a.pluginsErr != nil {
		return nil, a.pluginsErr
	}
	s, err := a.plugins.Start(ctx, a.Log, a.observePlugin)
	if err != nil {
		return nil, err
	}
	a.pluginSet.Store(s)
	return s, nil
}

// closePlugins stops the loaded plugins.
func (a *App) closePlugins() {
	if s := a.pluginSet.Swap(nil); s != nil {
		if err := s.Close(context.Background()); err != nil {
			a.Log.Error("closing the plugins failed", "err", err)
		}
	}
}

// loadedRequests is the request hook of the loaded plugins for one contract
// ("" for the full API). It runs after the registered request hooks, so the
// plugins see the role and claims the request runs with.
type loadedRequests struct {
	app      *App
	contract string
}

func (h loadedRequests) BeforeRequest(ctx context.Context, op *exec.Operation) (context.Context, error) {
	plugins, err := h.app.runningPlugins(ctx)
	if err != nil {
		return ctx, err
	}
	if !plugins.HandlesRequests() {
		return ctx, nil
	}
	q := &loader.Request{
		Operation: op.Path,
		Type:      op.Method,
		Contract:  h.contract,
		Role:      op.Role,
		Claims:    op.Claims,
		Headers:   op.Headers,
	}
	switch {
	case op.RPC != nil:
		q.Targets = []string{"rpc/" + op.RPC.Path}
	case op.Resource != nil:
		q.Targets = []string{op.Resource.Path}
	}
	effects, err := plugins.BeforeRequest(ctx, q)
	var refused *loader.Rejection
	if errors.As(err, &refused) {
		return ctx, &exec.Error{Status: http.StatusForbidden, Code: exec.CodeOperationRejected, Detail: refused.Message, Reason: refused.Reason}
	}
	if err != nil {
		return ctx, err
	}
	for name, value := range effects.Settings {
		if op.Settings == nil {
			op.Settings = map[string]string{}
		}
		op.Settings[name] = value
	}
	op.ForceTx = op.ForceTx || effects.ForceTx
	return ctx, nil
}

func (loadedRequests) AfterRequest(context.Context, *exec.Operation, *exec.Result) {}
