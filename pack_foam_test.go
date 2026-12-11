package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deltatronix/dtx-agent/internal/runtimeartifact"
)

func TestPackFoamRefusesForeignDeviceAndRuntime(t *testing.T) {
	profile := packFoamProfile{AgentID: "approved-agent", ProjectID: "approved-project", PackID: "approved-pack", ArtifactID: "approved-runtime"}
	for _, distorts := range []func(*foamClaim){
		func(job *foamClaim) { job.Fence.AgentID = "other" },
		func(job *foamClaim) { job.Fence.RuntimeID = "other" },
		func(job *foamClaim) { job.Revision.ProjectID = "other" },
		func(job *foamClaim) { job.Revision.PackID = "other" },
		func(job *foamClaim) { job.LeaseExpiresAt = time.Now().Add(-time.Second).UnixMilli() },
	} {
		job := newFoamTestClaim(profile, nil, []byte("{}"))
		distorts(job)
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]any{"assignment": job})
		}))
		client := packFoamHTTP{client: backend.Client(), base: backend.URL, token: "fixture-pairing"}
		claim, err := client.claim(context.Background(), profile)
		backend.Close()
		if claim != nil || err == nil {
			t.Fatalf("admitted mismatched foam claim: %+v", claim)
		}
	}
}

func TestPackFoamIsolatedLoopbackProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DTX_AGENT_CONFIG_DIR", dir)
	profile := packFoamProfile{AgentID: "approved-agent", ProjectID: "approved-project", PackID: "approved-pack",
		KeyID: "approved-key", RuntimeDir: dir, PublicKey: filepath.Join(dir, "public.pem")}
	for _, candidate := range []struct {
		api     string
		allowed bool
	}{
		{defaultAPI, true}, {"http://127.0.0.1:4123", true}, {"http://localhost:4123", false}, {"https://example.test", false},
	} {
		profile.APIURL = candidate.api
		data, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pack-foam-runner.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		selected, err := loadPackFoamProfile(Config{APIURL: candidate.api, AgentID: profile.AgentID, AgentToken: "fixture-pairing"})
		if candidate.allowed != (selected != nil && err == nil) {
			t.Fatalf("unexpected local approval for %s: %v", candidate.api, err)
		}
	}
}

func newFoamTestClaim(profile packFoamProfile, source *foamSource, snapshot []byte) *foamClaim {
	job := &foamClaim{foamAssignment: foamAssignment{foamIdentity: foamIdentity{
		ContractVersion: 1, Action: packFoamAction, Fence: foamFence{JobID: "fixture-foam-job", Attempt: 1,
			LeaseID: "c9c390d1-dda4-4c70-9c2c-d5b9b81d3c86", AgentID: profile.AgentID, RuntimeID: profile.ArtifactID},
		Revision: foamRevision{ProjectID: profile.ProjectID, PackID: profile.PackID, Version: 1, SnapshotID: "fixture-snapshot", ContentHash: hashNative(snapshot)},
		InsertID: "foam", SourcePin: foamWireField[*foamSource]{present: true, value: source}},
		DeadlineAt: time.Now().Add(25 * time.Second).UnixMilli(), SnapshotBytes: int64(len(snapshot)), DocumentName: "Paired carton"},
		LeaseExpiresAt: time.Now().Add(10 * time.Second).UnixMilli()}
	return job
}

func TestPackFoamRealCapsule(t *testing.T) {
	checkRealFoamCapsule(t, os.Getenv("DTX_TEST_PACK_FOAM_CAPSULE"), os.Getenv("DTX_TEST_PACK_FOAM_FIXTURES"), []foamCapsuleCase{
		{"empty", "empty", 5, 0}, {"occupied", "occupied", 33, 0}, {"revoked", "occupied", 0, 5},
	})
}

func TestPackFoamV2RealCapsule(t *testing.T) {
	checkRealFoamCapsule(t, os.Getenv("DTX_TEST_PACK_FOAM_V2_CAPSULE"), os.Getenv("DTX_TEST_PACK_FOAM_V2_FIXTURES"), []foamCapsuleCase{
		{"empty", "empty", 5, 0},
		{"occupied", "occupied", 9, 0},
		{"svg", "svg", 5, 0},
		{"dxf", "dxf", 5, 0},
		{"legacy-dxf", "legacy-dxf", 5, 0},
		{"dnp", "dnp", 9, 0},
		{"revoked-in-capsule", "occupied", 0, 6},
		{"revoked-before-submit", "occupied", 0, 7},
	})
}

type foamCapsuleCase struct {
	name, fixture     string
	members, revokeAt int
}

