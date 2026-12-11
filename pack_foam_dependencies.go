package main

import (
	"encoding/json"
	"errors"
	"unicode/utf16"
)

const packFoamDielineBytes = 10 << 20
const packFoamTotalInputBytes = 32 << 20

type foamDependency struct {
	Kind         string                `json:"kind"`
	OperationID  string                `json:"operationId"`
	ContentHash  string                `json:"contentHash"`
	ByteSize     int64                 `json:"byteSize"`
	AssetID      foamWireField[string] `json:"assetId,omitzero"`
	SourceFormat foamWireField[string] `json:"sourceFormat,omitzero"`
	SourcePin    json.RawMessage       `json:"sourcePin,omitempty"`
}

type foamPCBMeasurement struct {
	VariantID string `json:"variantId"`
	Digest    string `json:"digest"`
}

type foamPCBSource struct {
	DesignID          string                             `json:"designId"`
	BoardID           string                             `json:"boardId"`
	RevisionID        string                             `json:"revisionId"`
	SourceSnapshotID  string                             `json:"sourceSnapshotId"`
	SourceHash        string                             `json:"sourceHash"`
	MeasuredOccupancy foamWireField[*foamPCBMeasurement] `json:"measuredOccupancy,omitzero"`
}

func (job *foamIdentity) validateInputs(snapshotBytes int64) error {
	if job.ContractVersion == 1 {
		pin := job.SourcePin.value
		if job.Dependencies.present || pin != nil && (pin.Output.Format != "json" ||
			pin.Output.ByteSize < 1 || pin.Output.ByteSize > packFoamOccupancyBytes || !packHTTPHash.MatchString(pin.Output.ContentHash)) {
			return errors.New("Pack foam retained source receipt is invalid")
		}
		return nil
	}

	dependencies := job.Dependencies.value
	if job.ContractVersion != 2 || job.SourcePin.present || dependencies == nil || len(dependencies) > 3 {
		return errors.New("Pack foam dependency manifest is invalid")
	}
	order, total := 0, snapshotBytes
	operations := make(map[string]bool, len(dependencies))
	for i := range dependencies {
		dep := &dependencies[i]
		if dep.OperationID == "" || len(utf16.Encode([]rune(dep.OperationID))) > 256 ||
			operations[dep.OperationID] || dep.ByteSize < 1 || !packHTTPHash.MatchString(dep.ContentHash) {
			return errors.New("Pack foam dependency identity is invalid")
		}
		rank := dep.verifySource()
		if rank <= order {
			return errors.New("Pack foam dependency source or order is invalid")
		}
		order = rank
		operations[dep.OperationID] = true
		total += dep.ByteSize
	}
	if total > packFoamTotalInputBytes {
		return errors.New("Pack foam inputs exceed their combined byte limit")
	}
	return nil
}

// Verify the typed source pin and normalize its JSON before comparing echoes;
// HTTP and the capsule may serialize the same object with different key order.
func (d *foamDependency) verifySource() int {
	if d.Kind == "dieline" {
		id, format := d.AssetID.value, d.SourceFormat.value
		if len(d.SourcePin) != 0 || !packHTTPID.MatchString(id) || id == "pending" ||
			(packHTTPHash.MatchString(id) && id != d.ContentHash) ||
			(format != "svg" && format != "dxf") || d.ByteSize > packFoamDielineBytes {
			return 0
		}
		return 1
	}
	if d.AssetID.present || d.SourceFormat.present || d.ByteSize > packFoamOccupancyBytes {
		return 0
	}
	var pin any
	var rank int
	switch d.Kind {
	case "pcb":
		var pcb foamPCBSource
		if decodePackHTTP(d.SourcePin, &pcb) != nil ||
			!foamSourceIDs(pcb.DesignID, pcb.BoardID, pcb.RevisionID, pcb.SourceSnapshotID) ||
			!packHTTPHash.MatchString(pcb.SourceHash) {
			return 0
		}
		measured := pcb.MeasuredOccupancy
		if measured.present && (measured.value == nil || !packHTTPID.MatchString(measured.value.VariantID) ||
			!packHTTPHash.MatchString(measured.value.Digest)) {
			return 0
		}
		pin, rank = pcb, 2
	case "shape":
		var shape foamSource
		if decodePackHTTP(d.SourcePin, &shape) != nil ||
			!foamSourceIDs(shape.AssemblyID, shape.JobID, shape.SourceSnapshotID, shape.Output.FileID) ||
			shape.Revision < 0 || shape.Revision > 9007199254740991 ||
			!packHTTPHash.MatchString(shape.SourceHash) || !packHTTPHash.MatchString(shape.ClosureHash) ||
			!packHTTPHash.MatchString(shape.PayloadHash) || shape.RuntimeArtifactID == "" ||
			len(utf16.Encode([]rune(shape.RuntimeArtifactID))) > 256 || shape.Output.Format != "json" ||
			shape.Output.ContentHash != d.ContentHash || shape.Output.ByteSize != d.ByteSize {
			return 0
		}
		pin, rank = shape, 3
	default:
		return 0
	}
	normalized, err := json.Marshal(pin)
	if err != nil {
		return 0
	}
	d.SourcePin = normalized
	return rank
}

func foamSourceIDs(ids ...string) bool {
	for _, id := range ids {
		if !packHTTPID.MatchString(id) {
			return false
		}
	}
	return true
}
