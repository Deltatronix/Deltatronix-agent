package packruntime

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func structuredAssignmentFixture(t *testing.T) (EvaluationAssignment, []byte, Principal, AssignmentApproval, Trust, time.Time) {
	t.Helper()
	data, snapshot, caller, approval, trust := assignmentFixture(t)
	var assignment EvaluationAssignment
	if err := json.Unmarshal(data, &assignment); err != nil {
		t.Fatal(err)
	}
	approval.Fence.RuntimeID = "pack-readonly-v2-" + strings.Repeat("a", 64)
	trust.ArtifactID = approval.Fence.RuntimeID
	assignment.ContractVersion = 2
	assignment.Fence = approval.Fence
	return assignment, snapshot, caller, approval, trust, time.UnixMilli(approval.Fence.ExpiresAt - 1)
}

func marshalStructuredTest(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStructuredAssignmentRequiresExactCurrentV2Pins(t *testing.T) {
	assignment, snapshot, caller, approval, trust, now := structuredAssignmentFixture(t)
	data := marshalStructuredTest(t, assignment)
	got, err := ValidateStructuredAssignmentMetadata(data, caller, approval, trust, now)
	if err != nil || got.Fence != approval.Fence || !got.Input.Equal(approval.Input) {
		t.Fatalf("structured assignment: %+v %v", got, err)
	}
	if err := ValidateSnapshotBytes(snapshot, got.Input); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSnapshotBytes(append(snapshot, '\n'), got.Input); err == nil {
		t.Fatal("snapshot validation ignored added whitespace")
	}
	if _, err := ValidateAssignmentMetadata(data, caller, approval, trust); err == nil {
		t.Fatal("V1 metadata selector accepted V2")
	}
	v1, _, v1Caller, v1Approval, v1Trust := assignmentFixture(t)
	if _, err := ValidateStructuredAssignmentMetadata(v1, v1Caller, v1Approval, v1Trust, now); err == nil {
		t.Fatal("V2 metadata selector accepted V1")
	}
	if _, err := ValidateStructuredAssignmentMetadata(data, caller, approval, trust, now.Add(time.Millisecond)); err == nil {
		t.Fatal("expired assignment accepted")
	}
	zero := approval
	zero.Input.Version = 0
	versionZero := strings.NewReplacer(`"version":7`, `"version":0`, `"revision":7`, `"revision":0`, `"revision":"7"`, `"revision":"0"`).Replace(string(data))
	if _, err := ValidateStructuredAssignmentMetadata([]byte(versionZero), caller, zero, trust, now); err != nil {
		t.Fatal("explicit version zero refused", err)
	}
	missingVersion := strings.Replace(versionZero, `"version":0,`, "", 1)
	if _, err := ValidateStructuredAssignmentMetadata([]byte(missingVersion), caller, zero, trust, now); err == nil {
		t.Fatal("missing saved version became zero")
	}
	for name, replace := range map[string][2]string{
		"contract":       {`"contractVersion":2`, `"contractVersion":1`},
		"action":         {`"pack.evaluate_snapshot"`, `"pack.save"`},
		"trimmed ID":     {`"lease-a"`, `" lease-a "`},
		"foreign source": {`"project-a"`, `"project-b"`},
		"wrong runtime":  {"pack-readonly-v2-", "pack-readonly-v1-"},
		"case alias":     {`"agentId":`, `"AgentId":`},
		"duplicate pin":  {`"version":7`, `"version":0,"version":7`},
		"task pin":       {`"revision":7`, `"revision":8`},
		"task alias":     {`"domainId":`, `"DomainId":`},
		"extra field":    {`"attempt":1`, `"attempt":1,"privateKey":"wire-value"`},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.Replace(string(data), replace[0], replace[1], 1)
			if changed == string(data) {
				t.Fatal("mutation did not change assignment")
			}
			if _, err := ValidateStructuredAssignmentMetadata([]byte(changed), caller, approval, trust, now); err == nil {
				t.Fatal("changed assignment accepted")
			}
		})
	}
}

const structuredResultFixture = `{"contractVersion":2,"terminalFoldSolved":true,"cavity":{"sizeMm":[11,12.5,13],"calibratedForFit":true},"operationIssues":[{"code":"REFERENCE_MISSING","severity":"info"}],"cavityIssues":[],"references":[{"operationIndex":0,"type":"REFERENCE_ASSEMBLY","state":"unavailable"}],"omitted":{"operationIssues":0,"cavityIssues":0,"references":0}}`

