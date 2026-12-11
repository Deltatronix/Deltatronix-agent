package packruntime

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestDielineManifestUsesExistingAndCombinedByteCaps(t *testing.T) {
	raw := []byte(`<svg/>`)
	hash := referencePinFixture(0, raw).ContentHash
	legacy := DielinePin{AssetID: "legacy-assets-123", ByteSize: maxDielineBytes, ContentHash: hash}
	ref := ReferencePin{OperationIndex: 1, Type: "REFERENCE_PCB", ByteSize: 6 << 20, ContentHash: hash}
	exact := EvaluationInput{ByteSize: fixtureSnapshotBytes, Dieline: &legacy, References: []ReferencePin{ref}}
	if err := exact.ValidateSidecars(); err != nil {
		t.Fatal("exact combined budget refused", err)
	}
	exact.References[0].ByteSize++
	if err := exact.ValidateSidecars(); err == nil {
		t.Fatal("oversized combined input accepted")
	}
	if err := (EvaluationInput{ByteSize: fixtureSnapshotBytes + 1, Dieline: &legacy}).ValidateSidecars(); err == nil {
		t.Fatal("oversized snapshot accepted with a dieline")
	}
	for _, mutate := range []func(*DielinePin){
		func(pin *DielinePin) { pin.AssetID = "pending" },
		func(pin *DielinePin) { pin.AssetID = "../source" },
		func(pin *DielinePin) { pin.AssetID = strings.Repeat("x", 129) },
		func(pin *DielinePin) { pin.AssetID = strings.Repeat("a", 64) },
		func(pin *DielinePin) { pin.ByteSize = 0 },
		func(pin *DielinePin) { pin.ByteSize = maxDielineBytes + 1 },
		func(pin *DielinePin) { pin.ContentHash = strings.ToUpper(hash) },
	} {
		pin := legacy
		mutate(&pin)
		if err := (EvaluationInput{ByteSize: fixtureSnapshotBytes, Dieline: &pin}).ValidateSidecars(); err == nil {
			t.Fatal("invalid dieline pin accepted")
		}
	}
	current := DielinePin{AssetID: hash, ByteSize: int64(len(raw)), ContentHash: hash}
	if err := (EvaluationInput{ByteSize: fixtureSnapshotBytes, Dieline: &current}).ValidateSidecars(); err != nil {
		t.Fatal("hash-shaped saved locator refused", err)
	}
	if err := current.ValidateBytes(raw); err != nil {
		t.Fatal(err)
	}
	if err := current.ValidateBytes([]byte(`<foo/>`)); err == nil {
		t.Fatal("same-size substituted dieline was accepted")
	}
}

func TestDielineWorkerQualificationKeepsPriorReleaseTuples(t *testing.T) {
	for _, tc := range []struct {
		core, commit                   string
		portable, references, dielines bool
	}{
		{"0.1.5", structuredWorkerHostCommit, true, false, false},
		{"0.1.6", StructuredRetainedWorkerHostCommit, true, true, false},
		{"0.1.6", StructuredDielineWorkerHostCommit, true, true, true},
		{"0.1.5", StructuredDielineWorkerHostCommit, false, false, false},
		{"0.1.6", strings.Repeat("a", 40), false, false, false},
		{"0.1.8", "a58661454d5465b884d9c0edcc271abd19e16074", true, true, true},
		{"0.1.7", "a58661454d5465b884d9c0edcc271abd19e16074", false, false, false},
		{"0.1.6", "a58661454d5465b884d9c0edcc271abd19e16074", false, false, false},
		{"0.1.8", StructuredDielineWorkerHostCommit, false, false, false},
	} {
		d := Descriptor{SchemaVersion: 2, PackCoreVersion: tc.core, WorkerHostCommit: tc.commit, Platform: runtime.GOOS + "-" + runtime.GOARCH}
		if d.ReviewedPortableWorker() != tc.portable || d.SupportsStructuredReferences() != tc.references || d.SupportsStructuredDieline() != tc.dielines {
			t.Fatal("reviewed worker has the wrong scope", tc)
		}
	}
}

