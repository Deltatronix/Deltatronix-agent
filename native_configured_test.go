package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configuredAssemblyWireFixture(t *testing.T, operation string) *nativePayload {
	t.Helper()
	p := occupancyWireFixture(t)
	p.ContractVersion = 5
	p.Operation = json.RawMessage(`{"kind":"` + operation + `"}`)
	child := p.SourceDocuments[0]
	child.Kind = "assembly"
	child.ID = "saved-child"
	child.ConfigurationID = nil
	named := child
	choice := "narrow"
	named.ConfigurationID = &choice
	p.SourceDocuments = []nativeSourceDocument{child, named}
	p.ClosureHash, _ = nativeAssemblyClosureHash(p)
	return p
}

func TestNativeConfiguredAcceptsOneSavedChildAtTwoVariants(t *testing.T) {
	for _, operation := range []string{"assembly-verify", "assembly-occupancy"} {
		t.Run(operation, func(t *testing.T) {
			p := configuredAssemblyWireFixture(t, operation)
			wire := occupancyPayloadWire(t, p)
			data, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			var parsed nativePayload
			if err := json.Unmarshal(data, &parsed); err != nil {
				t.Fatal(err)
			}
			if err := validateNativePayload(&parsed); err != nil {
				t.Fatal(err)
			}
			manifest := nativeChildManifest(&parsed)
			child, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if manifest["contractVersion"] != 5 || manifest["closureHash"] != p.ClosureHash ||
				!strings.Contains(string(child), `"configurationId":"narrow"`) ||
				strings.Contains(string(child), `"url"`) {
				t.Fatalf("child did not keep the exact version, variant and closure: %s", child)
			}
		})
	}
}

func TestNativeConfiguredRefusesAmbiguousPinsAndOperations(t *testing.T) {
	cases := map[string]func(*nativePayload){
		"root configuration":           func(p *nativePayload) { p.ConfigurationID = p.SourceDocuments[1].ConfigurationID },
		"contradictory snapshot alias": func(p *nativePayload) { p.SourceDocuments[1].SnapshotID = "another-pin" },
		"contradictory hash alias":     func(p *nativePayload) { p.SourceDocuments[1].Document.Hash = strings.Repeat("a", 64) },
		"invalid operation":            func(p *nativePayload) { p.Operation = json.RawMessage(`{"kind":"export"}`) },
		"legacy occupancy":             func(p *nativePayload) { p.ContractVersion = 4 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := configuredAssemblyWireFixture(t, "assembly-occupancy")
			mutate(p)
			p.ClosureHash, _ = nativeAssemblyClosureHash(p)
			if validateNativePayload(p) == nil {
				t.Fatal("ambiguous request accepted")
			}
		})
	}
	p := configuredAssemblyWireFixture(t, "assembly-verify")
	wire := occupancyPayloadWire(t, p)
	delete(wire["sourceDocuments"].([]any)[1].(map[string]any), "configurationId")
	data, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(data, &nativePayload{}) == nil {
		t.Fatal("omitted variant field accepted")
	}
}

func TestNativeConfiguredSeparatesVerificationAndJSONOutput(t *testing.T) {
	_, summary, dir, _ := occupancyOutputFixture(t)
	occupancy := configuredAssemblyWireFixture(t, "assembly-occupancy")
	verification := configuredAssemblyWireFixture(t, "assembly-verify")
	assembly := summary["assembly"].(map[string]any)
	assembly["closureHash"] = occupancy.ClosureHash
	seal := func() {
		t.Helper()
		data, err := json.Marshal(map[string]any{"assembly": assembly, "file": summary["file"]})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "result.json"), data, 0644); err != nil {
			t.Fatal(err)
		}
		summary["resultHash"] = hashNative(data)
		summary["resultSize"] = float64(len(data))
	}
	seal()
	if _, err := verifyNativeOutput(occupancyOutputFrames(occupancy, summary), occupancy, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyNativeOutput(occupancyOutputFrames(verification, summary), verification, dir); err == nil {
		t.Fatal("configured verification accepted a JSON output")
	}
	summary["file"] = nil
	seal()
	if _, err := verifyNativeOutput(occupancyOutputFrames(verification, summary), verification, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyNativeOutput(occupancyOutputFrames(occupancy, summary), occupancy, dir); err == nil {
		t.Fatal("configured occupancy accepted missing JSON output")
	}
}

func TestNativeConfiguredAcceptsClosureWithoutSuppressedSources(t *testing.T) {
	p := configuredAssemblyWireFixture(t, "assembly-verify")
	p.SourceDocuments = p.SourceDocuments[:1]
	p.ClosureHash, _ = nativeAssemblyClosureHash(p)
	if err := validateNativePayload(p); err != nil {
		t.Fatal(err)
	}
}
