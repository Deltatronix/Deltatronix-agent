package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/deltatronix/dtx-agent/internal/packruntime"
)

func installAutomaticPackProfile(t *testing.T, cfg Config, binary string) (packAutomaticApproval, packruntime.Trust) {
	t.Helper()
	_, trust := installStructuredHTTPProfile(t, cfg, binary)
	var approved packAutomaticApproval
	if err := readPackRunnerApproval("pack-runner-v2.json", &approved.packRunnerConfig); err != nil {
		t.Fatal(err)
	}
	approved.CatalogVersion, approved.UserID, approved.PackID = 2, "caller-a", "pack-a"
	directory, err := agentConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "pack-runner-v2-auto.json"), packHTTPTestJSON(t, approved), 0600); err != nil {
		t.Fatal(err)
	}
	return approved, trust
}

func TestPackAutomaticRequiresSeparateProfile(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "pack-readonly")
	if err := os.WriteFile(binary, []byte("offline signature control"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	cfg := Config{APIURL: server.URL, AgentID: "agent-a", AgentToken: "test-pairing"}
	installStructuredHTTPProfile(t, cfg, binary)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a := &agent{ctx: ctx, cfg: cfg}
	a.runAutomaticPack()
	if requests.Load() != 0 {
		t.Fatal("known-job profile enabled automatic lookup")
	}
}

func TestPackAutomaticNeedsIndependentCurrentAdmissionAndIdleSlot(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("portable worker process supervisor requires macOS or Linux")
	}
	binary := filepath.Join(t.TempDir(), "pack-readonly")
	if err := os.WriteFile(binary, []byte("offline signature control"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"busy", "foreign actor", "foreign Pack", "foreign runtime", "spent", "no work"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{AgentID: "agent-a", AgentToken: "test-pairing"}
			var calls atomic.Int32
			var body atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Cache-Control", "no-store")
				switch r.Method + " " + r.URL.Path {
				case "GET /compute/pack-jobs/v2/next":
					if mode == "no work" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					_, _ = io.WriteString(w, `{"jobId":"job-a"}`)
				case "GET /compute/pack-jobs/v2/job-a/preflight":
					_, _ = w.Write(body.Load().([]byte))
				default:
					t.Error("unapproved claim or execution request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg.APIURL = server.URL
			approved, trust := installAutomaticPackProfile(t, cfg, binary)
			admission := packruntime.StructuredJobAdmission{
				JobID: "job-a", Attempt: 1, RuntimeID: trust.ArtifactID,
				Input: packruntime.EvaluationInput{
					UserID: approved.UserID, ProjectID: approved.ProjectIDs[0], PackID: approved.PackID,
					Version: 0, SnapshotID: "snapshot-a", ContentHash: strings.Repeat("a", 64), ByteSize: 1,
				},
			}
			switch mode {
			case "foreign actor":
				admission.Input.UserID = "other"
			case "foreign Pack":
				admission.Input.PackID = "other"
			case "foreign runtime":
				admission.RuntimeID = "pack-readonly-v2-" + strings.Repeat("b", 64)
			case "spent":
				admission.Attempt++
			}
			body.Store(packHTTPTestJSON(t, admission))
			selection, err := verifyPackRunnerApproval(cfg, approved.packRunnerConfig, structuredPackVersion)
			if err != nil {
				t.Fatal(err)
			}
			a := &agent{ctx: context.Background(), cfg: cfg, jobs: map[string]context.CancelFunc{}, busy: mode == "busy"}
			control := newPairedPackHTTP(cfg.APIURL, cfg.AgentToken, structuredPackVersion)
			defer control.client.CloseIdleConnections()
			err = a.runNextPackJob(control, approved, selection)
			switch mode {
			case "busy":
				if err != nil || calls.Load() != 0 || !a.busy {
					t.Fatalf("occupied slot was disturbed: %v, %d", err, calls.Load())
				}
			case "no work":
				if err != nil || calls.Load() != 1 || a.busy {
					t.Fatalf("empty queue acquired a slot: %v, %d", err, calls.Load())
				}
			default:
				if err == nil || calls.Load() != 2 || a.busy || len(a.jobs) != 0 {
					t.Fatalf("mismatched admission did not fail before claim: %v, %d", err, calls.Load())
				}
			}
		})
	}
}

func TestPackAutomaticReconnectAndRevokeWithQualifiedWorker(t *testing.T) {
	binary, snapshot := qualifiedStructuredHTTPFixture(t)
	t.Setenv("PATH", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := Config{AgentID: "agent-a", AgentToken: "test-pairing"}
	input := packruntime.EvaluationInput{
		UserID: "caller-a", ProjectID: "project-a", PackID: "pack-a", Version: 3, SnapshotID: "snapshot-a",
		ContentHash: digestPackHTTPTestBytes(snapshot), ByteSize: int64(len(snapshot)),
	}
	var trust packruntime.Trust
	sourceReady := make(chan struct{})
	var currentSession, nextAfterReconnect, abandonedClaims, completedClaims, submissions atomic.Int32
	var configured atomic.Bool
	disconnected := []chan struct{}{make(chan struct{}), make(chan struct{})}
	inputCancelled, revoked := make(chan struct{}, 1), make(chan struct{}, 1)
	var renewed atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-sourceReady
		if r.Header.Get("Authorization") != "Bearer "+cfg.AgentToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/compute/ws" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			n := int(currentSession.Add(1))
			configured.Store(false)
			time.Sleep(35 * time.Millisecond)
			configured.Store(true)
			if err := wsjson.Write(ctx, conn, map[string]any{"type": "config", "visionModels": []string{}}); err != nil {
				t.Error(err)
				return
			}
			select {
			case <-disconnected[n-1]:
			case <-ctx.Done():
			}
			return
		}
		if !configured.Load() {
			t.Error("automatic job requested before authenticated config")
		}
		w.Header().Set("Cache-Control", "no-store")
		route, ok := strings.CutPrefix(r.URL.Path, "/compute/pack-jobs/v2/")
		if !ok {
			t.Error("unexpected automatic job route", r.URL.Path)
		}
		if r.Method == http.MethodGet && route == "next" {
			job := "abandoned"
			if currentSession.Load() == 2 {
				switch nextAfterReconnect.Add(1) {
				case 1:
					// A repeated hint cannot recreate the spent lease.
				case 2:
					job = "completed"
				default:
					select {
					case revoked <- struct{}{}:
					default:
					}
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}
			_, _ = w.Write(packHTTPTestJSON(t, map[string]string{"jobId": job}))
			return
		}
		jobID, step, _ := strings.Cut(route, "/")
		policy := packHTTPPolicy{JobID: jobID, Attempt: 1, Input: input}
		switch r.Method + " " + step {
		case "GET preflight":
			if jobID == "abandoned" && abandonedClaims.Load() != 0 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_, _ = w.Write(packHTTPTestJSON(t, packruntime.StructuredJobAdmission{JobID: jobID, Attempt: 1, RuntimeID: trust.ArtifactID, Input: input}))
		case "POST claim":
			counter := &completedClaims
			if jobID == "abandoned" {
				counter = &abandonedClaims
			}
			if counter.Add(1) != 1 {
				t.Error("spent attempt was claimed again")
			}
			claim := structuredHTTPTestAssignment(t, cfg, policy, trust.ArtifactID)
			renewal := claim
			renewal.Fence.ExpiresAt += 2000
			renewed.Store(renewal)
			_, _ = w.Write(packHTTPTestJSON(t, claim))
		case "GET input":
			if jobID == "abandoned" {
				close(disconnected[0])
				select {
				case <-r.Context().Done():
					inputCancelled <- struct{}{}
				case <-ctx.Done():
				}
				return
			}
			_, _ = w.Write(snapshot)
		case "POST renew":
			_, _ = w.Write(packHTTPTestJSON(t, renewed.Load()))
		case "POST result":
			if jobID != "completed" || submissions.Add(1) != 1 {
				t.Error("unexpected result submission")
				w.WriteHeader(http.StatusConflict)
				return
			}
			data, err := io.ReadAll(io.LimitReader(r.Body, packHTTPMetadataBytes+1))
			approval := packruntime.AssignmentApproval{Fence: renewed.Load().(packruntime.EvaluationAssignment).Fence, Input: input}
			caller := packruntime.Principal{Kind: "user", ID: input.UserID}
			if _, validateErr := packruntime.ValidateStructuredEvaluationResult(data, caller, approval, trust, time.Now()); err != nil || validateErr != nil {
				t.Error("durable owner receipt disagrees", errors.Join(err, validateErr))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected automatic request", r.Method, route)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg.APIURL = server.URL
	_, trust = installAutomaticPackProfile(t, cfg, binary)
	if trust.ArtifactID != "pack-readonly-v2-502ae9dd311a737b4bc0110b14e7340752576dd344cd78779d0adadf51f2caa8" {
		t.Fatal("signed binary differs from the qualified worker identity")
	}
	close(sourceReady)
	if connected, _ := serve(ctx, cfg, wsURL(cfg.APIURL)); !connected {
		t.Fatal("initial paired socket unavailable")
	}
	select {
	case <-inputCancelled:
	case <-ctx.Done():
		t.Fatal("disconnected session did not cancel its input read")
	}
	go func() {
		select {
		case <-revoked:
			// A revoked pairing should stop polling even while the socket stays open.
			select {
			case <-time.After(2300 * time.Millisecond):
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
		close(disconnected[1])
	}()
	if connected, _ := serve(ctx, cfg, wsURL(cfg.APIURL)); !connected {
		t.Fatal("replacement paired socket unavailable")
	}
	if ctx.Err() != nil || abandonedClaims.Load() != 1 || completedClaims.Load() != 1 || submissions.Load() != 1 || nextAfterReconnect.Load() != 3 {
		t.Fatalf("automatic session outcomes differ: abandoned %d, completed %d, submissions %d, checks %d",
			abandonedClaims.Load(), completedClaims.Load(), submissions.Load(), nextAfterReconnect.Load())
	}
}
