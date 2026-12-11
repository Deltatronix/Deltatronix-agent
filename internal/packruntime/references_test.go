package packruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func referencePinFixture(index int64, raw []byte) ReferencePin {
	sum := sha256.Sum256(raw)
	return ReferencePin{OperationIndex: index, Type: "REFERENCE_ASSEMBLY", ByteSize: int64(len(raw)), ContentHash: hex.EncodeToString(sum[:])}
}

func TestReferenceManifestBoundsAndExactBytes(t *testing.T) {
	raw := []byte(`{"evidence":"synthetic"}`)
	first, second := referencePinFixture(0, raw), referencePinFixture(7, raw)
	full1, full2 := first, second
	full1.ByteSize, full2.ByteSize = maxReferenceBytes, maxReferenceBytes
	for name, input := range map[string][]ReferencePin{
		"empty":       {},
		"duplicate":   {first, first},
		"unsorted":    {second, first},
		"ninth entry": make([]ReferencePin, 9),
		"total cap":   {full1, full2, referencePinFixture(8, raw)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := (EvaluationInput{References: input}).ValidateReferences(); err == nil {
				t.Fatal("invalid reference budget or membership accepted")
			}
		})
	}
	for _, change := range []func(*ReferencePin){
		func(p *ReferencePin) { p.ByteSize = 0 },
		func(p *ReferencePin) { p.ByteSize = maxReferenceBytes + 1 },
		func(p *ReferencePin) { p.ContentHash = strings.ToUpper(p.ContentHash) },
		func(p *ReferencePin) { p.OperationIndex = -1 },
		func(p *ReferencePin) { p.OperationIndex = maxSafeInteger + 1 },
		func(p *ReferencePin) { p.Type = "FOAM_INSERT" },
	} {
		pin := first
		change(&pin)
		if err := (EvaluationInput{References: []ReferencePin{pin}}).ValidateReferences(); err == nil {
			t.Fatal("invalid retained pin accepted")
		}
	}
	for _, input := range [][]ReferencePin{nil, {first, second}, {full1, full2}} {
		if err := (EvaluationInput{References: input}).ValidateReferences(); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.ValidateBytes(raw); err != nil {
		t.Fatal(err)
	}
	if err := first.ValidateBytes([]byte(strings.Replace(string(raw), "synthetic", "incorrect", 1))); err == nil {
		t.Fatal("same-size substituted reference bytes accepted")
	}
}

func TestStructuredReferenceManifestBindsCurrentAuthority(t *testing.T) {
	assignment, _, caller, approval, trust, now := structuredAssignmentFixture(t)
	approval.Input.References = []ReferencePin{referencePinFixture(0, []byte(`{}`))}
	assignment.Input = approval.Input
	wire := marshalStructuredTest(t, assignment)
	got, err := ValidateStructuredAssignmentMetadata(wire, caller, approval, trust, now)
	if err != nil || !got.Input.Equal(approval.Input) {
		t.Fatal("declared manifest refused", err)
	}
	preflight := StructuredJobAdmission{JobID: assignment.Fence.JobID, Attempt: 1, RuntimeID: trust.ArtifactID, Input: approval.Input}
	admitted, err := DecodeStructuredJobAdmission(marshalStructuredTest(t, preflight))
	if err != nil || !admitted.Input.Equal(approval.Input) {
		t.Fatal("exact preflight manifest refused", err)
	}
	bare := approval
	bare.Input.References = nil
	if _, err := ValidateStructuredAssignmentMetadata(wire, caller, bare, trust, now); err == nil {
		t.Fatal("assignment enlarged the approved input")
	}
	manifest, _ := json.Marshal(approval.Input.References)
	for _, replacement := range []string{"null", "[]", strings.Replace(string(manifest), "ASSEMBLY", "PCB", 1), strings.Replace(string(manifest), `"operationIndex":0`, `"operationIndex":0,"path":"elsewhere"`, 1)} {
		mutated := []byte(strings.Replace(string(wire), string(manifest), replacement, 1))
		if _, err := ValidateStructuredAssignmentMetadata(mutated, caller, approval, trust, now); err == nil {
			t.Fatal("changed retained manifest accepted")
		}
	}
	v1, _, v1Caller, v1Approval, v1Trust := assignmentFixture(t)
	v1WithNull := strings.Replace(string(v1), `"input":{`, `"input":{"references":null,`, 1)
	if _, err := ValidateAssignmentMetadata([]byte(v1WithNull), v1Caller, v1Approval, v1Trust); err == nil {
		t.Fatal("contract 1 accepted a reference field")
	}
}

func TestStructuredMeasuredReceiptNeedsDeclaredRowAndCalibratedCavity(t *testing.T) {
	assignment, _, caller, approval, trust, now := structuredAssignmentFixture(t)
	approval.Input.References = []ReferencePin{referencePinFixture(0, []byte(`{}`))}
	row := `{"operationIndex":0,"type":"REFERENCE_ASSEMBLY","state":"measured","fit":"clearance_low","operationStatus":"INCOMPLETE","sideClearanceMm":{"minX":0,"maxX":2,"minY":1.5,"maxY":2,"minZ":2,"maxZ":2}}`
	details := strings.Replace(structuredResultFixture, `{"operationIndex":0,"type":"REFERENCE_ASSEMBLY","state":"unavailable"}`, row, 1)
	envelope := EvaluationResult{2, assignment.Action, assignment.Fence, approval.Input, json.RawMessage(details)}
	data := marshalStructuredTest(t, envelope)
	if _, err := ValidateStructuredEvaluationResult(data, caller, approval, trust, now); err != nil {
		t.Fatal("authorized measured result refused", err)
	}
	for _, bad := range []string{
		strings.Replace(details, `"operationIndex":0`, `"operationIndex":1`, 1),
		strings.Replace(details, "REFERENCE_ASSEMBLY", "REFERENCE_PCB", 1),
		strings.Replace(details, `"minX":0,`, "", 1),
		strings.Replace(details, `"minX":0`, `"minX":null`, 1),
		strings.Replace(details, `"minX":0`, `"minX":1e999`, 1),
		strings.Replace(details, "clearance_low", "exact", 1),
		strings.Replace(details, "INCOMPLETE", "saved", 1),
		strings.Replace(details, `"calibratedForFit":true`, `"calibratedForFit":false`, 1),
		strings.Replace(details, row, row+","+row, 1),
	} {
		envelope.Result = json.RawMessage(bad)
		if _, err := ValidateStructuredEvaluationResult(marshalStructuredTest(t, envelope), caller, approval, trust, now); err == nil {
			t.Fatal("unsupported measured result accepted")
		}
	}
}
