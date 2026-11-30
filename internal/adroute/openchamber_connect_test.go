package adroute

import (
	"adroute/internal/platform"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func blankOpenChamber(t *testing.T) (*HTTPApp, string) {
	t.Helper()
	_, a, _, _ := proxyFixture(t, HTTPOptions{Env: map[string]string{}})
	home := t.TempDir()
	a.opts.Env["HOME"], a.opts.Env["USERPROFILE"] = home, home
	a.opts.Env["CODEX_HOME"] = filepath.Join(home, ".codex")
	return a, filepath.Join(home, ".config", "opencode", "opencode.json")
}

func openChamberState(t *testing.T, a *HTTPApp) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/clients", a.opts.Port), nil)
	r.Header.Set("Authorization", "Bearer "+a.opts.Store.TokenPair().AdminToken)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	var body map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), a.opts.Store.TokenPair().ProxyToken) {
		t.Fatal("client list disclosed the proxy key")
	}
	return clientStateOf(t, body, ClientOpenCode)
}

func toggleOpenChamber(t *testing.T, a *HTTPApp, on bool) {
	t.Helper()
	w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/enabled", map[string]bool{"enabled": on})
	if w.Code != 200 || strings.Contains(w.Body.String(), a.opts.Store.TokenPair().ProxyToken) {
		t.Fatalf("toggle on=%t: status %d", on, w.Code)
	}
}

func TestOpenChamberOneClickCreatesWorkingProviderFromFreshHome(t *testing.T) {
	a, path := blankOpenChamber(t)
	if c := openChamberState(t, a); c["available"] != true || c["enabled"] != false || c["name"] != "OpenCode / OpenChamber" {
		t.Fatalf("switch unavailable for fresh install: %#v", c)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("reading state created a config directory: %v", err)
	}
	toggleOpenChamber(t, a, true)
	raw := readConfigForTest(t, path)
	var cfg struct {
		Providers map[string]struct {
			Package  string                              `json:"package"`
			Settings struct{ BaseURL, APIKey string }    `json:"settings"`
			Models   map[string]struct{ ModelID string } `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["adroute"]
	if p.Package != "aisdk:@ai-sdk/openai" || p.Settings.BaseURL != "http://127.0.0.1:3001/v1" || p.Models["adroute/work/label"].ModelID != "adroute/work/label" {
		t.Fatal("missing Responses provider, local endpoint, or advertised model ID")
	}
	if strings.Contains(raw, a.opts.Store.TokenPair().ProxyToken) || !strings.HasPrefix(p.Settings.APIKey, "{file:") || !strings.HasSuffix(p.Settings.APIKey, "}") {
		t.Fatal("expected a private key file reference, not a literal key")
	}
	keyPath := filepath.FromSlash(strings.TrimSuffix(strings.TrimPrefix(p.Settings.APIKey, "{file:"), "}"))
	info, err := os.Stat(keyPath)
	if err != nil || !platform.PrivateFile(keyPath, info) {
		t.Fatalf("provider credential file is not private: %v", err)
	}
	key := strings.TrimSpace(readConfigForTest(t, keyPath))
	if key != a.opts.Store.TokenPair().ProxyToken || key == a.opts.Store.TokenPair().AdminToken {
		t.Fatal("provider did not receive the proxy-only credential")
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer upstream-secret" {
			t.Error("request did not reach the Responses upstream with its own credential")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"synthetic","status":"completed","output":[]}`)
	}))
	defer up.Close()
	s := a.opts.Store.Snapshot()
	setProxiedBaseURL(t, a.opts.Store, s.Groups[0].ID, s.Models[0].ID, up.URL+"/v1")
	request := httptest.NewRequest("POST", p.Settings.BaseURL+"/responses", strings.NewReader(`{"model":"adroute/work/label","input":"ping"}`))
	request.Header.Set("Authorization", "Bearer "+key)
	out := httptest.NewRecorder()
	a.ServeHTTP(out, request)
	if out.Code != 200 || !strings.Contains(out.Body.String(), `"synthetic"`) {
		t.Fatalf("configured proxy request did not complete: %d %s", out.Code, out.Body.String())
	}
}

