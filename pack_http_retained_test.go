package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deltatronix/dtx-agent/internal/packruntime"
)

func TestPackHTTPRetainedRequiresPinnedLeaseTransfer(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("portable worker process supervisor requires macOS or Linux")
	}
	binary := filepath.Join(t.TempDir(), "pack-readonly")
	script := `#!/bin/sh
set -eu
[ "$1" = "--root=job" ]
[ "$(/bin/cat job/references/6.json)" = '{"marker":"retained"}' ]
authority=${2#--authority=}
printf '%s,"result":{"contractVersion":2,"terminalFoldSolved":true,"cavity":{"sizeMm":[1,1,1],"calibratedForFit":true},"operationIssues":[],"cavityIssues":[],"references":[{"operationIndex":6,"type":"REFERENCE_ASSEMBLY","state":"measured","fit":"envelope_clear","operationStatus":"OK","sideClearanceMm":{"minX":0,"maxX":1,"minY":1,"maxY":1,"minZ":1,"maxZ":1}}],"omitted":{"operationIssues":0,"cavityIssues":0,"references":0}}}\n' "${authority%?}"
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"success", "legacy worker", "foreign worker source", "changed claim", "changed bytes", "revoked transfer", "expired transfer", "transformed response", "changed renewal"} {
		t.Run(mode, func(t *testing.T) {
			testPackHTTPRetained(t, binary, []byte(`{"schemaVersion":1}`), []byte(`{"marker":"retained"}`), 6, "REFERENCE_ASSEMBLY", mode)
		})
	}
}

func TestPackHTTPRetainedQualifiedWorker(t *testing.T) {
	binary := os.Getenv("PACK_V2_RETAINED_BINARY")
	snapshotPath := os.Getenv("PACK_V2_RETAINED_SNAPSHOT")
	referencePath := os.Getenv("PACK_V2_RETAINED_REFERENCE")
	if binary == "" && snapshotPath == "" && referencePath == "" {
		t.Skip("set PACK_V2_RETAINED_BINARY, PACK_V2_RETAINED_SNAPSHOT, PACK_V2_RETAINED_REFERENCE, PACK_V2_RETAINED_INDEX and PACK_V2_RETAINED_TYPE")
	}
	snapshot, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	reference, err := os.ReadFile(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	index, err := strconv.ParseInt(os.Getenv("PACK_V2_RETAINED_INDEX"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	testPackHTTPRetained(t, binary, snapshot, reference, index, os.Getenv("PACK_V2_RETAINED_TYPE"), "success")
}

func testPackHTTPRetained(t *testing.T, binary string, snapshot, reference []byte, index int64, referenceType, mode string) {
	t.Helper()
	cfg := Config{AgentID: "agent-a", AgentToken: "test-pairing"}
	pin := packruntime.ReferencePin{OperationIndex: index, Type: referenceType, ByteSize: int64(len(reference)), ContentHash: digestPackHTTPTestBytes(reference)}
	policy := packHTTPPolicy{JobID: "retained-job", Attempt: 1, Input: packruntime.EvaluationInput{
		UserID: "caller-a", ProjectID: "project-a", PackID: "pack-a", Version: 3, SnapshotID: "snapshot-a",
		ContentHash: digestPackHTTPTestBytes(snapshot), ByteSize: int64(len(snapshot)), References: []packruntime.ReferencePin{pin},
	}}
	sourceReady := make(chan struct{})
	var mu sync.Mutex
	var calls []string
	var claim, renewal packruntime.EvaluationAssignment
	var trust packruntime.Trust
	refRoute := "/references/" + strconv.FormatInt(index, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-sourceReady
		mu.Lock()
		defer mu.Unlock()
		route, ok := strings.CutPrefix(r.URL.Path, "/compute/pack-jobs/v2/"+policy.JobID)
		calls = append(calls, route)
		expectedLease := claim.Fence.LeaseID
		if route == "/claim" {
			expectedLease = ""
		}
		if !ok || r.Header.Get("Authorization") != "Bearer "+cfg.AgentToken || r.Header.Get("X-Pack-Lease") != expectedLease {
			t.Error("retained request used the wrong paired route or lease")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method + " " + route {
		case "POST /claim":
			_, _ = w.Write(packHTTPTestJSON(t, claim))
		case "GET /input":
			_, _ = w.Write(snapshot)
		case "GET " + refRoute:
			if r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("reference request did not require identity encoding")
			}
			if mode == "revoked transfer" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if mode == "expired transfer" {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
					t.Error("initial lease deadline did not cancel reference transfer")
				}
			}
			if mode != "transformed response" {
				w.Header().Set("Cache-Control", "no-store, no-transform")
			}
			w.Header().Set("Content-Type", "application/json")
			data := bytes.Clone(reference)
			if mode == "changed bytes" {
				data[0] ^= 1
			}
			_, _ = w.Write(data)
		case "POST /renew":
			_, _ = w.Write(packHTTPTestJSON(t, renewal))
		case "POST /result":
			body, err := io.ReadAll(io.LimitReader(r.Body, packHTTPMetadataBytes+1))
			caller := packruntime.Principal{Kind: "user", ID: policy.Input.UserID}
			approval := packruntime.AssignmentApproval{Fence: renewal.Fence, Input: policy.Input}
			if _, proofErr := packruntime.ValidateStructuredEvaluationResult(body, caller, approval, trust, time.Now()); err != nil || proofErr != nil {
				t.Error("retained receipt did not match renewed scope", err, proofErr)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected retained request", r.Method, route)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg.APIURL = server.URL
	switch mode {
	case "legacy worker":
		_, trust = installStructuredHTTPProfile(t, cfg, binary)
	case "foreign worker source":
		_, trust = installPackHTTPRelease(t, cfg, binary, "0.1.6", strings.Repeat("1", 40))
	default:
		_, trust = installPackHTTPRelease(t, cfg, binary, "0.1.6", packruntime.StructuredRetainedWorkerHostCommit)
	}
	claim = structuredHTTPTestAssignment(t, cfg, policy, trust.ArtifactID)
	if mode == "expired transfer" {
		claim.Fence.ExpiresAt = time.Now().Add(time.Second).UnixMilli()
	}
	renewal = claim
	renewal.Fence.ExpiresAt += 2000
	switch mode {
	case "changed claim":
		claim.Input.References = nil
	case "changed renewal":
		renewal.Input.References = []packruntime.ReferencePin{pin}
		renewal.Input.References[0].Type = "REFERENCE_PCB"
	}
	close(sourceReady)
	path := filepath.Join(t.TempDir(), "approved-job.json")
	if err := os.WriteFile(path, packHTTPTestJSON(t, policy), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runPackHTTPFixture(context.Background(), []string{"--policy", path, "--contract-version", "2"}, &out)
	mu.Lock()
	defer mu.Unlock()
	var expected []string
	switch mode {
	case "success":
		expected = []string{"/claim", "/input", refRoute, "/renew", "/result"}
	case "changed claim":
		expected = []string{"/claim"}
	case "changed bytes", "revoked transfer", "expired transfer", "transformed response":
		expected = []string{"/claim", "/input", refRoute}
	case "changed renewal":
		expected = []string{"/claim", "/input", refRoute, "/renew"}
	}
	if !reflect.DeepEqual(calls, expected) {
		t.Fatalf("retained lease path %v, want %v (%v)", calls, expected, err)
	}
	if mode != "success" {
		if err == nil || out.Len() != 0 {
			t.Fatalf("unsafe retained transfer emitted output: %v", err)
		}
		return
	}
	var receipt struct {
		Result struct {
			References []struct {
				OperationIndex int64  `json:"operationIndex"`
				Type           string `json:"type"`
				State          string `json:"state"`
			} `json:"references"`
		} `json:"result"`
	}
	if err != nil || json.Unmarshal(out.Bytes(), &receipt) != nil {
		t.Fatal("declared retained reference did not complete", err)
	}
	for _, row := range receipt.Result.References {
		if row.OperationIndex == index && row.Type == referenceType && row.State == "measured" {
			return
		}
	}
	t.Fatal("worker receipt omitted the declared measured reference")
}
