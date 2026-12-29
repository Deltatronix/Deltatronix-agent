package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/image/webp"
)

// llmBase is the OpenAI-compatible API base URL (ending in /v1). Ollama serves
// it at :11434/v1, LM Studio at :1234/v1, and so do llama.cpp, vLLM, LocalAI…
// It's a var (not const) so loadLLMBase and tests can point it elsewhere.
var llmBase = defaultBackendURL

// Only send model inputs to the configured endpoint: no redirect and no
// environment proxy, also for a model server on another machine.
var visionHTTP = directHTTP(nil)

// apiHTTP reaches Deltatronix and its photo host. An environment proxy may
// tunnel HTTPS, which hides the bytes from it, and never carries plain HTTP.
var apiHTTP = directHTTP(func(r *http.Request) (*url.URL, error) {
	if r.URL.Scheme != "https" {
		return nil, nil
	}
	return http.ProxyFromEnvironment(r)
})

func directHTTP(proxy func(*http.Request) (*url.URL, error)) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxy
	transport.DisableCompression = true // a size limit counts the bytes that were sent
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// probeModels returns the model ids the server has loaded, or an error if the
// server is unreachable. Uses the OpenAI-compatible GET /v1/models.
func probeModels(ctx context.Context) ([]string, error) {
	return probeModelsAt(ctx, llmBase, visionHTTP)
}

func probeModelsAt(ctx context.Context, base string, client *http.Client) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model listing returned status %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	data, err := readChatBytes(resp.Body, 64<<10)
	if err != nil {
		return nil, err
	}
	if err := checkChatJSON(data); err != nil {
		return nil, errors.New("invalid model listing JSON")
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	if len(body.Data) > 256 {
		return nil, errors.New("model listing exceeded 256 entries")
	}
	var names []string
	for _, m := range body.Data {
		if len(m.ID) > 200 {
			return nil, errors.New("model id exceeded 200 bytes")
		}
		if m.ID != "" {
			names = append(names, m.ID)
		}
	}
	return names, nil
}

// hasVisionModel reports whether any installed model satisfies the server's
// acceptable-model list, across naming conventions (see modelsMatch).
func hasVisionModel(installed, acceptable []string) bool {
	for _, want := range acceptable {
		for _, got := range installed {
			if modelsMatch(got, want) {
				return true
			}
		}
	}
	return false
}

// pickModel returns the installed model name to run: the server's preference
// when installed (exact first, then base-name match, then normalized match so
// preferred "gemma4" resolves to LM Studio's "google/gemma-4-31b-qat"), else
// any installed model from the acceptable list, else the preference verbatim
// (the backend will report it missing). The server names its top preference
// blind — it only knows capabilities, not which models this machine actually
// has (ADR-0022).
func pickModel(preferred string, installed, acceptable []string) string {
	base := func(s string) string { return strings.SplitN(s, ":", 2)[0] }
	for _, got := range installed {
		if got == preferred {
			return got
		}
	}
	for _, got := range installed {
		if base(got) == base(preferred) {
			return got
		}
	}
	for _, got := range installed {
		if modelsMatch(got, preferred) {
			return got
		}
	}
	for _, want := range acceptable {
		for _, got := range installed {
			if modelsMatch(got, want) {
				return got
			}
		}
	}
	return preferred
}

// modelsMatch reports whether an installed model id satisfies an acceptable
// one. Exact, or same base name ignoring the ":tag" (Ollama's "gemma3:12b"
// satisfies "gemma3:4b"), or — normalized — one id a prefix of the other, so
// LM Studio's "google/gemma-4-31b-qat" satisfies "gemma4".
func modelsMatch(installed, acceptable string) bool {
	if installed == acceptable {
		return true
	}
	base := func(s string) string { return strings.SplitN(s, ":", 2)[0] }
	if base(installed) == base(acceptable) {
		return true
	}
	ni, na := normalizeModel(installed), normalizeModel(acceptable)
	if ni == "" || na == "" {
		return false
	}
	return strings.HasPrefix(ni, na) || strings.HasPrefix(na, ni)
}

// normalizeModel canonicalizes a model id for cross-convention matching:
// lowercase, publisher prefix ("google/") dropped, ":tag" dropped, and
// separator characters removed, so Ollama's "gemma4:latest" and LM Studio's
// "google/gemma-4-31b-qat" both reduce to comparable strings.
func normalizeModel(s string) string {
	s = strings.ToLower(s)
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.SplitN(s, ":", 2)[0]
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r == '.' {
			return -1
		}
		return r
	}, s)
}

