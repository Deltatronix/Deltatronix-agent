package packruntime

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"strings"
	"testing"

	"github.com/deltatronix/dtx-agent/internal/runtimeartifact"
)

func fixture(t *testing.T) (Descriptor, Trust, []byte, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	binary := []byte("local executable fixture, not a production runtime")
	d, err := Build(bytes.NewReader(binary), "darwin-arm64", strings.Repeat("a", 40), "local-test", key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return d, Trust{KeyID: "local-test", PublicKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), ArtifactID: d.ArtifactID, Platform: d.Platform}, binary, key
}
func encoded(t *testing.T, d Descriptor) []byte {
	t.Helper()
	b, e := json.Marshal(d)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestSignedDescriptorBindsExactBytesAndScopedTuple(t *testing.T) {
	d, trust, binary, _ := fixture(t)
	got, err := Verify(encoded(t, d), bytes.NewReader(binary), trust)
	if err != nil || got != d {
		t.Fatalf("verify: %v", err)
	}
	for name, change := range map[string]func(*Descriptor){
		"domain":          func(d *Descriptor) { d.Domain = "shape" },
		"action":          func(d *Descriptor) { d.Action = "pack.save" },
		"core":            func(d *Descriptor) { d.PackCoreVersion = "0.2.0" },
		"deno":            func(d *Descriptor) { d.DenoVersion = "2.9.9" },
		"source":          func(d *Descriptor) { d.WorkerHostCommit = strings.Repeat("b", 40) },
		"executable path": func(d *Descriptor) { d.Executable.Name = "../pack-readonly" },
		"platform":        func(d *Descriptor) { d.Platform = "linux-amd64" },
		"hash":            func(d *Descriptor) { d.Executable.SHA256 = strings.Repeat("b", 64) },
		"size":            func(d *Descriptor) { d.Executable.Size++ },
		"artifact":        func(d *Descriptor) { d.ArtifactID = "other" },
		"signer":          func(d *Descriptor) { d.Signature.KeyID = "unreviewed" },
		"algorithm":       func(d *Descriptor) { d.Signature.Algorithm = "none" },
		"signature":       func(d *Descriptor) { d.Signature.ValueBase64 = "AAAA" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := d
			change(&changed)
			if _, err := Verify(encoded(t, changed), bytes.NewReader(binary), trust); err == nil {
				t.Fatal("changed descriptor accepted")
			}
		})
	}
	for _, changed := range [][]byte{append(append([]byte{}, binary...), 0), binary[:len(binary)-1], bytes.Repeat([]byte{'x'}, len(binary))} {
		if _, err := Verify(encoded(t, d), bytes.NewReader(changed), trust); err == nil {
			t.Fatal("changed binary accepted")
		}
	}
}
func TestArtifactIdentityIncludesSourceAndPlatform(t *testing.T) {
	d, _, binary, key := fixture(t)
	for _, input := range [][2]string{{"linux-amd64", strings.Repeat("a", 40)}, {"darwin-arm64", strings.Repeat("b", 40)}} {
		other, err := Build(bytes.NewReader(binary), input[0], input[1], "local-test", key)
		if err != nil || other.ArtifactID == d.ArtifactID {
			t.Fatalf("identity not scoped: %v", err)
		}
	}
}

type unreadable struct{ t *testing.T }

