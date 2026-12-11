package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"
)

const packFoamMetadataBytes = 16 << 10
const packFoamSnapshotBytes = 16 << 20
const packFoamOccupancyBytes = 8 << 20

type foamFence struct {
	JobID     string `json:"jobId"`
	Attempt   int    `json:"attempt"`
	LeaseID   string `json:"leaseId"`
	AgentID   string `json:"agentId"`
	RuntimeID string `json:"runtimeId"`
}

type foamRevision struct {
	ProjectID   string `json:"projectId"`
	PackID      string `json:"packId"`
	Version     int64  `json:"version"`
	SnapshotID  string `json:"snapshotId"`
	ContentHash string `json:"contentHash"`
}

type foamSource struct {
	AssemblyID        string `json:"assemblyId"`
	JobID             string `json:"jobId"`
	Revision          int64  `json:"revision"`
	SourceSnapshotID  string `json:"sourceSnapshotId"`
	SourceHash        string `json:"sourceHash"`
	ClosureHash       string `json:"closureHash"`
	RuntimeArtifactID string `json:"runtimeArtifactId"`
	PayloadHash       string `json:"payloadHash"`
	Output            struct {
		FileID      string `json:"fileId"`
		Format      string `json:"format"`
		ContentHash string `json:"contentHash"`
		ByteSize    int64  `json:"byteSize"`
	} `json:"output"`
}

type foamIdentity struct {
	ContractVersion int                             `json:"contractVersion"`
	Action          string                          `json:"action"`
	Fence           foamFence                       `json:"fence"`
	Revision        foamRevision                    `json:"revision"`
	InsertID        string                          `json:"insertId"`
	SourcePin       foamWireField[*foamSource]      `json:"sourcePin,omitzero"`
	Dependencies    foamWireField[[]foamDependency] `json:"dependencies,omitzero"`
}

// Distinguish an absent variant field from null, including V1's null sourcePin
// and V2's required dependencies array (which may be empty).
type foamWireField[T any] struct {
	present bool
	value   T
}

func (f *foamWireField[T]) UnmarshalJSON(data []byte) error {
	f.present = true
	return decodePackHTTP(data, &f.value)
}

func (f foamWireField[T]) MarshalJSON() ([]byte, error) { return json.Marshal(f.value) }
func (f foamWireField[T]) IsZero() bool                 { return !f.present }

type foamAssignment struct {
	foamIdentity
	DeadlineAt    int64  `json:"deadlineAt"`
	SnapshotBytes int64  `json:"snapshotBytes"`
	DocumentName  string `json:"documentName"`
}

type foamClaim struct {
	foamAssignment
	LeaseExpiresAt int64 `json:"leaseExpiresAt"`
}

type foamReceipt struct {
	foamIdentity
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
	ByteSize int64  `json:"byteSize"`
}

type packFoamHTTP struct {
	client *http.Client
	base   string
	token  string
}

func (c packFoamHTTP) request(ctx context.Context, method, suffix, lease string, status int, limit int64, body []byte, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/compute/pack-foam-jobs/"+suffix, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept-Encoding", "identity")
	if lease != "" {
		req.Header.Set("X-Pack-Foam-Lease", lease)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("Pack foam lease request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		return nil, fmt.Errorf("Pack foam lease request refused (%d)", res.StatusCode)
	}
	if res.Uncompressed || (res.Header.Get("Content-Encoding") != "" && res.Header.Get("Content-Encoding") != "identity") || res.ContentLength > limit {
		return nil, errors.New("Pack foam response encoding or size is invalid")
	}
	noStore, noTransform := false, false
	for _, directive := range strings.Split(res.Header.Get("Cache-Control"), ",") {
		switch strings.ToLower(strings.TrimSpace(directive)) {
		case "no-store":
			noStore = true
		case "no-transform":
			noTransform = true
		}
	}
	if !noStore {
		return nil, errors.New("Pack foam response must be no-store")
	}
	if strings.Contains(suffix, "/dependency/") {
		mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
		coding := strings.Join(res.Header.Values("Content-Encoding"), ",")
		if !noTransform || err != nil || mediaType != "application/octet-stream" ||
			(coding != "" && coding != "identity") || (res.ContentLength >= 0 && res.ContentLength != limit) {
			return nil, errors.New("Pack foam dependency response differs from the exact binary transfer")
		}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("Pack foam response exceeds its limit")
	}
	return data, nil
}

