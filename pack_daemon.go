package main

import (
	"context"
	"os"
)

func packDaemonBase(cfg Config) (string, error) {
	approvedAPI := defaultAPI
	if cfg.APIURL != defaultAPI && os.Getenv("DTX_AGENT_CONFIG_DIR") != "" {
		approvedAPI = ""
	}
	return packFixtureBase(cfg, approvedAPI)
}

// Pack actions share the ordinary daemon slot through worker cleanup. Foam has
// its own paired lease and uses the connection context for cancellation.
func (a *agent) withPackJobSlot(jobID string, run func(context.Context) error) error {
	a.mu.Lock()
	if a.busy || a.ctx.Err() != nil {
		a.mu.Unlock()
		return nil
	}
	a.busy = true
	ctx, cancel := context.WithCancel(a.ctx)
	if jobID != "" {
		a.jobs[jobID] = cancel
	}
	a.mu.Unlock()
	defer func() {
		cancel()
		a.mu.Lock()
		if jobID != "" {
			delete(a.jobs, jobID)
		}
		a.busy = false
		a.mu.Unlock()
	}()
	return run(ctx)
}