func (r unreadable) Read([]byte) (int, error) {
	r.t.Fatal("read binary before authenticating selection")
	return 0, io.EOF
}
func TestSelectionAndSignatureRefuseBeforeReadingExecutable(t *testing.T) {
	d, trust, _, _ := fixture(t)
	for name, change := range map[string]func(*Trust){
		"missing selection": func(p *Trust) { p.ArtifactID = "" },
		"wrong selection":   func(p *Trust) { p.ArtifactID = "other" },
		"wrong platform":    func(p *Trust) { p.Platform = "linux-arm64" },
		"wrong key ID":      func(p *Trust) { p.KeyID = "other" },
		"malformed key":     func(p *Trust) { p.PublicKeyPEM = "not a key" },
		"other trusted key": func(p *Trust) { _, other, _, _ := fixture(t); p.PublicKeyPEM = other.PublicKeyPEM },
	} {
		t.Run(name, func(t *testing.T) {
			p := trust
			change(&p)
			if _, err := Verify(encoded(t, d), unreadable{t}, p); err == nil {
				t.Fatal("untrusted release accepted")
			}
		})
	}
}
func TestStrictDescriptorHasNoTransferOrExecutionControls(t *testing.T) {
	d, trust, _, _ := fixture(t)
	base := encoded(t, d)
	for _, data := range [][]byte{append(append([]byte{}, base...), []byte(` {}`)...), bytes.Replace(base, []byte(`"schemaVersion":1`), []byte(`"url":"https://untrusted.test","schemaVersion":1`), 1), bytes.Repeat([]byte{'x'}, MaxDescriptorBytes+1)} {
		if _, err := Verify(data, unreadable{t}, trust); err == nil {
			t.Fatal("extra execution controls or unbounded/trailing JSON accepted")
		}
	}
}

func TestStructuredReleaseRequiresIndependentV2SelectionAndSignature(t *testing.T) {
	v1, trust, _, _ := fixture(t)
	const v1ID = "pack-readonly-v1-8281a7dda1d3d3e823023ba38d47d6bb3656bf0bfcb17d94895b02e4ac830a48"
	const v2ID = "pack-readonly-v2-e92ad5945925608b7c8ba68db370a467b8b71edf1e1cfea021121ce93f6cb7a0"
	if v1.ArtifactID != v1ID {
		t.Fatal("V1 canonical release identity changed")
	}
	d := v1
	d.SchemaVersion, d.PackCoreVersion, d.WorkerHostCommit = 2, "0.1.5", structuredWorkerHostCommit
	var err error
	d.ArtifactID, err = artifactID(d)
	if err != nil || d.ArtifactID != v2ID {
		t.Fatal("structured release identity failed to bind the new tuple", err)
	}
	if err := validate(d, 2); err != nil {
		t.Fatal("structured candidate metadata refused", err)
	}
	if _, err := VerifyStructuredRelease(encoded(t, v1), unreadable{t}, trust); err == nil || !strings.Contains(err.Error(), "unsupported Pack release descriptor") {
		t.Fatal("V2 verifier did not reject V1 schema", err)
	}
	trust.ArtifactID = d.ArtifactID
	if _, err := Verify(encoded(t, d), unreadable{t}, trust); err == nil || !strings.Contains(err.Error(), "unsupported Pack release descriptor") {
		t.Fatal("V1 verifier did not reject V2 schema", err)
	}
	if _, err := VerifyStructuredRelease(encoded(t, d), unreadable{t}, trust); err == nil || !strings.Contains(err.Error(), "invalid native runtime signature") {
		t.Fatal("V1 signature did not fail when transplanted into V2", err)
	}
	d.Signature = Signature{}
	if _, err := VerifyStructuredRelease(encoded(t, d), unreadable{t}, trust); err == nil {
		t.Fatal("unsigned structured release accepted")
	}
	for name, change := range map[string]func(*Trust){
		"wrong artifact": func(p *Trust) { p.ArtifactID = v1.ArtifactID },
		"trimmed ID":     func(p *Trust) { p.ArtifactID += " " },
		"wrong platform": func(p *Trust) { p.Platform = "linux-arm64" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := trust
			change(&changed)
			if _, err := VerifyStructuredRelease(encoded(t, d), unreadable{t}, changed); err == nil || !strings.Contains(err.Error(), "reviewed selection") {
				t.Fatal("unreviewed structured selection accepted", err)
			}
		})
	}
	for name, replace := range map[string][2]string{
		"wrong core":    {`"packCoreVersion":"0.1.5"`, `"packCoreVersion":"0.1.0"`},
		"tampered Deno": {`"denoVersion":"2.9.8"`, `"denoVersion":"2.9.9"`},
		"tampered hash": {d.Executable.SHA256, strings.Repeat("b", 64)},
		"foreign key":   {`"schemaVersion":2`, `"schemaVersion":2,"publicKey":"wire-value"`},
		"case alias":    {`"artifactId":`, `"artifactID":`},
		"repeated pin":  {`"schemaVersion":2`, `"schemaVersion":1,"schemaVersion":2`},
	} {
		t.Run(name, func(t *testing.T) {
			data := string(encoded(t, d))
			changed := strings.Replace(data, replace[0], replace[1], 1)
			if changed == data {
				t.Fatal("mutation did not change descriptor")
			}
			if _, err := VerifyStructuredRelease([]byte(changed), unreadable{t}, trust); err == nil || strings.Contains(err.Error(), "native release key") {
				t.Fatal("tampered descriptor reached signature check", err)
			}
		})
	}
}