// toOllamaImage makes downloaded bytes acceptable to Ollama's image loader,
// which decodes PNG/JPEG only — and the Deltatronix platform stores every
// photo as WebP (ADR-0016). WebP (sniffed by bytes, not extension) is
// transcoded to PNG; anything else passes through untouched. On a decode
// failure the original bytes pass through so Ollama surfaces the error.
func toOllamaImage(b []byte) []byte {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return b
	}
	img, err := webp.Decode(bytes.NewReader(b))
	if err != nil {
		return b
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return b
	}
	return out.Bytes()
}

// chat POSTs a vision chat request and returns the model's reply as raw JSON
// (validated). Uses the OpenAI-compatible POST /v1/chat/completions: images are
// data-URI content parts and responseSchema is sent as response_format.
func chat(ctx context.Context, model, prompt string, imageURIs []string, responseSchema json.RawMessage) (json.RawMessage, error) {
	content := []map[string]any{{"type": "text", "text": prompt}}
	for _, uri := range imageURIs {
		content = append(content, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": uri},
		})
	}
	reqBody := map[string]any{
		"model":    model,
		"stream":   false,
		"messages": []map[string]any{{"role": "user", "content": content}},
	}
	if len(responseSchema) > 0 {
		reqBody["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "response",
				"schema": responseSchema,
				"strict": true,
			},
		}
	}
	const invalid = "VISION_INVALID_RESPONSE: expected a single structured answer"
	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, errors.New(visionInvalidRequest)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, llmBase+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("VISION_BACKEND_UNAVAILABLE: check the local model server")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := visionHTTP.Do(req)
	if err != nil {
		return nil, errors.New("VISION_BACKEND_UNAVAILABLE: check the local model server")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Providers can echo prompts, private URLs and configuration in errors.
		return nil, fmt.Errorf("VISION_BACKEND_UNAVAILABLE: status %d", resp.StatusCode)
	}
	var out struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Role         string            `json:"role"`
				Content      string            `json:"content"`
				ToolCalls    []json.RawMessage `json:"tool_calls"`
				FunctionCall json.RawMessage   `json:"function_call"`
			} `json:"message"`
		} `json:"choices"`
	}
	body, err := readChatBytes(resp.Body, 1<<20)
	if err != nil || checkChatJSON(body) != nil || json.Unmarshal(body, &out) != nil || len(out.Choices) != 1 {
		return nil, errors.New(invalid)
	}
	answer := out.Choices[0].Message
	result := []byte(answer.Content)
	var object map[string]json.RawMessage
	// The gateway accepts at most 256 KiB of job output. Domain schema
	// validation at the Backend is still required before adopting the answer.
	if (answer.Role != "" && answer.Role != "assistant") || (out.Choices[0].Finish != "" && out.Choices[0].Finish != "stop") ||
		len(answer.ToolCalls) > 0 || (len(answer.FunctionCall) > 0 && string(answer.FunctionCall) != "null") ||
		len(result) > 256<<10 || decodeChatJSON(result, &object) != nil || object == nil {
		return nil, errors.New(invalid)
	}
	return result, nil
}

// printLLMHint tells the user how to reach a local LLM server. It assumes the
// default (Ollama) but points at llm.txt so they can switch to LM Studio etc.
func printLLMHint(acceptable []string) {
	var install string
	switch runtime.GOOS {
	case "windows":
		install = "winget install Ollama.Ollama"
	case "darwin":
		install = "brew install ollama   (or download from https://ollama.com/download)"
	default:
		install = "curl -fsSL https://ollama.com/install.sh | sh"
	}
	fmt.Println("The configured LLM server is unavailable.")
	fmt.Println("  Install Ollama:  " + install)
	if len(acceptable) > 0 {
		fmt.Println("  Then pull a vision model:  ollama pull " + acceptable[0])
	}
	if path, err := llmConfigPath(); err == nil {
		fmt.Println("  To use LM Studio or another backend, edit " + path + " and restart.")
	}
	fmt.Println("  Waiting for a server — this agent will keep retrying.")
}

// defaultLLMTxt is the template shipped in the release (llm.txt) and written to
// the per-user config dir on first run. Embedding the same file keeps the
// shipped reference copy and the built-in default from drifting.
//
//go:embed llm.txt
var defaultLLMTxt string

func llmConfigPath() (string, error) {
	dir, err := agentConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "llm.txt"), nil
}

