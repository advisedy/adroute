package adroute

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"adroute/internal/platform"
)

const openCodeKeyName = "opencode-proxy.key"

// The receipt lives in this installation's private data directory, not in the
// OpenCode config. Hashes cover only the provider, so edits to other settings
// survive disconnect. Pending permits recovery if publication is interrupted.
type openCodeReceipt struct {
	Path    string `json:"path"`
	Applied string `json:"applied,omitempty"`
	Pending string `json:"pending,omitempty"`
}

func (r *openCodeReceipt) owns(provider *jsoncNode) bool {
	if r == nil || provider == nil {
		return false
	}
	hash := openCodeProviderHash(provider.value)
	return hash == r.Applied || hash == r.Pending
}

func openCodeProviderHash(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func openCodeErrorIs(err error, code string) bool {
	var appErr *AppError
	return asAppError(err, &appErr) && appErr.Code == code
}

func hasLegacyOpenCodeProvider(root *jsoncNode) bool {
	if legacy := root.props["provider"]; legacy != nil {
		return legacy.props["adroute"] != nil
	}
	return false
}

func openCodeConflict() error {
	return appError("OpenCode 的 AdRoute 配置已被手动修改或由其他实例管理，未覆盖。", 409, "OPENCODE_PROVIDER_CONFLICT")
}

func openCodeWriteError(message string) error {
	return appError(message, 409, "OPENCODE_CONFIG_WRITE_FAILED")
}

func managedOpenCodeReference(provider *jsoncNode) bool {
	settings, _ := property(provider, "settings").(map[string]any)
	key, _ := settings["apiKey"].(string)
	path := strings.TrimSuffix(strings.TrimPrefix(key, "{file:"), "}")
	return strings.HasPrefix(key, "{file:") && strings.HasSuffix(key, "}") && filepath.Base(filepath.FromSlash(path)) == openCodeKeyName
}

func (a *HTTPApp) openCodeConnectionPaths() (receipt, key string) {
	home := a.opts.Store.Paths().Home
	return filepath.Join(home, "opencode-connection.json"), filepath.Join(home, openCodeKeyName)
}

func readOpenCodeReceipt(path string) (*openCodeReceipt, error) {
	raw, err := readSyncFile(path)
	if openCodeErrorIs(err, "OPENCODE_CONFIG_MISSING") {
		return nil, nil
	}
	if err != nil {
		return nil, openCodeConflict()
	}
	var r openCodeReceipt
	if json.Unmarshal(raw.bytes, &r) != nil || !validSyncPath(r.Path) ||
		(r.Applied == "" && r.Pending == "") || (r.Applied != "" && !validToken(r.Applied)) || (r.Pending != "" && !validToken(r.Pending)) {
		return nil, openCodeConflict()
	}
	return &r, nil
}

func writeOpenCodeReceipt(path string, r openCodeReceipt) error {
	data, err := json.Marshal(r)
	if err != nil || atomicWrite(path, data) != nil {
		return openCodeWriteError("无法保存 OpenCode 接入记录。")
	}
	return nil
}

func (a *HTTPApp) managedOpenCodeProvider(keyPath string, models map[string]any) (map[string]any, error) {
	// OpenCode expands file references in the raw JSONC text. Forward slashes
	// work on Windows and don't get JSON-escaped into a different path.
	path := filepath.ToSlash(keyPath)
	if !filepath.IsAbs(keyPath) || strings.ContainsAny(path, "{}\"\\") || strings.IndexFunc(path, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) >= 0 {
		return nil, appError("AdRoute 数据目录不能用于 OpenCode 凭据文件引用。", 409, "OPENCODE_CONFIG_PATH")
	}
	return map[string]any{
		"name": "AdRoute", "package": "aisdk:@ai-sdk/openai",
		"settings": map[string]any{"baseURL": a.proxyURL(), "apiKey": "{file:" + path + "}"},
		"models":   models,
	}, nil
}

func (a *HTTPApp) writeOpenCodeKey(path string, owned bool) error {
	token := a.opts.Store.TokenPair().ProxyToken
	raw, err := readSyncFile(path)
	if err == nil {
		if string(raw.bytes) == token {
			if info, e := os.Lstat(path); e == nil && platform.PrivateFile(path, info) {
				return nil
			}
		} else if !owned || !validToken(string(raw.bytes)) {
			return openCodeConflict()
		}
	} else if !openCodeErrorIs(err, "OPENCODE_CONFIG_MISSING") {
		return openCodeConflict()
	}
	if err := atomicWrite(path, []byte(token)); err != nil {
		return openCodeWriteError("无法写入私有 OpenCode 代理凭据。")
	}
	return nil
}

func readOpenCodeDocument(path string) (*jsoncNode, error) {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, appError("无法检查 OpenCode 配置。", 409, "OPENCODE_CONFIG_UNSAFE")
	}
	if _, err := parentSnapshot(path); err != nil {
		return nil, err
	}
	file, err := readSyncFile(path)
	if err != nil {
		return nil, err
	}
	return parseJSONC(file.bytes)
}