func TestStructuredEvaluationResultBindsAssetFreeBackendEnvelope(t *testing.T) {
	assignment, _, caller, approval, trust, now := structuredAssignmentFixture(t)
	envelope := EvaluationResult{2, assignment.Action, assignment.Fence, assignment.Input, json.RawMessage(structuredResultFixture)}
	data := marshalStructuredTest(t, envelope)
	got, err := ValidateStructuredEvaluationResult(append(data, '\n'), caller, approval, trust, now)
	if err != nil || !bytes.Equal(marshalStructuredTest(t, got), data) {
		t.Fatalf("structured result did not round-trip: %+v %v", got, err)
	}
	emptyCavity := strings.Replace(structuredResultFixture, `{"sizeMm":[11,12.5,13],"calibratedForFit":true}`, "null", 1)
	mismatchedCavity := strings.ReplaceAll(structuredResultFixture, `"calibratedForFit":true`, `"calibratedForFit":false`)
	mismatchedCavity = strings.ReplaceAll(mismatchedCavity, `"cavityIssues":[]`, `"cavityIssues":[{"code":"CAVITY_DIMENSIONS_MISMATCH","severity":"warning"}]`)
	for _, valid := range []string{emptyCavity, mismatchedCavity} {
		withCavity := envelope
		withCavity.Result = json.RawMessage(valid)
		if _, err := ValidateStructuredEvaluationResult(marshalStructuredTest(t, withCavity), caller, approval, trust, now); err != nil {
			t.Fatal("valid structured cavity state rejected", err)
		}
	}
	for name, replace := range map[string][2]string{
		"outer V1":          {`"contractVersion":2`, `"contractVersion":1`},
		"foreign fence":     {`"agentId":"agent-a"`, `"agentId":"agent-b"`},
		"foreign input":     {`"projectId":"project-a"`, `"projectId":"project-b"`},
		"missing count":     {`"references":0`, `"extra":0`},
		"null count":        {`"references":0`, `"references":null`},
		"negative count":    {`"references":0`, `"references":-1`},
		"unsafe count":      {`"references":0`, `"references":9007199254740992`},
		"inner V1":          {`"result":{"contractVersion":2`, `"result":{"contractVersion":1`},
		"missing field":     {`"terminalFoldSolved":true,`, ""},
		"null bool":         {`"terminalFoldSolved":true`, `"terminalFoldSolved":null`},
		"unknown clearance": {`"state":"unavailable"`, `"state":"unavailable","sideClearanceMm":{}`},
		"measured row":      {`"state":"unavailable"`, `"state":"measured","fit":"envelope_clear","operationStatus":"OK","sideClearanceMm":{"minX":2,"maxX":2,"minY":2,"maxY":2,"minZ":2,"maxZ":2}`},
		"unsolved cavity":   {`"terminalFoldSolved":true`, `"terminalFoldSolved":false`},
		"zero dimension":    {`[11,12.5,13]`, `[11,0,13]`},
		"long dimensions":   {`[11,12.5,13]`, `[11,12.5,13,14]`},
		"calibration":       {`"calibratedForFit":true`, `"calibratedForFit":false`},
		"duplicate state":   {`"state":"unavailable"`, `"state":"measured","state":"unavailable"`},
		"severity":          {`"severity":"info"`, `"severity":"notice"`},
		"issue code":        {`"REFERENCE_MISSING"`, `" reference_missing "`},
		"null array":        {`"cavityIssues":[]`, `"cavityIssues":null`},
		"long list":         {`{"code":"REFERENCE_MISSING","severity":"info"}`, strings.Repeat(`{"code":"A","severity":"info"},`, 64) + `{"code":"A","severity":"info"}`},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.Replace(string(data), replace[0], replace[1], 1)
			if changed == string(data) {
				t.Fatal("mutation did not change receipt")
			}
			if _, err := ValidateStructuredEvaluationResult([]byte(changed), caller, approval, trust, now); err == nil {
				t.Fatal("invalid structured result accepted")
			}
		})
	}
	for _, changed := range [][]byte{append(data, []byte(` {}`)...), append(data, bytes.Repeat([]byte{' '}, fixtureResultBytes)...)} {
		if _, err := ValidateStructuredEvaluationResult(changed, caller, approval, trust, now); err == nil {
			t.Fatal("trailing or unbounded output accepted")
		}
	}
}

func TestStructuredEvaluationResultRefusesOldLeaseAndForeignTrust(t *testing.T) {
	assignment, _, caller, approval, trust, now := structuredAssignmentFixture(t)
	data := marshalStructuredTest(t, EvaluationResult{2, assignment.Action, assignment.Fence, assignment.Input, json.RawMessage(structuredResultFixture)})
	changed := approval
	changed.Fence.Attempt++
	changed.Fence.LeaseID = "lease-b"
	if _, err := ValidateStructuredEvaluationResult(data, caller, changed, trust, now); err == nil {
		t.Fatal("old result accepted after lease retry")
	}
	if _, err := ValidateStructuredEvaluationResult(data, caller, approval, trust, now.Add(time.Millisecond)); err == nil {
		t.Fatal("expired result accepted")
	}
	if _, err := ValidateStructuredEvaluationResult(data, Principal{Kind: "user", ID: "foreign"}, approval, trust, now); err == nil {
		t.Fatal("foreign caller accepted")
	}
	trust.ArtifactID = "pack-readonly-v2-" + strings.Repeat("b", 64)
	if _, err := ValidateStructuredEvaluationResult(data, caller, approval, trust, now); err == nil {
		t.Fatal("result runtime replaced independent trust")
	}
}
