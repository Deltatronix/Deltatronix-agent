package packruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"time"
)

const structuredContractVersion = 2
const maxStructuredRows = 64

var structuredIssueCode = regexp.MustCompile(`^[A-Z][A-Z_0-9]{0,63}$`)

// StructuredJobAdmission is the durable owner binding fetched before claim.
type StructuredJobAdmission struct {
	JobID     string          `json:"jobId"`
	Attempt   int64           `json:"attempt"`
	RuntimeID string          `json:"runtimeId"`
	Input     EvaluationInput `json:"input"`
}

func DecodeStructuredJobAdmission(data []byte) (StructuredJobAdmission, error) {
	var admission StructuredJobAdmission
	if len(data) > fixtureMetadataBytes || decodePackJSON(data, &admission, structuredContractVersion) != nil {
		return StructuredJobAdmission{}, errors.New("invalid structured Pack job admission")
	}
	if err := admission.Input.ValidateSidecars(); err != nil {
		return StructuredJobAdmission{}, err
	}
	return admission, nil
}

type structuredIssue struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
}

// RunStructuredAssignment executes one signed portable worker against the admitted
// snapshot, optional imported dieline, and the verified reference bytes in manifest order.
func RunStructuredAssignment(ctx context.Context, descriptor []byte, binary string, assignment, snapshot, dieline []byte, references [][]byte, caller Principal, approved AssignmentApproval, trust Trust) (json.RawMessage, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, errors.New("fixture process supervision currently requires macOS or Linux")
	}
	ctx, stop := context.WithTimeout(ctx, fixtureWall)
	defer stop()
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(approved.Fence.ExpiresAt))
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := ValidateStructuredAssignmentMetadata(assignment, caller, approved, trust, time.Now()); err != nil {
		return nil, err
	}
	if err := ValidateSnapshotBytes(snapshot, approved.Input); err != nil {
		return nil, err
	}
	files := map[string][]byte{"assignment.json": assignment, "snapshot.json": snapshot}
	if pin := approved.Input.Dieline; pin != nil {
		if err := pin.ValidateBytes(dieline); err != nil {
			return nil, err
		}
		files[structuredDielineFile] = dieline
	} else if len(dieline) != 0 {
		return nil, errors.New("assignment dieline bytes lack an approved pin")
	}
	if len(references) != len(approved.Input.References) {
		return nil, errors.New("assignment reference bytes do not match the manifest")
	}
	var retained map[int64][]byte
	if len(references) != 0 {
		retained = make(map[int64][]byte, len(references))
		for i, pin := range approved.Input.References {
			if err := pin.ValidateBytes(references[i]); err != nil {
				return nil, err
			}
			retained[pin.OperationIndex] = references[i]
		}
	}
	authority, err := json.Marshal(struct {
		ContractVersion int    `json:"contractVersion"`
		Action          string `json:"action"`
		AssignmentApproval
	}{structuredContractVersion, packEvaluationAction, approved})
	if err != nil {
		return nil, err
	}
	data, err := runVerifiedPackWorker(ctx, descriptor, binary, trust, files, retained, structuredContractVersion, "--authority="+string(authority))
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := ValidateStructuredEvaluationResult(data, caller, approved, trust, time.Now()); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(data)), nil
}

type structuredReferenceResult struct {
	OperationIndex  int64  `json:"operationIndex"`
	Type            string `json:"type"`
	State           string `json:"state"`
	Fit             string `json:"fit,omitempty"`
	OperationStatus string `json:"operationStatus,omitempty"`
	SideClearanceMM *struct {
		MinX float64 `json:"minX"`
		MaxX float64 `json:"maxX"`
		MinY float64 `json:"minY"`
		MaxY float64 `json:"maxY"`
		MinZ float64 `json:"minZ"`
		MaxZ float64 `json:"maxZ"`
	} `json:"sideClearanceMm,omitempty"`
}

// These fields mirror Pack's structured evaluation receipt.
type structuredEvaluation struct {
	ContractVersion    int  `json:"contractVersion"`
	TerminalFoldSolved bool `json:"terminalFoldSolved"`
	Cavity             *struct {
		SizeMM           []float64 `json:"sizeMm"`
		CalibratedForFit bool      `json:"calibratedForFit"`
	} `json:"cavity"`
	OperationIssues []structuredIssue           `json:"operationIssues"`
	CavityIssues    []structuredIssue           `json:"cavityIssues"`
	References      []structuredReferenceResult `json:"references"`
	Omitted         struct {
		OperationIssues int64 `json:"operationIssues"`
		CavityIssues    int64 `json:"cavityIssues"`
		References      int64 `json:"references"`
	} `json:"omitted"`
}

// ValidateStructuredAssignmentMetadata checks the offline contract 2 wire before
// reading a snapshot. The caller supplies its current pins and release selection.
func ValidateStructuredAssignmentMetadata(data []byte, caller Principal, approved AssignmentApproval, trust Trust, now time.Time) (EvaluationAssignment, error) {
	if err := validateStructuredExpiry(approved.Fence, now); err != nil {
		return EvaluationAssignment{}, err
	}
	return validateAssignmentMetadata(data, caller, approved, trust, structuredContractVersion)
}

