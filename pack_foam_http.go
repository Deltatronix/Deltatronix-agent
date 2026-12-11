package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	ContractVersion int          `json:"contractVersion"`
	Action          string       `json:"action"`
	Fence           foamFence    `json:"fence"`
	Revision        foamRevision `json:"revision"`
	InsertID        string       `json:"insertId"`
	SourcePin       *foamSource  `json:"sourcePin"`
}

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

func (c packFoamHTTP) request(ctx context.Context, method, suffix, lease string, status int, limit int64, body []byte, receipt string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/compute/pack-foam-jobs/"+suffix, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept-Encoding", "identity")
	if lease != "" {
		req.Header.Set("X-Pack-Foam-Lease", lease)
	}
	if receipt != "" {
		req.Header.Set("Content-Type", "application/zip")
		req.Header.Set("X-Pack-Foam-Receipt", receipt)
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
	noStore := false
	for _, directive := range strings.Split(res.Header.Get("Cache-Control"), ",") {
		if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
			noStore = true
		}
	}
	if !noStore {
		return nil, errors.New("Pack foam response must be no-store")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("Pack foam response exceeds its limit")
	}
	return data, nil
}

func (c packFoamHTTP) claim(ctx context.Context, profile packFoamProfile) (*foamClaim, error) {
	data, err := c.request(ctx, http.MethodPost, "claim", "", 200, packFoamMetadataBytes, nil, "")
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
	if claim.ContractVersion != 1 || claim.Action != packFoamAction || fence.AgentID != profile.AgentID || fence.RuntimeID != profile.ArtifactID ||
		fence.Attempt < 1 || fence.Attempt > 2 || !packHTTPID.MatchString(fence.JobID) || !packHTTPLease.MatchString(fence.LeaseID) ||
		revision.ProjectID != profile.ProjectID || revision.PackID != profile.PackID || revision.Version < 1 || !packHTTPID.MatchString(revision.SnapshotID) ||
		!packHTTPHash.MatchString(revision.ContentHash) || claim.SnapshotBytes < 1 || claim.SnapshotBytes > packFoamSnapshotBytes ||
		len(claim.InsertID) < 1 || len(claim.InsertID) > 1024 || len(claim.DocumentName) < 1 || len(claim.DocumentName) > 1024 ||
		claim.DeadlineAt > now.Add(2*time.Minute).UnixMilli() || claim.LeaseExpiresAt <= now.UnixMilli() || claim.LeaseExpiresAt > claim.DeadlineAt {
		return nil, errors.New("Pack foam assignment is outside the independently approved scope")
	}
	if pin := claim.SourcePin; pin != nil && (pin.Output.Format != "json" || pin.Output.ByteSize < 1 || pin.Output.ByteSize > packFoamOccupancyBytes || !packHTTPHash.MatchString(pin.Output.ContentHash)) {
		return nil, errors.New("Pack foam retained source receipt is invalid")
	}
	return claim, nil
}

func (c packFoamHTTP) input(ctx context.Context, fence foamFence, kind string, count int64, hash string) ([]byte, error) {
	data, err := c.request(ctx, http.MethodGet, fence.JobID+"/"+kind, fence.LeaseID, 200, count, nil, "")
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
	data, err := c.request(ctx, http.MethodPost, claim.Fence.JobID+"/renew", claim.Fence.LeaseID, 200, 4096, nil, "")
	if err != nil {
		return err
	}
	var renewal struct {
		LeaseExpiresAt int64 `json:"leaseExpiresAt"`
	}
	if decodePackHTTP(data, &renewal) != nil || renewal.LeaseExpiresAt < claim.LeaseExpiresAt || renewal.LeaseExpiresAt > claim.DeadlineAt || renewal.LeaseExpiresAt <= time.Now().UnixMilli() {
		return errors.New("Pack foam lease renewal is invalid")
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
	_, err = c.request(ctx, http.MethodPost, receipt.Fence.JobID+"/result", receipt.Fence.LeaseID, 204, 0, archive, encoded)
	return err
}
