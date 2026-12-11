package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPackFoamV2StagesAndRenewsExactDependencies(t *testing.T) {
	profile := packFoamProfile{AgentID: "agent", ProjectID: "project", PackID: "pack", ArtifactID: "pack-foam-v2-" + strings.Repeat("a", 64)}
	snapshot, dieline, pcb := []byte("{}"), []byte("<svg/>"), []byte("{}")
	job := newFoamTestClaim(profile, nil, snapshot)
	job.ContractVersion, job.SourcePin = 2, foamWireField[*foamSource]{}
	job.Dependencies = foamWireField[[]foamDependency]{true, []foamDependency{
		{Kind: "dieline", OperationID: "dieline", ContentHash: hashNative(dieline), ByteSize: int64(len(dieline)),
			AssetID: foamWireField[string]{true, "legacy-asset"}, SourceFormat: foamWireField[string]{true, "svg"}},
		{Kind: "pcb", OperationID: "board", ContentHash: hashNative(pcb), ByteSize: int64(len(pcb)),
			SourcePin: json.RawMessage(`{"sourceHash":"` + strings.Repeat("b", 64) + `","revisionId":"rev","sourceSnapshotId":"snap","boardId":"board","designId":"design"}`)},
	}}
	var renewals, transferMode atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Authorization") != "Bearer fixture-pairing" || r.Header.Get("Accept-Encoding") != "identity" {
			w.WriteHeader(401)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/compute/pack-foam-jobs/")
		if path == "claim" {
			if r.Header.Get("X-Pack-Foam-Runtime") != profile.ArtifactID || r.Method != http.MethodPost {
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
		switch strings.TrimPrefix(path, job.Fence.JobID+"/") {
		case "snapshot":
			_, _ = w.Write(snapshot)
		case "dependency/0", "dependency/1":
			mode := transferMode.Load()
			if mode != 1 {
				w.Header().Set("Cache-Control", "no-store, no-transform")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			data := dieline
			if strings.HasSuffix(path, "/1") {
				data = pcb
			}
			if mode == 2 {
				data = []byte(strings.Repeat("?", len(data)))
			}
			_, _ = w.Write(data)
		case "renew":
			dependencies := append([]foamDependency(nil), job.Dependencies.value...)
			if renewals.Add(1) > 1 {
				dependencies[1].ContentHash = strings.Repeat("0", 64)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"leaseExpiresAt": job.LeaseExpiresAt + 5000,
				"dependencies":   dependencies,
			})
		default:
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()

	client := packFoamHTTP{client: backend.Client(), base: backend.URL, token: "fixture-pairing"}
	ctx := context.Background()
	claim, err := client.claim(ctx, profile)
	if err != nil || claim == nil {
		t.Fatalf("v2 claim: %v", err)
	}
	dir := t.TempDir()
	if err := stagePackFoamInputs(ctx, client, claim, dir); err != nil {
		t.Fatal(err)
	}
	filenames, err := os.ReadDir(dir)
	if err != nil || len(filenames) != 4 {
		t.Fatalf("wrong staged file set: %v, %v", filenames, err)
	}
	for file, expected := range map[string][]byte{"snapshot.json": snapshot, "dependency-0": dieline, "dependency-1": pcb} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(got) != string(expected) {
			t.Fatalf("staged %s differs: %v", file, err)
		}
	}
	assignment, err := os.ReadFile(filepath.Join(dir, "assignment.json"))
	if err != nil || strings.Contains(string(assignment), `"sourcePin":null`) || strings.Contains(string(assignment), "fixture-pairing") {
		t.Fatalf("staged capsule lost wire separation or includes pairing: %v", err)
	}
	if err := client.renew(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if err := client.renew(ctx, claim); err == nil {
		t.Fatal("renewal allowed a changed dependency digest")
	}
	for _, mode := range []int32{1, 2} {
		transferMode.Store(mode)
		if err := stagePackFoamInputs(ctx, client, claim, t.TempDir()); err == nil {
			t.Fatalf("accepted unsafe v2 transfer mode %d", mode)
		}
	}
}

func TestPackFoamV2RejectsMixedOrUnboundedManifests(t *testing.T) {
	hash := strings.Repeat("a", 64)
	dep := func(kind, id, fields string, size int64) foamDependency {
		var row foamDependency
		if err := json.Unmarshal([]byte(`{"kind":"`+kind+`","operationId":"`+id+`","contentHash":"`+hash+`",`+fields+`}`), &row); err != nil {
			t.Fatal(err)
		}
		row.ByteSize = size
		return row
	}
	dieline := dep("dieline", "one", `"assetId":"asset","sourceFormat":"dxf"`, 10<<20)
	pcb := dep("pcb", "two", `"sourcePin":{"designId":"d","boardId":"b","revisionId":"r","sourceSnapshotId":"s","sourceHash":"`+hash+`"}`, 8<<20)
	empty := foamIdentity{ContractVersion: 2, Dependencies: foamWireField[[]foamDependency]{true, []foamDependency{}}}
	if err := empty.validateInputs(1); err != nil {
		t.Fatalf("empty v2 manifest should be explicit and legal: %v", err)
	}
	for name, payload := range map[string]foamIdentity{
		"missing":            {ContractVersion: 2},
		"null":               {ContractVersion: 2, Dependencies: foamWireField[[]foamDependency]{present: true}},
		"legacy source null": {ContractVersion: 2, SourcePin: foamWireField[*foamSource]{present: true}, Dependencies: empty.Dependencies},
		"legacy version":     {ContractVersion: 1, Dependencies: empty.Dependencies},
		"duplicate kind":     {ContractVersion: 2, Dependencies: foamWireField[[]foamDependency]{true, []foamDependency{dieline, dieline}}},
		"wrong order":        {ContractVersion: 2, Dependencies: foamWireField[[]foamDependency]{true, []foamDependency{pcb, dieline}}},
		"over total cap":     {ContractVersion: 2, Dependencies: foamWireField[[]foamDependency]{true, []foamDependency{dieline, pcb}}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := payload.validateInputs(16 << 20); err == nil {
				t.Fatal("accepted invalid v2 manifest")
			}
		})
	}
}
