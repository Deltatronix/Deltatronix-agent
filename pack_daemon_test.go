package main

import (
	"context"
	"testing"
	"time"
)

func TestPackDaemonRejectsLoopbackOutsideIsolatedProfile(t *testing.T) {
	cfg := Config{APIURL: "http://127.0.0.1:4123", AgentID: "test-agent", AgentToken: "fixture-pairing"}
	t.Setenv("DTX_AGENT_CONFIG_DIR", "")
	if _, err := packDaemonBase(cfg); err == nil {
		t.Fatal("ordinary profile accepted a loopback daemon")
	}
	t.Setenv("DTX_AGENT_CONFIG_DIR", t.TempDir())
	if base, err := packDaemonBase(cfg); err != nil || base != cfg.APIURL {
		t.Fatalf("isolated profile rejected its loopback: %v", err)
	}
}

func TestPackActionsShareTheSlotUntilCancelledWorkerCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := &agent{ctx: ctx, jobs: map[string]context.CancelFunc{}}
	started, cleaning, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_ = a.withPackJobSlot("evaluation-lease", func(job context.Context) error {
			close(started)
			<-job.Done()
			close(cleaning)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return job.Err()
		})
	}()
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal("Pack slot transition did not complete")
		}
	}
	await(started)
	a.cancelJob("foreign-foam-lease")
	select {
	case <-cleaning:
		t.Fatal("foreign cancellation stopped the evaluation")
	default:
	}
	a.cancelJob("evaluation-lease")
	await(cleaning)
	_ = a.withPackJobSlot("", func(context.Context) error {
		t.Fatal("foam entered before the evaluation worker finished cleanup")
		return nil
	})
	close(release)
	await(finished)
	startedFoam := false
	_ = a.withPackJobSlot("", func(context.Context) error {
		startedFoam = true
		_ = a.withPackJobSlot("another-evaluation", func(context.Context) error {
			t.Fatal("evaluation entered while foam held the slot")
			return nil
		})
		return nil
	})
	if !startedFoam {
		t.Fatal("foam did not acquire the freed slot")
	}
}