func checkRealFoamCapsule(t *testing.T, capsule, fixtures string, cases []foamCapsuleCase) {
	t.Helper()
	if capsule == "" || fixtures == "" {
		t.Skip("requires the approved local foam build and disposable fixtures")
	}
	if err := probeNativeContainer(context.Background()); err != nil {
		t.Fatal(err)
	}
	profile := signTestFoamCapsule(t, capsule)
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			data := func(name string) []byte {
				body, err := os.ReadFile(filepath.Join(fixtures, test.fixture, name))
				if err != nil {
					t.Fatal(err)
				}
				return body
			}
			var inputs struct {
				InsertID     string                          `json:"insertId"`
				Source       *foamSource                     `json:"sourcePin"`
				Dependencies foamWireField[[]foamDependency] `json:"dependencies,omitzero"`
			}
			if err := decodePackHTTP(data("fixture.json"), &inputs); err != nil {
				t.Fatal(err)
			}
			snapshot := data("snapshot.json")
			var occupancy []byte
			if inputs.Source != nil {
				occupancy = data("occupancy.json")
			}
			job := newFoamTestClaim(profile, inputs.Source, snapshot)
			job.InsertID = inputs.InsertID
			sidecars := map[string][]byte{}
			if inputs.Dependencies.present {
				job.ContractVersion, job.SourcePin, job.Dependencies = 2, foamWireField[*foamSource]{}, inputs.Dependencies
				for i := range job.Dependencies.value {
					index := strconv.Itoa(i)
					sidecars["dependency/"+index] = data("dependency-" + index)
				}
			}
			if err := job.validateInputs(job.SnapshotBytes); err != nil {
				t.Fatal(err)
			}
			var renewals, submits atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				if r.Header.Get("Authorization") != "Bearer fixture-pairing" {
					w.WriteHeader(401)
					return
				}
				if r.URL.Path == "/compute/pack-foam-jobs/claim" {
					requested := r.Header.Get("X-Pack-Foam-Runtime")
					if (job.ContractVersion == 2 && requested != profile.ArtifactID) || (job.ContractVersion == 1 && requested != "") {
						w.WriteHeader(409)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"assignment": job})
					return
				}
				if r.Header.Get("X-Pack-Foam-Lease") != job.Fence.LeaseID {
					w.WriteHeader(409)
					return
				}
				path := strings.TrimPrefix(r.URL.Path, "/compute/pack-foam-jobs/"+job.Fence.JobID+"/")
				switch path {
				case "snapshot":
					_, _ = w.Write(snapshot)
				case "occupancy":
					_, _ = w.Write(occupancy)
				case "renew":
					if renewals.Add(1) == int32(test.revokeAt) {
						w.WriteHeader(409)
						return
					}
					renewal := map[string]any{"leaseExpiresAt": min(job.DeadlineAt, time.Now().Add(15*time.Second).UnixMilli())}
					if job.ContractVersion == 2 {
						renewal["dependencies"] = job.Dependencies.value
					}
					_ = json.NewEncoder(w).Encode(renewal)
				case "result":
					submits.Add(1)
					archive, err := io.ReadAll(io.LimitReader(r.Body, packFoamOutputBytes+1))
					metadata, parseErr := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Pack-Foam-Receipt"))
					var receipt foamReceipt
					if err != nil || parseErr != nil || decodePackHTTP(metadata, &receipt) != nil ||
						receipt.validateInputs(job.SnapshotBytes) != nil || !reflect.DeepEqual(receipt.foamIdentity, job.foamIdentity) ||
						receipt.SHA256 != hashNative(archive) || int64(len(archive)) != receipt.ByteSize || r.ContentLength != receipt.ByteSize || r.Header.Get("Content-Type") != "application/zip" {
						w.WriteHeader(400)
						return
					}
					opened, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
					if err != nil || len(opened.File) != test.members {
						w.WriteHeader(400)
						return
					}
					w.WriteHeader(204)
				default:
					if raw, ok := sidecars[path]; ok {
						w.Header().Set("Cache-Control", "no-store, no-transform")
						w.Header().Set("Content-Type", "application/octet-stream")
						_, _ = w.Write(raw)
					} else {
						w.WriteHeader(404)
					}
				}
			}))
			defer backend.Close()
			client := packFoamHTTP{client: backend.Client(), base: backend.URL, token: "fixture-pairing"}
			claim, err := client.claim(context.Background(), profile)
			if err != nil || claim == nil {
				t.Fatalf("claim: %v", err)
			}
			err = runClaimedPackFoam(context.Background(), client, profile, claim, func() error { return nil })
			if test.revokeAt != 0 {
				if err == nil || renewals.Load() != int32(test.revokeAt) || submits.Load() != 0 {
					t.Fatalf("revoked lease published: %v, renewals %d, submits %d", err, renewals.Load(), submits.Load())
				}
				return
			}
			// V2 adds one capsule check around detached source evaluation.
			if err != nil || renewals.Load() != int32(5+job.ContractVersion) || submits.Load() != 1 {
				t.Fatalf("real foam capsule: %v, renewals %d, submits %d", err, renewals.Load(), submits.Load())
			}
		})
	}
}

func signTestFoamCapsule(t *testing.T, source string) packFoamProfile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(source, "descriptor.unsigned.json"))
	if err != nil {
		t.Fatal(err)
	}
	var descriptor map[string]any
	if err := json.Unmarshal(data, &descriptor); err != nil {
		t.Fatal(err)
	}
	key, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := runtimeartifact.CanonicalJSON(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	descriptor["signature"] = map[string]any{"keyId": "foam-qualification", "algorithm": "ed25519", "valueBase64": base64.StdEncoding.EncodeToString(ed25519.Sign(private, unsigned))}
	runtimeDir := t.TempDir()
	for _, name := range []string{"pack-foam", "replicad_single.wasm"} {
		file, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runtimeDir, name), file, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeDir, "descriptor.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := filepath.Join(runtimeDir, "ephemeral-public.pem")
	if err := os.WriteFile(publicKey, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return packFoamProfile{ArtifactID: descriptor["artifactId"].(string), KeyID: "foam-qualification", PublicKey: publicKey, RuntimeDir: runtimeDir,
		AgentID: "fixture-foam-agent", ProjectID: "fixture-project", PackID: "fixture-pack", APIURL: strings.TrimSuffix(defaultAPI, "/")}
}