func TestStructuredDielinePinBindsApprovedInputAndReceipt(t *testing.T) {
	assignment, _, caller, approval, trust, now := structuredAssignmentFixture(t)
	raw := []byte(`<svg/>`)
	pin := DielinePin{AssetID: "legacy-asset-a", ByteSize: int64(len(raw)), ContentHash: referencePinFixture(0, raw).ContentHash}
	approval.Input.Dieline = &pin
	assignment.Input = approval.Input
	wire := marshalStructuredTest(t, assignment)
	got, err := ValidateStructuredAssignmentMetadata(wire, caller, approval, trust, now)
	if err != nil || !got.Input.Equal(approval.Input) {
		t.Fatal("declared dieline refused", err)
	}
	preflight := StructuredJobAdmission{JobID: assignment.Fence.JobID, Attempt: 1, RuntimeID: trust.ArtifactID, Input: approval.Input}
	admitted, err := DecodeStructuredJobAdmission(marshalStructuredTest(t, preflight))
	if err != nil || !admitted.Input.Equal(approval.Input) {
		t.Fatal("exact preflight dieline refused", err)
	}
	receipt := EvaluationResult{2, assignment.Action, assignment.Fence, approval.Input, json.RawMessage(structuredResultFixture)}
	if _, err := ValidateStructuredEvaluationResult(marshalStructuredTest(t, receipt), caller, approval, trust, now); err != nil {
		t.Fatal("exact receipt dieline refused", err)
	}
	unbound := approval
	unbound.Input.Dieline = nil
	if _, err := ValidateStructuredAssignmentMetadata(wire, caller, unbound, trust, now); err == nil {
		t.Fatal("enlarged input accepted as an assignment")
	}
	if _, err := ValidateStructuredEvaluationResult(marshalStructuredTest(t, receipt), caller, unbound, trust, now); err == nil {
		t.Fatal("enlarged input accepted as a receipt")
	}
	pinJSON := string(marshalStructuredTest(t, pin))
	for _, replacement := range []string{
		"null", `{}`,
		strings.Replace(pinJSON, "legacy-asset-a", "other-asset-a", 1),
		strings.Replace(pinJSON, `"assetId":`, `"mime":"image/svg+xml","assetId":`, 1),
	} {
		data := []byte(strings.Replace(string(wire), pinJSON, replacement, 1))
		if _, err := ValidateStructuredAssignmentMetadata(data, caller, approval, trust, now); err == nil {
			t.Fatal("changed dieline accepted")
		}
	}
	v1, _, v1Caller, v1Approval, v1Trust := assignmentFixture(t)
	data := []byte(strings.Replace(string(v1), `"input":{`, `"input":{"dieline":null,`, 1))
	if _, err := ValidateAssignmentMetadata(data, v1Caller, v1Approval, v1Trust); err == nil {
		t.Fatal("contract 1 accepted a dieline field")
	}
}

func TestStructuredDielineByteFailuresPrecedeWorkerStaging(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("portable worker process supervisor requires macOS or Linux")
	}
	assignment, snapshot, caller, approval, trust, _ := structuredAssignmentFixture(t)
	raw := []byte(`<svg/>`)
	pin := DielinePin{AssetID: "saved-asset", ByteSize: int64(len(raw)), ContentHash: referencePinFixture(0, raw).ContentHash}
	for _, mode := range []string{"missing dieline", "changed dieline", "unapproved bytes"} {
		t.Run(mode, func(t *testing.T) {
			current := approval
			data := raw
			switch mode {
			case "missing dieline":
				current.Input.Dieline = &pin
				data = nil
			case "changed dieline":
				current.Input.Dieline = &pin
				data = []byte(`<foo/>`)
			}
			assignment.Input = current.Input
			wire := marshalStructuredTest(t, assignment)
			_, err := RunStructuredAssignment(context.Background(), nil, "missing-worker", wire, snapshot, data, nil, caller, current, trust)
			if err == nil || !strings.Contains(err.Error(), "assignment dieline bytes") {
				t.Fatal("unapproved dieline reached worker staging", err)
			}
		})
	}
}