// ValidateStructuredEvaluationResult decodes a bounded offline receipt. Approval
// must be current and independently supplied by the lease owner. This check
// cannot consume a lease or make a repeated submission idempotent.
func ValidateStructuredEvaluationResult(data []byte, caller Principal, approved AssignmentApproval, trust Trust, now time.Time) (EvaluationResult, error) {
	if err := validateStructuredExpiry(approved.Fence, now); err != nil {
		return EvaluationResult{}, err
	}
	if err := validateApprovedAssignment(caller, approved, trust, structuredContractVersion); err != nil {
		return EvaluationResult{}, err
	}
	var result EvaluationResult
	if len(data) > fixtureResultBytes || decodePackJSON(data, &result, structuredContractVersion) != nil {
		return EvaluationResult{}, errors.New("invalid bounded structured Pack result")
	}
	if result.ContractVersion != structuredContractVersion || result.Action != packEvaluationAction || result.Fence != approved.Fence || !result.Input.Equal(approved.Input) {
		return EvaluationResult{}, errors.New("structured result differs from independently approved current pins")
	}
	if err := validateStructuredDetails(result.Result, approved.Input.References); err != nil {
		return EvaluationResult{}, err
	}
	return result, nil
}

func validateStructuredExpiry(fence EvaluationFence, now time.Time) error {
	if now.IsZero() || now.UnixMilli() >= fence.ExpiresAt {
		return errors.New("structured Pack evaluation lease is no longer current")
	}
	return nil
}

func validateStructuredDetails(data json.RawMessage, references []ReferencePin) error {
	var details structuredEvaluation
	invalid := errors.New("invalid asset-free structured Pack evaluation")
	if len(references) != 0 {
		invalid = errors.New("invalid retained structured Pack evaluation")
	}
	if decodePackJSON(data, &details, structuredContractVersion) != nil || details.ContractVersion != structuredContractVersion {
		return invalid
	}
	for _, list := range [][]structuredIssue{details.OperationIssues, details.CavityIssues} {
		if list == nil || len(list) > maxStructuredRows {
			return invalid
		}
		for _, issue := range list {
			if !structuredIssueCode.MatchString(issue.Code) || (issue.Severity != "error" && issue.Severity != "warning" && issue.Severity != "info") {
				return invalid
			}
		}
	}
	omitted := details.Omitted
	for _, count := range []int64{omitted.OperationIssues, omitted.CavityIssues, omitted.References} {
		if count < 0 || count > maxSafeInteger {
			return invalid
		}
	}
	if details.References == nil || len(details.References) > maxStructuredRows {
		return invalid
	}
	seen := map[int64]bool{}
	for _, row := range details.References {
		if row.OperationIndex < 0 || row.OperationIndex > maxSafeInteger || !packReferenceType(row.Type) {
			return invalid
		}
		if len(references) != 0 && seen[row.OperationIndex] {
			return invalid
		}
		seen[row.OperationIndex] = true
		switch row.State {
		case "unavailable":
			if row.Fit != "" || row.OperationStatus != "" || row.SideClearanceMM != nil {
				return invalid
			}
		case "measured":
			pinned := slices.ContainsFunc(references, func(pin ReferencePin) bool {
				return row.OperationIndex == pin.OperationIndex && row.Type == pin.Type
			})
			if !pinned || details.Cavity == nil || !details.Cavity.CalibratedForFit || row.SideClearanceMM == nil ||
				(row.Fit != "envelope_clear" && row.Fit != "clearance_low" && row.Fit != "envelope_collision") ||
				(row.OperationStatus != "OK" && row.OperationStatus != "INCOMPLETE" && row.OperationStatus != "ERROR") {
				return invalid
			}
		default:
			return invalid
		}
	}
	if cavity := details.Cavity; cavity != nil {
		hasCavityIssue := len(details.CavityIssues) > 0 || omitted.CavityIssues > 0
		if !details.TerminalFoldSolved || cavity.CalibratedForFit == hasCavityIssue || len(cavity.SizeMM) != 3 {
			return invalid
		}
		for _, mm := range cavity.SizeMM {
			if mm <= 0 {
				return invalid
			}
		}
		for _, issue := range details.CavityIssues {
			if issue.Code != "CAVITY_DIMENSIONS_MISMATCH" {
				return invalid
			}
		}
	}
	return nil
}

func decodePackJSON(data []byte, out any, version int) error {
	if err := strictJSON(data, out); err != nil || version != structuredContractVersion {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := rejectDuplicatePackFields(decoder); err != nil {
		return err
	}
	// Go accepts case-folded names and null scalar values. The typed round trip
	// also detects missing fields, including legitimate zero values and null cavity.
	normalized, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var supplied, expected any
	if json.Unmarshal(data, &supplied) != nil || json.Unmarshal(normalized, &expected) != nil || !reflect.DeepEqual(supplied, expected) {
		return errors.New("structured Pack JSON fields must match exactly")
	}
	return nil
}

func rejectDuplicatePackFields(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return errors.New("duplicate structured Pack JSON field")
			}
			seen[name] = true
			if err := rejectDuplicatePackFields(decoder); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := rejectDuplicatePackFields(decoder); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}