func TestOpenChamberManagedTogglePreservesJSONCAndOtherProviders(t *testing.T) {
	a, path := blankOpenChamber(t)
	path += "c"
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const original = "\ufeff{\r\n  // keep this\r\n  \"providers\": {\r\n    \"other\": {\"name\": \"Other\"}, // keep this too\r\n  },\r\n  \"model\": \"other/model\",\r\n}\r\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	toggleOpenChamber(t, a, true)
	if c := openChamberState(t, a); c["enabled"] != true || c["stale"] != false {
		t.Fatalf("expected fresh connection: %#v", c)
	}
	config := readConfigForTest(t, path)
	_, keyPath := a.openCodeConnectionPaths()
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := parseJSONC([]byte(config)); err != nil || !strings.Contains(config, "\"other\": {\"name\": \"Other\"}, // keep this too\r\n") {
		t.Fatal("enable did not preserve JSONC and the existing provider")
	}
	// An unrelated edit after enable must survive a disable.
	config = strings.Replace(config, "other/model", "other/new-model", 1)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	toggleOpenChamber(t, a, false)
	if _, err := os.Lstat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("managed credential survived disable: %v", err)
	}
	config = readConfigForTest(t, path)
	root, err := parseJSONC([]byte(config))
	if err != nil || property(root, "model") != "other/new-model" || root.props["providers"].props["adroute"] != nil || root.props["providers"].props["other"] == nil || !strings.Contains(config, "// keep this too\r\n") {
		t.Fatal("disable did not remove only the managed provider")
	}
	if c := openChamberState(t, a); c["enabled"] != false || c["available"] != true {
		t.Fatalf("expected disconnected and available: %#v", c)
	}
}

func TestOpenChamberManagedRefreshHandlesCatalogAndPortChanges(t *testing.T) {
	a, path := blankOpenChamber(t)
	toggleOpenChamber(t, a, true)
	a.opts.Port = 3502
	if c := openChamberState(t, a); c["stale"] != true || c["enabled"] != true {
		t.Fatalf("port drift not detected: %#v", c)
	}
	a.opts.Port = 3001
	if w := adminReq(t, a, http.MethodPut, "/api/exposure/models", map[string]bool{"enabled": false}); w.Code != 200 {
		t.Fatalf("bulk close: %d", w.Code)
	}
	a.opts.Port = 3502
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3502/api/clients/opencode/refresh", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer "+a.opts.Store.TokenPair().AdminToken)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	raw := readConfigForTest(t, path)
	if !strings.Contains(raw, `"http://127.0.0.1:3502/v1"`) || strings.Contains(raw, `"adroute/work/label"`) {
		t.Fatal("refresh did not update the local address and filter out closed models")
	}
	// A managed provider is still removable even when no models are exposed.
	if c := openChamberState(t, a); c["enabled"] != true || c["stale"] != false {
		t.Fatalf("empty managed provider lost ownership: %#v", c)
	}
	a.opts.Port = 3001
	toggleOpenChamber(t, a, false)
}

func TestOpenChamberSwitchRefusesUserEditedManagedProvider(t *testing.T) {
	a, path := blankOpenChamber(t)
	toggleOpenChamber(t, a, true)
	changed := strings.Replace(readConfigForTest(t, path), `"AdRoute"`, `"My custom provider"`, 1)
	if err := os.WriteFile(path, []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"refresh", "enabled"} {
		body := map[string]bool{}
		if action == "enabled" {
			body["enabled"] = false
		}
		w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/"+action, body)
		if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_PROVIDER_CONFLICT") {
			t.Fatalf("%s on externally changed provider: %d %s", action, w.Code, w.Body.String())
		}
		if readConfigForTest(t, path) != changed {
			t.Fatal("a manually edited provider was overwritten")
		}
	}
}