func TestStructuredSigningAndVerificationRequireReviewedSource(t *testing.T) {
	v1, trust, binary, key := fixture(t)
	for _, selection := range []struct {
		core, source string
		reviewed     bool
	}{
		{"0.1.5", structuredWorkerHostCommit, true},
		{"0.1.6", StructuredRetainedWorkerHostCommit, true},
		{"0.1.6", StructuredDielineWorkerHostCommit, true},
		{"0.1.8", structuredDiagnosticsWorkerHostCommit, true},
		{"0.1.5", StructuredDielineWorkerHostCommit, false},
		{"0.1.6", structuredDiagnosticsWorkerHostCommit, false},
		{"0.1.7", structuredDiagnosticsWorkerHostCommit, false},
		{"0.1.8", StructuredDielineWorkerHostCommit, false},
	} {
		t.Run(selection.core+"/"+selection.source[:8], func(t *testing.T) {
			d, err := BuildStructuredRelease(bytes.NewReader(binary), trust.Platform, selection.source, selection.core, trust.KeyID, key)
			if selection.reviewed {
				if err != nil {
					t.Fatal(err)
				}
				pins := trust
				pins.ArtifactID = d.ArtifactID
				got, err := VerifyStructuredRelease(encoded(t, d), bytes.NewReader(binary), pins)
				if err != nil || got != d {
					t.Fatalf("verify reviewed tuple: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("signed unreviewed tuple")
			}

			// A good signature from the selected key cannot expand the reviewed tuples.
			d = v1
			d.SchemaVersion = 2
			d.PackCoreVersion, d.WorkerHostCommit = selection.core, selection.source
			d.ArtifactID, err = artifactID(d)
			if err != nil {
				t.Fatal(err)
			}
			fields, err := unsigned(d)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := runtimeartifact.CanonicalJSON(fields)
			if err != nil {
				t.Fatal(err)
			}
			d.Signature.ValueBase64 = base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload))
			pins := trust
			pins.ArtifactID = d.ArtifactID
			if _, err := VerifyStructuredRelease(encoded(t, d), unreadable{t}, pins); err == nil || !strings.Contains(err.Error(), "unsupported Pack release descriptor") {
				t.Fatal("verified unreviewed tuple", err)
			}
		})
	}
}

func TestBuildBoundsAndRejectsUnsupportedSource(t *testing.T) {
	_, _, _, key := fixture(t)
	for _, input := range []struct {
		binary           io.Reader
		platform, source string
	}{
		{bytes.NewReader(nil), "darwin-arm64", strings.Repeat("a", 40)},
		{io.LimitReader(zeroReader{}, MaxExecutableBytes+1), "darwin-arm64", strings.Repeat("a", 40)},
		{strings.NewReader("x"), "unsupported", strings.Repeat("a", 40)},
		{strings.NewReader("x"), "darwin-arm64", "branch-main"},
	} {
		if _, err := Build(input.binary, input.platform, input.source, "local-test", key); err == nil {
			t.Fatal("invalid release input accepted")
		}
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }
