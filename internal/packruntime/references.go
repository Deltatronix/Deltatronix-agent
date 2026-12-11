package packruntime

import "errors"

const (
	maxReferencePins  = 8
	maxReferenceBytes = 8 << 20
	maxReferenceTotal = 16 << 20
)

type ReferencePin struct {
	OperationIndex int64  `json:"operationIndex"`
	Type           string `json:"type"`
	ByteSize       int64  `json:"byteSize"`
	ContentHash    string `json:"contentHash"`
}

func (i EvaluationInput) ValidateReferences() error {
	if i.References == nil {
		return nil
	}
	if len(i.References) == 0 || len(i.References) > maxReferencePins {
		return errors.New("invalid Pack reference manifest count")
	}
	var total int64
	previous := int64(-1)
	for _, pin := range i.References {
		if pin.OperationIndex <= previous || pin.OperationIndex > maxSafeInteger || !packReferenceType(pin.Type) ||
			pin.ByteSize <= 0 || pin.ByteSize > maxReferenceBytes || !sha.MatchString(pin.ContentHash) {
			return errors.New("invalid ordered Pack reference manifest entry")
		}
		total += pin.ByteSize
		previous = pin.OperationIndex
	}
	if total > maxReferenceTotal {
		return errors.New("Pack reference manifest exceeds total bytes")
	}
	return nil
}

func (p ReferencePin) ValidateBytes(data []byte) error {
	if !matchesPinnedBytes(data, p.ByteSize, p.ContentHash) {
		return errors.New("assignment reference bytes differ")
	}
	return nil
}

func packReferenceType(value string) bool {
	return value == "REFERENCE_ASSEMBLY" || value == "REFERENCE_PCB"
}