// LLMSettings is the parsed backend, explicit chat selection and logging config.
type LLMSettings struct {
	BackendURL        string
	ChatModel         string
	ChatContextTokens int
	LogEnabled        bool
	LogFile           string // legacy: full path to a single log file (no rotation)
	LogDir            string // "" → caller's default (<config dir>/dtx-agent)
	LogMaxMB          int    // rotate at this size; 0 → default
	LogMaxKeep        int    // keep this many rotated files; 0 → default
}

// parseLLMSettings reads llm.txt. The first bare line (not a comment, not
// key=value) is the backend URL — the original "first url wins" rule, kept for
// hand-edited files. Recognized key=value lines override it and set logging;
// unknown keys are ignored. The GUI writes the clean key=value form
// (writeLLMSettings); both forms parse here.
// ponytail: whole-line comments only, no inline-comment stripping on values.
func parseLLMSettings(data []byte) LLMSettings {
	s := LLMSettings{LogEnabled: true} // logging on by default
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if k, v, ok := strings.Cut(t, "="); ok {
			v = strings.TrimSpace(v)
			switch strings.TrimSpace(strings.ToLower(k)) {
			case "backend_url":
				s.BackendURL = v // clean-key form wins over a bare url line
			case "chat_model":
				s.ChatModel = v
			case "chat_context_tokens":
				s.ChatContextTokens = atoiSafe(v)
			case "log":
				lv := strings.ToLower(v)
				s.LogEnabled = lv == "on" || lv == "true" || lv == "1"
			case "log_file":
				s.LogFile = v
			case "log_dir":
				s.LogDir = v
			case "log_max_size_mb":
				s.LogMaxMB = atoiSafe(v)
			case "log_max_files":
				s.LogMaxKeep = atoiSafe(v)
			}
			continue
		}
		if s.BackendURL == "" {
			s.BackendURL = t
		}
	}
	return s
}

// atoiSafe parses a non-negative int, returning 0 on any error (so a bad value
// falls back to the caller's default rather than breaking the whole file).
func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// Backend and logging defaults, in one place. defaultBackendURL is Ollama's
// OpenAI-compatible endpoint; keep the llmBase var (top of file) in sync.
const (
	defaultBackendURL = "http://localhost:11434/v1"
	defaultLogMaxMB   = 10
	defaultLogMaxKeep = 3
)

// loadLLMSettings resolves settings from the per-user llm.txt, which is
// authoritative. On first run it seeds the file with the embedded default and
// returns defaults.
func loadLLMSettings() LLMSettings {
	fallback := LLMSettings{BackendURL: defaultBackendURL, LogEnabled: true}

	path, err := llmConfigPath()
	if err != nil {
		return fallback
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr == nil {
			if wErr := os.WriteFile(path, []byte(defaultLLMTxt), 0o644); wErr == nil {
				log.Printf("wrote default LLM backend config to %s", path)
			}
		}
		return fallback
	}
	s := parseLLMSettings(data)
	if s.BackendURL == "" {
		log.Printf("no active url in %s — using default %s", path, defaultBackendURL)
		s.BackendURL = defaultBackendURL
	}
	return s
}

// writeLLMSettings regenerates llm.txt from a fixed commented template using the
// clean key=value form. Called by the GUI Settings page. This does not preserve
// a user's hand-written comments or free-form edits — the GUI is now the source
// of truth. Headless users can still hand-edit; parseLLMSettings reads both forms.
func writeLLMSettings(s LLMSettings) error {
	if (s.ChatModel != "" || s.ChatContextTokens != 0) && !localChatSettings(s) {
		return errors.New("chat settings require an exact model, positive context cap and loopback /v1 URL")
	}
	path, err := llmConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	logVal := "on"
	if !s.LogEnabled {
		logVal = "off"
	}
	maxMB := s.LogMaxMB
	if maxMB == 0 {
		maxMB = defaultLogMaxMB
	}
	maxKeep := s.LogMaxKeep
	if maxKeep == 0 {
		maxKeep = defaultLogMaxKeep
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Deltatronix agent — local LLM backend (OpenAI-compatible API).
# Managed by the Settings window; hand-edits are overwritten when you save there.
# Headless users may edit these keys directly, then restart: dtx-agent run

# Backend URL — Ollama :11434/v1, LM Studio :1234/v1, or any OpenAI-compatible server.
backend_url=%s

# Local text/tool chat is disabled until an exact installed model and cap are set.
chat_model=%s
chat_context_tokens=%d

# ── Logging ─────────────────────────────────────────────────────────────────
log=%s
log_dir=%s
log_max_size_mb=%d
log_max_files=%d
`, s.BackendURL, s.ChatModel, s.ChatContextTokens, logVal, s.LogDir, maxMB, maxKeep)
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
