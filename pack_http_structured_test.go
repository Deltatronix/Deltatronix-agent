package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
	"github.com/deltatronix/dtx-agent/internal/runtimeartifact"
)

func installStructuredHTTPProfile(t *testing.T, cfg Config, binary string) (packruntime.Descriptor, packruntime.Trust) {
	t.Helper()
	return installPackHTTPRelease(t, cfg, binary, "0.1.5", "6ddf7fdf3bfd71b701e7db2088d82e2c0bc089a6")
}

func installPackHTTPRelease(t *testing.T, cfg Config, binary, coreVersion, workerCommit string) (packruntime.Descriptor, packruntime.Trust) {
	t.Helper()
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	d := packruntime.Descriptor{
		SchemaVersion: 2, Domain: "pack", Action: "pack.evaluate_snapshot",
		Platform: runtime.GOOS + "-" + runtime.GOARCH, DenoVersion: "2.9.8", PackCoreVersion: coreVersion,
		WorkerHostCommit: workerCommit,
		Executable:       packruntime.Executable{Name: "pack-readonly", SHA256: hex.EncodeToString(hash.Sum(nil)), Size: size},
	}
	var fields map[string]any
	if err := json.Unmarshal(packHTTPTestJSON(t, d), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "signature")
	delete(fields, "artifactId")
	identity, err := runtimeartifact.CanonicalJSON(fields)
	if err != nil {
		t.Fatal(err)
	}
	d.ArtifactID = "pack-readonly-v2-" + digestPackHTTPTestBytes(identity)
	fields["artifactId"] = d.ArtifactID
	signed, err := runtimeartifact.CanonicalJSON(fields)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d.Signature = packruntime.Signature{Algorithm: "ed25519", KeyID: "ephemeral-pack-v2-test", ValueBase64: base64.StdEncoding.EncodeToString(ed25519.Sign(private, signed))}
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	directory := t.TempDir()
	t.Setenv("DTX_AGENT_CONFIG_DIR", directory)
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	approval := packRunnerConfig{
		APIURL: cfg.APIURL, AgentID: cfg.AgentID, ProjectIDs: []string{"project-a"},
		Binary: binary, Descriptor: filepath.Join(directory, "descriptor.json"), PublicKey: filepath.Join(directory, "key.pem"),
		KeyID: d.Signature.KeyID, ArtifactID: d.ArtifactID,
	}
	for path, data := range map[string][]byte{
		approval.Descriptor: packHTTPTestJSON(t, d), approval.PublicKey: publicPEM,
		filepath.Join(directory, "pack-runner-v2.json"): packHTTPTestJSON(t, approval),
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return d, packruntime.Trust{
		KeyID: approval.KeyID, PublicKeyPEM: string(publicPEM), ArtifactID: d.ArtifactID, Platform: d.Platform,
	}
}

func packHTTPTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func digestPackHTTPTestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func structuredHTTPTestAssignment(t *testing.T, cfg Config, policy packHTTPPolicy, runtimeID string) packruntime.EvaluationAssignment {
	t.Helper()
	revision := strconv.FormatInt(policy.Input.Version, 10)
	return packruntime.EvaluationAssignment{
		ContractVersion: 2, Action: "pack.evaluate_snapshot", Input: policy.Input,
		Fence: packruntime.EvaluationFence{
			JobID: policy.JobID, Attempt: policy.Attempt, LeaseID: "12345678-1234-1234-1234-123456789abc",
			AgentID: cfg.AgentID, RuntimeID: runtimeID, ExpiresAt: time.Now().Add(8 * time.Second).UnixMilli(),
		},
		Task: packHTTPTestJSON(t, map[string]any{
			"taskVersion": 1, "domainId": "pack", "goal": "Evaluate this saved Pack snapshot without saving.",
			"resource":      map[string]any{"kind": "PACK", "id": policy.Input.PackID, "revision": revision},
			"approvedBrief": []any{}, "constraints": map[string]any{"action": "pack.evaluate_snapshot", "projectId": policy.Input.ProjectID},
			"inputArtifacts": []any{map[string]any{"kind": "pack_snapshot", "id": policy.Input.SnapshotID, "revision": policy.Input.Version, "contentHash": policy.Input.ContentHash}},
		}),
	}
}

func qualifiedStructuredHTTPFixture(t *testing.T) (string, []byte) {
	t.Helper()
	binary, snapshotPath := os.Getenv("PACK_V2_FIXTURE_BINARY"), os.Getenv("PACK_V2_FIXTURE_SNAPSHOT")
	if binary == "" && snapshotPath == "" {
		t.Skip("set PACK_V2_FIXTURE_BINARY and PACK_V2_FIXTURE_SNAPSHOT to the qualified local artifacts")
	}
	raw, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	if digestPackHTTPTestBytes(raw) != "23b47492e9985d54bc7d70ec7ac888e747db284869db01ed3fbbab292ed6601e" {
		t.Fatal("snapshot differs from the qualified fixture")
	}
	return binary, raw
}

func TestPackHTTPStructuredQualifiedWorker(t *testing.T) {
	binary, raw := qualifiedStructuredHTTPFixture(t)
	for _, mode := range []string{"success", "V1 claim", "changed renewal", "cancelled renewal", "retired result"} {
		t.Run(mode, func(t *testing.T) {
			testStructuredKnownJobHTTP(t, binary, raw, mode)
		})
	}
}

func TestPackHTTPStructuredRejectsUnvalidatedWorkerResult(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("portable worker process supervisor requires macOS or Linux")
	}
	binary := filepath.Join(t.TempDir(), "pack-readonly")
	// A signed test worker reports measured evidence without authorized retained inputs.
	script := `#!/bin/sh
authority=${2#--authority=}
printf '%s,"result":{"contractVersion":2,"terminalFoldSolved":true,"cavity":{"sizeMm":[1,1,1],"calibratedForFit":true},"operationIssues":[],"cavityIssues":[],"references":[{"operationIndex":0,"type":"REFERENCE_ASSEMBLY","state":"measured","fit":"envelope_clear","operationStatus":"OK","sideClearanceMm":{"minX":1,"maxX":1,"minY":1,"maxY":1,"minZ":1,"maxZ":1}}],"omitted":{"operationIssues":0,"cavityIssues":0,"references":0}}}\n' "${authority%?}"
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	testStructuredKnownJobHTTP(t, binary, []byte(`{"schemaVersion":1}`), "unvalidated result")
}

func TestPackHTTPStructuredProfileRefusesSignedV1Release(t *testing.T) {
	cfg, _ := approvedPackRunner(t)
	directory, err := agentConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(directory, "pack-runner.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "pack-runner-v2.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPackRunnerProfile(cfg, structuredPackVersion); err == nil || !strings.Contains(err.Error(), "unsupported Pack release descriptor") {
		t.Fatal("structured profile accepted signed V1 release", err)
	}
	if selection, err := loadPackRunner(cfg); err != nil || selection.verified.SchemaVersion != 1 {
		t.Fatal("structured profile interfered with V1 selection", err)
	}
}

func testStructuredKnownJobHTTP(t *testing.T, binary string, snapshot []byte, mode string) {
	t.Helper()
	cfg := Config{AgentID: "paired-fixture", AgentToken: "synthetic-paired-token"}
	policy := packHTTPPolicy{JobID: "known-job", Attempt: 1, Input: packruntime.EvaluationInput{
		UserID: "caller-a", ProjectID: "project-a", PackID: "pack-a", Version: 3, SnapshotID: "snapshot-a",
		ContentHash: digestPackHTTPTestBytes(snapshot), ByteSize: int64(len(snapshot)),
	}}
	policyPath := filepath.Join(t.TempDir(), "known-job.json")
	if err := os.WriteFile(policyPath, packHTTPTestJSON(t, policy), 0600); err != nil {
		t.Fatal(err)
	}
	var claim, renewal packruntime.EvaluationAssignment
	var trust packruntime.Trust
	var mu sync.Mutex
	var calls []string
	var received []byte
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		prefix := "/compute/pack-jobs/v2/" + policy.JobID
		step, ok := strings.CutPrefix(r.URL.Path, prefix)
		calls = append(calls, step)
		if !ok || r.Header.Get("Authorization") != "Bearer "+cfg.AgentToken {
			t.Error("unexpected route or bearer")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		lease := claim.Fence.LeaseID
		if step == "/claim" {
			lease = ""
		}
		if r.Header.Get("X-Pack-Lease") != lease {
			t.Error("unexpected lease header")
		}
		w.Header().Set("Cache-Control", "no-store")
		body, err := io.ReadAll(io.LimitReader(r.Body, packHTTPMetadataBytes+1))
		if err != nil || (step != "/result" && len(body) != 0) {
			t.Error("unexpected request body", err)
		}
		method := http.MethodPost
		if step == "/input" {
			method = http.MethodGet
		}
		if r.Method != method {
			t.Error("unexpected HTTP method", r.Method)
		}
		switch step {
		case "/claim":
			_, _ = w.Write(packHTTPTestJSON(t, claim))
		case "/input":
			if r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("snapshot requested with non-identity encoding")
			}
			_, _ = w.Write(snapshot)
		case "/renew":
			if mode == "cancelled renewal" {
				cancel()
			}
			_, _ = w.Write(packHTTPTestJSON(t, renewal))
		case "/result":
			received = body
			approval := packruntime.AssignmentApproval{Fence: renewal.Fence, Input: policy.Input}
			caller := packruntime.Principal{Kind: "user", ID: policy.Input.UserID}
			if _, err := packruntime.ValidateStructuredEvaluationResult(received, caller, approval, trust, time.Now()); err != nil {
				t.Error("invalid completion receipt", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if mode == "retired result" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	cfg.APIURL = server.URL
	d, installedTrust := installStructuredHTTPProfile(t, cfg, binary)
	if mode != "unvalidated result" && (d.Executable.SHA256 != "2f6bbfb4a8db4ee6ff3029158fa0418a4a84e23c15c396656658be0fd0c67eed" ||
		d.ArtifactID != "pack-readonly-v2-502ae9dd311a737b4bc0110b14e7340752576dd344cd78779d0adadf51f2caa8") {
		t.Fatal("signed binary differs from the qualified worker identity")
	}
	mu.Lock()
	trust = installedTrust
	claim = structuredHTTPTestAssignment(t, cfg, policy, trust.ArtifactID)
	renewal = claim
	renewal.Fence.ExpiresAt += 2000
	switch mode {
	case "V1 claim":
		claim.ContractVersion = 1
	case "changed renewal":
		renewal.Fence.LeaseID = "aaaaaaaa-1234-1234-1234-123456789abc"
	}
	mu.Unlock()
	var out bytes.Buffer
	if err := runPackHTTPFixture(ctx, []string{"--policy", policyPath}, &out); err == nil || out.Len() != 0 {
		t.Fatal("V2 local profile selected by the default V1 command")
	}
	err := runPackHTTPFixture(ctx, []string{"--policy", policyPath, "--contract-version", "2"}, &out)
	mu.Lock()
	defer mu.Unlock()
	expected := []string{"/claim", "/input", "/renew"}
	switch mode {
	case "V1 claim":
		expected = expected[:1]
	case "success", "retired result":
		expected = append(expected, "/result")
	}
	if !reflect.DeepEqual(calls, expected) {
		t.Fatalf("unexpected request sequence %v, want %v (%v)", calls, expected, err)
	}
	if mode == "success" {
		if err != nil || !bytes.Equal(bytes.TrimSpace(out.Bytes()), received) {
			t.Fatalf("completion output differs from submitted receipt: %v", err)
		}
		var result struct {
			Result struct {
				TerminalFoldSolved bool `json:"terminalFoldSolved"`
				References         []struct {
					State string `json:"state"`
				} `json:"references"`
			} `json:"result"`
		}
		if err := json.Unmarshal(received, &result); err != nil || !result.Result.TerminalFoldSolved ||
			len(result.Result.References) != 1 || result.Result.References[0].State != "unavailable" {
			t.Fatal("receipt did not evaluate the qualified saved fixture", err)
		}
	} else if err == nil || out.Len() != 0 {
		t.Fatalf("failed %s produced output: %v", mode, err)
	} else if mode == "unvalidated result" && !strings.Contains(err.Error(), "invalid asset-free structured Pack evaluation") {
		t.Fatalf("worker result did not reach strict validation: %v", err)
	}
}