func TestOpenChamberSwitchDoesNotReplaceManualChatProvider(t *testing.T) {
	a, path := blankOpenChamber(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const original = `{"providers":{"adroute":{"package":"aisdk:@ai-sdk/openai-compatible","settings":{"baseURL":"http://127.0.0.1:3001/v1"}}}}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/enabled", map[string]bool{"enabled": true})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_PROVIDER_INCOMPATIBLE") || readConfigForTest(t, path) != original {
		t.Fatalf("manual provider not protected: %d %s", w.Code, w.Body.String())
	}
}

func TestOpenChamberSwitchRefusesCustomConfigOverride(t *testing.T) {
	a, path := blankOpenChamber(t)
	a.opts.Env["OPENCODE_CONFIG_DIR"] = t.TempDir()
	w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/enabled", map[string]bool{"enabled": true})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_CONFIG_PATH") {
		t.Fatalf("custom override not protected: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("custom override created a default config directory: %v", err)
	}
}

func TestOpenChamberSwitchUsesLiteralCredentialPath(t *testing.T) {
	a, path := blankOpenChamber(t)
	dataDir := filepath.Join(t.TempDir(), "AdRoute & tools")
	s, err := OpenStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	a.opts.Store = s
	toggleOpenChamber(t, a, true)
	// OpenCode interpolates {file:...} in the raw source before parsing JSON.
	if !strings.Contains(readConfigForTest(t, path), "{file:"+filepath.ToSlash(dataDir)+"/") {
		t.Fatal("raw OpenCode file reference escaped a path character")
	}
}

func TestOpenChamberNewConfigDoesNotClobberFileCreatedDuringPublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	const external = `{"model":"external/edit"}`
	_, err := editOpenCodeConfig(path, true, func(string) (string, error) {
		return `{"providers":{}}`, nil
	}, func() {
		if err := os.WriteFile(path, []byte(external), 0600); err != nil {
			t.Fatal(err)
		}
	})
	if !hasCode(err, "OPENCODE_CONFIG_CHANGED") || readConfigForTest(t, path) != external {
		t.Fatalf("external config was overwritten, error %v", err)
	}
}

func TestOpenChamberDirectModelSyncLeavesManagedConnectionToSwitch(t *testing.T) {
	a, path := blankOpenChamber(t)
	toggleOpenChamber(t, a, true)
	original := readConfigForTest(t, path)
	w := adminReq(t, a, http.MethodPost, "/api/opencode/sync", map[string]any{"configPath": path})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_PROVIDER_CONFLICT") || readConfigForTest(t, path) != original {
		t.Fatalf("model-only endpoint touched managed provider: %d %s", w.Code, w.Body.String())
	}
}

func TestOpenChamberSwitchDoesNotShadowLegacyProviderInSecondConfig(t *testing.T) {
	a, path := blankOpenChamber(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const legacy = `{"provider":{"adroute":{"npm":"@ai-sdk/openai","options":{"baseURL":"http://127.0.0.1:4000/v1"}}}}`
	const other = "{\n  // keep this\n  \"model\": \"other/model\"\n}\n"
	for file, content := range map[string]string{path: legacy, path + "c": other} {
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/enabled", map[string]bool{"enabled": true})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_PROVIDER_CONFLICT") {
		t.Fatalf("legacy config shadowed: %d %s", w.Code, w.Body.String())
	}
	if readConfigForTest(t, path) != legacy || readConfigForTest(t, path+"c") != other {
		t.Fatal("switch changed existing files despite legacy conflict")
	}
}

func TestOpenChamberDisconnectUsesRecordedConfigEvenAfterRediscoveryChanges(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("alternate=%t", replace), func(t *testing.T) {
			a, path := blankOpenChamber(t)
			toggleOpenChamber(t, a, true)
			_, key := a.openCodeConnectionPaths()
			const external = `{"providers":{"adroute":{"name":"manual"}}}`
			if replace {
				if err := os.WriteFile(path+"c", []byte(external), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.RemoveAll(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if c := openChamberState(t, a); c["enabled"] != true || c["available"] != true || c["stale"] != true {
				t.Fatalf("disconnect unavailable: %#v", c)
			}
			toggleOpenChamber(t, a, false)
			if _, err := os.Lstat(key); !os.IsNotExist(err) {
				t.Fatalf("key not removed: %v", err)
			}
			if replace && (readConfigForTest(t, path+"c") != external || strings.Contains(readConfigForTest(t, path), `"adroute"`)) {
				t.Fatal("disconnect targeted the wrong config")
			}
		})
	}
}

func TestOpenChamberOversizeEnableDoesNotLeaveCredentialOrReceipt(t *testing.T) {
	a, path := blankOpenChamber(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	original := "{}" + strings.Repeat(" ", openCodeLimit-2)
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	w := adminReq(t, a, http.MethodPost, "/api/clients/opencode/enabled", map[string]bool{"enabled": true})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "OPENCODE_CONFIG_INVALID") {
		t.Fatalf("enable: %d %s", w.Code, w.Body.String())
	}
	receipt, key := a.openCodeConnectionPaths()
	for _, file := range []string{receipt, key} {
		if _, err := os.Lstat(file); !os.IsNotExist(err) {
			t.Fatalf("failed enable left %s: %v", filepath.Base(file), err)
		}
	}
}
