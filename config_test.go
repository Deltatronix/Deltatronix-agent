package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolateUserConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DTX_AGENT_CONFIG_DIR", "")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", dir)
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(dir, base)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("UserConfigDir outside temporary profile: base=%s err=%v", base, err)
	}
	return base
}

func TestConfigRoundTrip(t *testing.T) {
	isolateUserConfig(t)

	in := Config{APIURL: "https://api.deltatronix.io", AgentID: "a1", AgentToken: "secret"}
	if err := saveConfig(in); err != nil {
		t.Fatal(err)
	}

	path, _ := configPath()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Go's Windows file modes do not represent Unix owner/group permissions.
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("config perms = %o, want 600", perm)
	}
	if !info.Mode().IsRegular() {
		t.Fatal("config is not a regular file")
	}

	out, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("round trip mismatch: %+v != %+v", out, in)
	}
}

func TestLoadConfigParses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"apiUrl":"http://x","agentId":"id","agentToken":"tok"}`), 0o600)
	var c Config
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c.APIURL != "http://x" || c.AgentID != "id" || c.AgentToken != "tok" {
		t.Errorf("parsed wrong: %+v", c)
	}
}

func TestIsolatedAgentProfilePaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DTX_AGENT_CONFIG_DIR", dir)
	config, _ := configPath()
	llm, _ := llmConfigPath()
	if config != filepath.Join(dir, "config.json") || llm != filepath.Join(dir, "llm.txt") || defaultLogPath() != filepath.Join(dir, "dtx-agent.log") {
		t.Fatal("profile paths differ")
	}
	if err := saveConfig(Config{AgentToken: "test-token"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(config)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("profile token is not private")
	}
	if !info.Mode().IsRegular() {
		t.Fatal("profile config is not a regular file")
	}
	if got, err := loadConfig(); err != nil || got.AgentToken != "test-token" {
		t.Fatal("profile token did not round trip", err)
	}
	if runtime.GOOS == "windows" {
		// Exercise replacement and removal; POSIX mode bits cannot prove Windows ACLs.
		if err := saveConfig(Config{AgentToken: "replacement-test-token"}); err != nil {
			t.Fatal(err)
		}
		if got, err := loadConfig(); err != nil || got.AgentToken != "replacement-test-token" {
			t.Fatal("profile token replacement failed", err)
		}
		if err := deleteConfig(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(config); !os.IsNotExist(err) {
			t.Fatal("deleted profile config remains", err)
		}
	}
	t.Setenv("DTX_AGENT_CONFIG_DIR", "relative")
	if _, err := configPath(); err == nil {
		t.Fatal("relative profile accepted")
	}
}
func TestPairingCodeStdinIsBounded(t *testing.T) {
	code, err := readPairingCode(strings.NewReader("  ABC123\n"))
	if err != nil || code != "ABC123" {
		t.Fatal("valid code rejected")
	}
	for _, bad := range []string{"", strings.Repeat("x", 129), "ABC\nDEF", "ABC\x00DEF"} {
		if _, err := readPairingCode(strings.NewReader(bad)); err == nil {
			t.Fatal("invalid code accepted")
		}
	}
}

func TestDefaultAgentProfilePathsRemainCompatible(t *testing.T) {
	base := isolateUserConfig(t)
	config, _ := configPath()
	llm, _ := llmConfigPath()
	if config != filepath.Join(base, "dtx-agent", "config.json") || llm != filepath.Join(base, "dtx-agent", "llm.txt") || defaultLogPath() != filepath.Join(base, "dtx-agent", "dtx-agent.log") {
		t.Fatal("default paths changed")
	}
}
func TestPairStdinDoesNotPrintPairingSecrets(t *testing.T) {
	t.Setenv("DTX_AGENT_CONFIG_DIR", t.TempDir())
	const code = "TESTPAIRSECRET"
	const token = "TESTTOKENKEEPPRIVATE"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["code"] != code {
			t.Error("stdin pairing code was not sent")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"agentId":"qa-agent","agentToken":"TESTTOKENKEEPPRIVATE"}`))
	}))
	defer server.Close()
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin = inR
	os.Stdout = outW
	defer func() { os.Stdin = oldIn; os.Stdout = oldOut; inR.Close(); outR.Close() }()
	io.WriteString(inW, code+"\n")
	inW.Close()
	err := cmdPair([]string{"--code-stdin", "--api", server.URL})
	outW.Close()
	output, _ := io.ReadAll(outR)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(output), code) || strings.Contains(string(output), token) {
		t.Fatal("pairing secret printed")
	}
	cfg, err := loadConfig()
	if err != nil || cfg.AgentToken != token {
		t.Fatal("isolated pairing did not persist")
	}
}