// setOpenCodeConnection keeps old, manually configured Responses providers on
// the model-only workflow. A fresh managed connection owns its whole provider
// block, but will not overwrite or remove that block after a manual edit.
func sameOpenCodePath(a, b string) bool {
	if a == b {
		return true
	}
	if runtime.GOOS != "windows" || !strings.EqualFold(a, b) {
		return false
	}
	// On a case-sensitive Windows directory, the same spelling folded is not
	// sufficient. Only accept two existing names that refer to the same file.
	ai, ae := os.Lstat(a)
	bi, be := os.Lstat(b)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}

func (a *HTTPApp) setOpenCodeConnection(enabled bool) error {
	options := OpenCodeSyncOptions{Env: a.opts.Env}
	receiptPath, keyPath := a.openCodeConnectionPaths()
	recorded, err := readOpenCodeReceipt(receiptPath)
	if err != nil {
		return err
	}
	var path string
	if !enabled && recorded != nil {
		path = recorded.Path
	} else {
		path, err = locateOpenCodeTarget(options, true)
		if err != nil {
			return err
		}
		if recorded != nil && !sameOpenCodePath(recorded.Path, path) {
			return openCodeConflict()
		}
	}
	if enabled {
		if err = ensureOpenCodeDirectory(filepath.Dir(path)); err != nil {
			return err
		}
	} else if _, err = os.Lstat(filepath.Dir(path)); err != nil {
		if os.IsNotExist(err) {
			if recorded != nil {
				return removeOpenCodeConnection(receiptPath, keyPath)
			}
			return nil
		}
		return appError("无法检查 OpenCode 配置目录。", 409, "OPENCODE_CONFIG_UNSAFE")
	}
	catalog := []SyncModel{}
	if enabled {
		catalog = a.catalogModels()
	}
	models, _, err := modelSnapshot(catalog)
	if err != nil {
		return err
	}
	var commit func() error
	var firstPending string
	var firstKeyReady bool
	_, err = editOpenCodeConfig(path, true, func(source string) (string, error) {
		// Re-select under the file lock rather than writing a different file
		// if the other default config has appeared in the meantime.
		if enabled || recorded == nil {
			target, err := locateOpenCodeTarget(options, true)
			if err != nil {
				return "", err
			}
			if !sameOpenCodePath(target, path) {
				return "", openCodeConflict()
			}
		}
		root, err := parseJSONC([]byte(source))
		if err != nil {
			return "", err
		}
		if providers := root.props["providers"]; hasLegacyOpenCodeProvider(root) || (providers != nil && providers.props == nil) {
			return "", openCodeConflict()
		}
		provider := openCodeProvider(root)
		receipt, err := readOpenCodeReceipt(receiptPath)
		if err != nil {
			return "", err
		}
		if receipt != nil && (!sameOpenCodePath(receipt.Path, path) || (provider != nil && !receipt.owns(provider))) {
			return "", openCodeConflict()
		}
		if receipt == nil && provider != nil {
			if managedOpenCodeReference(provider) {
				return "", openCodeConflict()
			}
			next, err := updateOpenCode(root, source, models)
			if openCodeErrorIs(err, "OPENCODE_PROVIDER_INCOMPATIBLE") {
				return "", appError("已存在手动配置的 AdRoute 服务商，未覆盖。请在 OpenChamber 中改用 OpenAI Responses，或移除旧的同名服务商后再打开开关。", 409, "OPENCODE_PROVIDER_INCOMPATIBLE")
			}
			return next, err
		}
		if !enabled {
			if receipt != nil {
				commit = func() error { return removeOpenCodeConnection(receiptPath, keyPath) }
			}
			if provider == nil {
				return source, nil
			}
			return removeJSONCProperty(source, root.props["providers"], "adroute")
		}
		want, err := a.managedOpenCodeProvider(keyPath, models)
		if err != nil {
			return "", err
		}
		next := source
		nextHash := openCodeProviderHash(want)
		applied := ""
		if provider != nil {
			applied = openCodeProviderHash(provider.value)
		}
		if applied != nextHash {
			switch {
			case provider != nil:
				raw := renderOpenCodeValue(want, openCodeEOL(source), lineIndent(source, provider.start))
				next = source[:provider.start] + raw + source[provider.end:]
			case root.props["providers"] != nil:
				next = insertJSONCProperty(source, root.props["providers"], "adroute", want)
			default:
				next = insertJSONCProperty(source, root, "providers", map[string]any{"adroute": want})
			}
			if len(next) > openCodeLimit {
				return "", jsoncInvalid()
			}
			if err = writeOpenCodeReceipt(receiptPath, openCodeReceipt{Path: path, Applied: applied, Pending: nextHash}); err != nil {
				return "", err
			}
			if receipt == nil {
				firstPending = nextHash
			}
		}
		if err = a.writeOpenCodeKey(keyPath, receipt != nil); err != nil {
			return "", err
		}
		firstKeyReady = firstPending != ""
		if receipt == nil || receipt.Applied != nextHash || receipt.Pending != "" {
			commit = func() error { return writeOpenCodeReceipt(receiptPath, openCodeReceipt{Path: path, Applied: nextHash}) }
		}
		return next, nil
	}, nil)
	if err != nil {
		// If first publication failed, discard the new private state only
		// when we can confirm it was not actually installed.
		if firstPending != "" {
			r, receiptErr := readOpenCodeReceipt(receiptPath)
			root, readErr := readOpenCodeDocument(path)
			if receiptErr == nil && r != nil && r.Applied == "" && r.Pending == firstPending && sameOpenCodePath(r.Path, path) && readErr == nil && (root == nil || !r.owns(openCodeProvider(root))) {
				if firstKeyReady {
					_ = removeOpenCodeConnection(receiptPath, keyPath)
				} else {
					// A rejected credential was not ours to remove.
					_ = os.Remove(receiptPath)
				}
			}
		}
		return err
	}
	if commit != nil {
		return commit()
	}
	return nil
}