func (c packFoamHTTP) claim(ctx context.Context, profile packFoamProfile) (*foamClaim, error) {
	version := 1
	var headers map[string]string
	if strings.HasPrefix(profile.ArtifactID, "pack-foam-v2-") {
		version = 2
		headers = map[string]string{"X-Pack-Foam-Runtime": profile.ArtifactID}
	}
	data, err := c.request(ctx, http.MethodPost, "claim", "", 200, packFoamMetadataBytes, nil, headers)
	if err != nil {
		return nil, err
	}
	var response struct {
		Assignment *foamClaim `json:"assignment"`
	}
	if err := decodePackHTTP(data, &response); err != nil {
		return nil, err
	}
	claim := response.Assignment
	if claim == nil {
		return nil, nil
	}
	fence, revision := claim.Fence, claim.Revision
	now := time.Now()
	if claim.ContractVersion != version || claim.Action != packFoamAction || fence.AgentID != profile.AgentID || fence.RuntimeID != profile.ArtifactID ||
		fence.Attempt < 1 || fence.Attempt > 2 || !packHTTPID.MatchString(fence.JobID) || !packHTTPLease.MatchString(fence.LeaseID) ||
		revision.ProjectID != profile.ProjectID || revision.PackID != profile.PackID || revision.Version < 1 || !packHTTPID.MatchString(revision.SnapshotID) ||
		!packHTTPHash.MatchString(revision.ContentHash) || claim.SnapshotBytes < 1 || claim.SnapshotBytes > packFoamSnapshotBytes ||
		len(claim.InsertID) < 1 || len(claim.InsertID) > 1024 || len(claim.DocumentName) < 1 || len(claim.DocumentName) > 1024 ||
		claim.DeadlineAt > now.Add(2*time.Minute).UnixMilli() || claim.LeaseExpiresAt <= now.UnixMilli() || claim.LeaseExpiresAt > claim.DeadlineAt {
		return nil, errors.New("Pack foam assignment is outside the independently approved scope")
	}
	if err := claim.validateInputs(claim.SnapshotBytes); err != nil {
		return nil, err
	}
	// V1 always stages sourcePin:null when the old claim omitted the field.
	claim.SourcePin.present = version == 1
	return claim, nil
}

func (c packFoamHTTP) input(ctx context.Context, fence foamFence, kind string, count int64, hash string) ([]byte, error) {
	data, err := c.request(ctx, http.MethodGet, fence.JobID+"/"+kind, fence.LeaseID, 200, count, nil, nil)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != count || hashNative(data) != hash {
		return nil, errors.New("Pack foam input differs from its pinned revision")
	}
	return data, nil
}

func (c packFoamHTTP) renew(ctx context.Context, claim *foamClaim) error {
	if claim.LeaseExpiresAt <= time.Now().UnixMilli() {
		return errors.New("Pack foam lease expired")
	}
	limit := int64(4096)
	if claim.ContractVersion == 2 {
		limit = packFoamMetadataBytes
	}
	data, err := c.request(ctx, http.MethodPost, claim.Fence.JobID+"/renew", claim.Fence.LeaseID, 200, limit, nil, nil)
	if err != nil {
		return err
	}
	var renewal struct {
		LeaseExpiresAt int64                           `json:"leaseExpiresAt"`
		Dependencies   foamWireField[[]foamDependency] `json:"dependencies,omitzero"`
	}
	if decodePackHTTP(data, &renewal) != nil || renewal.LeaseExpiresAt < claim.LeaseExpiresAt || renewal.LeaseExpiresAt > claim.DeadlineAt || renewal.LeaseExpiresAt <= time.Now().UnixMilli() {
		return errors.New("Pack foam lease renewal is invalid")
	}
	renewed := foamIdentity{ContractVersion: claim.ContractVersion, Dependencies: renewal.Dependencies}
	if renewed.validateInputs(claim.SnapshotBytes) != nil || !reflect.DeepEqual(renewed.Dependencies, claim.Dependencies) {
		return errors.New("Pack foam renewal changed the retained input manifest")
	}
	claim.LeaseExpiresAt = renewal.LeaseExpiresAt
	return nil
}

func (c packFoamHTTP) submit(ctx context.Context, receipt foamReceipt, archive []byte) error {
	metadata, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	encoded := base64.RawURLEncoding.EncodeToString(metadata)
	if len(encoded) > 8192 {
		return errors.New("Pack foam receipt exceeds its header limit")
	}
	_, err = c.request(ctx, http.MethodPost, receipt.Fence.JobID+"/result", receipt.Fence.LeaseID, 204, 0, archive, map[string]string{
		"Content-Type": "application/zip", "X-Pack-Foam-Receipt": encoded,
	})
	return err
}
