package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/deltatronix/dtx-agent/internal/packruntime"
	"github.com/deltatronix/dtx-agent/internal/runtimeartifact"
)

const packFoamAction = "pack.fabricate_foam_zip"
const packFoamOutputBytes = 4 << 20
const foamKernelHash = "1ca3e3f82855f49a72b1a9c3536670e90f63c98036b519824f5172cdc7562fbe"

var foamGitCommit = regexp.MustCompile(`^[a-f0-9]{40}$`)

type foamRuntimeFile struct {
	Name     string `json:"name"`
	ByteSize int64  `json:"byteSize"`
	SHA256   string `json:"sha256"`
}

type packFoamManifest struct {
	SchemaVersion            int             `json:"schemaVersion"`
	ContractVersion          int             `json:"contractVersion"`
	Domain                   string          `json:"domain"`
	Action                   string          `json:"action"`
	Platform                 string          `json:"platform"`
	DenoVersion              string          `json:"denoVersion"`
	WorkerHostCommit         string          `json:"workerHostCommit"`
	PackCoreVersion          string          `json:"packCoreVersion"`
	PackCommit               string          `json:"packCommit"`
	PackArchiveSHA256        string          `json:"packArchiveSha256"`
	PackDependencyLockSHA256 string          `json:"packDependencyLockSha256"`
	DenoCompilerSHA256       string          `json:"denoCompilerSha256"`
	DenoCompilerStubSHA256   string          `json:"denoCompilerStubSha256"`
	Executable               foamRuntimeFile `json:"executable"`
	Wasm                     foamRuntimeFile `json:"wasm"`
	ArtifactID               string          `json:"artifactId"`
}

type packFoamProfile struct {
	APIURL     string `json:"apiUrl"`
	AgentID    string `json:"agentId"`
	ProjectID  string `json:"projectId"`
	PackID     string `json:"packId"`
	ArtifactID string `json:"artifactId"`
	KeyID      string `json:"keyId"`
	PublicKey  string `json:"publicKey"`
	RuntimeDir string `json:"runtimeDir"`
}

func loadPackFoamProfile(cfg Config) (*packFoamProfile, error) {
	dir, err := agentConfigDir()
	if err != nil {
		return nil, err
	}
	data, err := packruntime.ReadRegularFile(filepath.Join(dir, "pack-foam-runner.json"), 8192)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var profile packFoamProfile
	if decodePackHTTP(data, &profile) != nil || profile.APIURL != cfg.APIURL || profile.AgentID != cfg.AgentID ||
		!packHTTPID.MatchString(profile.AgentID) || !packHTTPID.MatchString(profile.ProjectID) || !packHTTPID.MatchString(profile.PackID) ||
		!packHTTPID.MatchString(profile.KeyID) || !filepath.IsAbs(profile.RuntimeDir) || !filepath.IsAbs(profile.PublicKey) {
		return nil, errors.New("Pack foam runner independent approval is unavailable")
	}
	profile.APIURL, err = packDaemonBase(cfg)
	if err != nil {
		return nil, errors.New("Pack foam runner requires the canonical API or an explicitly isolated loopback profile")
	}
	return &profile, nil
}

func verifyPackFoamManifest(data []byte, profile packFoamProfile, publicKey string) (packFoamManifest, error) {
	var m packFoamManifest
	if !json.Valid(data) {
		return m, errors.New("Invalid Pack foam manifest JSON")
	}
	verified, err := runtimeartifact.Verify(data, profile.KeyID, publicKey)
	if err != nil {
		return m, err
	}
	unsigned, err := runtimeartifact.CanonicalJSON(verified)
	if err != nil {
		return m, err
	}
	if err := decodePackHTTP(unsigned, &m); err != nil {
		return m, err
	}
	if m.SchemaVersion != 1 || !m.reviewedPackFoamSource() || m.Domain != "pack" || m.Action != packFoamAction || m.Platform != "linux-arm64" ||
		m.DenoVersion != "2.9.8" ||
		!foamGitCommit.MatchString(m.WorkerHostCommit) || !packHTTPHash.MatchString(m.PackDependencyLockSHA256) ||
		!packHTTPHash.MatchString(m.DenoCompilerSHA256) || !packHTTPHash.MatchString(m.DenoCompilerStubSHA256) ||
		m.Executable.Name != "pack-foam" || m.Executable.ByteSize < 1 || m.Executable.ByteSize > 128<<20 || !packHTTPHash.MatchString(m.Executable.SHA256) ||
		m.Wasm.Name != "replicad_single.wasm" || m.Wasm.ByteSize != 11877823 || m.Wasm.SHA256 != foamKernelHash ||
		m.ArtifactID != profile.ArtifactID || m.ArtifactID != "pack-foam-v"+strconv.Itoa(m.ContractVersion)+"-"+hashNative([]byte(m.Executable.SHA256+"\n"+m.Wasm.SHA256+"\n")) {
		return m, errors.New("Pack foam descriptor differs from the approved immutable artifact")
	}
	return m, nil
}

func (m packFoamManifest) reviewedPackFoamSource() bool {
	switch m.ContractVersion {
	case 1:
		return m.PackCoreVersion == "0.1.5" &&
			m.PackCommit == "5b74840d685b4578e260e67e490fde6db59ab1e1" &&
			m.PackArchiveSHA256 == "67fcd96a4506d1c4ca4f1851029f6ccd179f418b135e7ed5c448887a4a96d509"
	case 2:
		return m.PackCoreVersion == "0.1.6" &&
			m.WorkerHostCommit == "91092369fb16a9074b205e326f580338bcf9ff75" &&
			m.PackCommit == "18512861fe2457af859fdaa2d7be7bd806607d92" &&
			m.PackArchiveSHA256 == "3bd9050666bc4eedeb9376dd4fe222d2cb8f0994c987b1eaecb9732133e1b0c7"
	default:
		return false
	}
}

func checkedPackFoamManifest(profile packFoamProfile) (packFoamManifest, error) {
	key, err := packruntime.ReadRegularFile(profile.PublicKey, 8192)
	if err != nil {
		return packFoamManifest{}, err
	}
	data, err := packruntime.ReadRegularFile(filepath.Join(profile.RuntimeDir, "descriptor.json"), packruntime.MaxDescriptorBytes)
	if err != nil {
		return packFoamManifest{}, err
	}
	return verifyPackFoamManifest(data, profile, string(key))
}

func stagePackFoamRuntime(profile packFoamProfile, destination string) error {
	m, err := checkedPackFoamManifest(profile)
	if err != nil {
		return err
	}
	if err := copyVerifiedFoamFile(profile.RuntimeDir, destination, m.Executable, 0o555); err != nil {
		return err
	}
	return copyVerifiedFoamFile(profile.RuntimeDir, destination, m.Wasm, 0o444)
}

func copyVerifiedFoamFile(source, destination string, record foamRuntimeFile, mode os.FileMode) error {
	input, err := packruntime.RegularFile(filepath.Join(source, record.Name))
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(filepath.Join(destination, record.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	hash := sha256.New()
	count, copyErr := io.Copy(io.MultiWriter(output, hash), io.LimitReader(input, record.ByteSize+1))
	if err := errors.Join(copyErr, output.Close()); err != nil {
		return err
	}
	if count != record.ByteSize || hex.EncodeToString(hash.Sum(nil)) != record.SHA256 {
		return errors.New("Pack foam runtime length or hash differs from its manifest")
	}
	return nil
}