func removeOpenCodeConnection(receiptPath, keyPath string) error {
	raw, err := readSyncFile(keyPath)
	if !openCodeErrorIs(err, "OPENCODE_CONFIG_MISSING") && (err != nil || !validToken(string(raw.bytes))) {
		return openCodeConflict()
	}
	for _, path := range []string{keyPath, receiptPath} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return openCodeWriteError("无法清理 OpenCode 接入记录或代理凭据。")
		}
	}
	if err := syncParentDir(receiptPath); err != nil {
		return openCodeWriteError("无法持久化 OpenCode 接入清理。")
	}
	return nil
}

func openCodeEOL(source string) string {
	if strings.Contains(source, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

func insertJSONCProperty(source string, object *jsoncNode, key string, value any) string {
	eol := openCodeEOL(source)
	start := object.start + 1
	indent := lineIndent(source, object.start)
	entry := eol + indent + "  \"" + key + "\": " + renderOpenCodeValue(value, eol, indent+"  ")
	if len(object.order) > 0 {
		entry += ","
	}
	return source[:start] + entry + eol + indent + source[start:]
}

func renderOpenCodeValue(value any, eol, indent string) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false) // {file:...} is resolved before OpenCode parses JSON.
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(value)
	return strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "\n", eol+indent)
}

func lineIndent(source string, offset int) string {
	start := strings.LastIndex(source[:offset], "\n") + 1
	end := start
	for end < offset && (source[end] == ' ' || source[end] == '\t') {
		end++
	}
	return source[start:end]
}

func removeJSONCProperty(source string, object *jsoncNode, key string) (string, error) {
	child := object.props[key]
	comma, err := jsoncTrivia(source, child.end)
	if err != nil {
		return "", err
	}
	if source[comma] == ',' {
		return source[:child.keyStart] + source[child.end:comma] + source[comma+1:], nil
	}
	for i, name := range object.order {
		if name == key && i > 0 {
			comma, err = jsoncTrivia(source, object.props[object.order[i-1]].end)
			if err != nil {
				return "", err
			}
			return source[:comma] + source[comma+1:child.keyStart] + source[child.end:], nil
		}
	}
	return source[:child.keyStart] + source[child.end:], nil
}

// Only create missing components after validating their real parents. Existing
// directory permissions are left alone (including on Windows).
func ensureOpenCodeDirectory(dir string) error {
	if _, err := os.Lstat(dir); err == nil {
		_, err = parentSnapshot(filepath.Join(dir, "opencode.json"))
		return err
	} else if !os.IsNotExist(err) || dir == filepath.Dir(dir) {
		return appError("无法检查 OpenCode 配置目录。", 409, "OPENCODE_CONFIG_UNSAFE")
	}
	parent := filepath.Dir(dir)
	if err := ensureOpenCodeDirectory(parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return openCodeWriteError("无法创建 OpenCode 配置目录。")
	}
	_, err := parentSnapshot(filepath.Join(dir, "opencode.json"))
	return err
}
