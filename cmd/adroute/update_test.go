package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	a "adroute/internal/adroute"
	"adroute/internal/platform"
)

func updateFixture(t *testing.T, tag, digest string, payload []byte) (releaseSource, *int) {
	t.Helper()
	binaryRequests := 0
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+tag, http.StatusFound)
		case "/releases/download/" + tag + "/SHA256SUMS":
			fmt.Fprintf(w, "%s  %s\n", digest, updateAsset(tag[1:]))
		case "/releases/download/" + tag + "/" + updateAsset(tag[1:]):
			binaryRequests++
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return testReleaseSource(s), &binaryRequests
}

func TestUpdaterOnlyOffersNewerStableReleases(t *testing.T) {
	for _, tc := range []struct {
		tag, from, want string
		invalid         bool
	}{
		{"v0.1.2", "0.1.2", "", false}, {"v0.1.2", "0.1.10", "", false}, {"v0.10.2", "0.9.3", "0.10.2", false}, {"v0.2.0-rc.1", "0.1.2", "", true}, {"v0.01.3", "0.1.2", "", true},
	} {
		t.Run(tc.tag+"-"+tc.from, func(t *testing.T) {
			s, n := updateFixture(t, tc.tag, "", nil)
			got, err := s.newer(context.Background(), tc.from)
			if (err != nil) != tc.invalid || got != tc.want {
				t.Fatalf("newer = %q, %v; want %q invalid=%t", got, err, tc.want, tc.invalid)
			}
			if *n != 0 {
				t.Fatal("check downloaded an asset")
			}
		})
	}
}

func TestUpdaterRejectsTamperedOrAmbiguousAssets(t *testing.T) {
	const tag = "v0.1.3"
	payload := []byte("mock binary")
	good := fmt.Sprintf("%x", sha256.Sum256(payload))
	for _, tc := range []struct {
		name, digest string
		good         bool
	}{
		{"valid", good, true}, {"tampered", strings.Repeat("0", 64), false}, {"duplicate", good + "  " + updateAsset(tag[1:]) + "\n" + good, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := updateFixture(t, tag, tc.digest, payload)
			dest := filepath.Join(t.TempDir(), "adroute-stage")
			got, err := s.download(context.Background(), tag[1:], dest)
			raw, readErr := os.ReadFile(dest)
			if tc.good {
				if err != nil || readErr != nil || got != good || !bytes.Equal(raw, payload) {
					t.Fatalf("valid asset rejected: digest=%s error=%v read=%v", got, err, readErr)
				}
				return
			}
			if err == nil || !os.IsNotExist(readErr) {
				t.Fatalf("bad asset became runnable: download=%v read=%v", err, readErr)
			}
		})
	}
}

func testReleaseSource(s *httptest.Server) releaseSource {
	return releaseSource{origin: s.URL, client: s.Client()}
}

// Exercises the real old and replacement processes, including Windows' rule
// that the original executable cannot be replaced until its process exits.
func TestUpdaterDetachedHelperReplacesAndRollsBack(t *testing.T) {
	installedBuild := buildCLI(t)
	parts := strings.Split(version, ".")
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	nextVersion := parts[0] + "." + parts[1] + "." + strconv.Itoa(patch+1)
	replacement := filepath.Join(t.TempDir(), updateName("release"))
	builder := exec.Command("go", "build", "-ldflags=-X adroute/internal/adroute.ServiceVersion="+nextVersion, "-o", replacement, "./cmd/adroute")
	builder.Dir = filepath.Join("..", "..")
	if b, e := builder.CombinedOutput(); e != nil {
		t.Fatalf("build updated fixture: %v %s", e, b)
	}
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "data")
			t.Setenv("ADROUTE_HOME", home)
			t.Setenv("ADROUTE_PORT", "0")
			t.Setenv("ADROUTE_INSTANCE_ID", "update-integration-old")
			store, e := a.OpenStore(home)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = store.CreateGroup(a.GroupInput{Name: "keep-me"}); e != nil {
				t.Fatal(e)
			}
			config, e := os.ReadFile(store.Paths().Config)
			if e != nil {
				t.Fatal(e)
			}
			tokens, e := os.ReadFile(store.Paths().Tokens)
			if e != nil {
				t.Fatal(e)
			}
			root := t.TempDir()
			exe := filepath.Join(root, updateName("adroute"))
			cloneUpdateFixture(t, installedBuild, exe)
			old := exec.Command(exe, "internal", "serve")
			if e = old.Start(); e != nil {
				t.Fatal(e)
			}
			oldDone := make(chan error, 1)
			go func() { oldDone <- old.Wait() }()
			defer func() { _ = old.Process.Kill(); _, _ = stop() }()
			previous := waitForUpdateStatus(t, version)
			dir, e := os.MkdirTemp(root, updateDirPrefix)
			if e != nil {
				t.Fatal(e)
			}
			if e = platform.Chmod(dir, 0700); e != nil {
				t.Fatal(e)
			}
			helper := filepath.Join(dir, updateName("helper"))
			oldDigest := cloneUpdateFixture(t, exe, helper)
			next := filepath.Join(dir, updateName("next"))
			input := replacement
			// A valid older binary deliberately serves the wrong version. Preflight
			// would reject it; the helper must independently verify health and roll back.
			if rollback {
				input = installedBuild
			}
			nextDigest := cloneUpdateFixture(t, input, next)
			job := updateJob{Executable: exe, From: version, To: nextVersion, OldDigest: oldDigest, NewDigest: nextDigest, Instance: previous.InstanceID, Installation: previous.InstallationID, PID: previous.PID, Port: previous.Port}
			if e = writePrivate(filepath.Join(dir, "job.json"), job); e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			b, e := exec.CommandContext(ctx, helper, "internal", "apply-update").CombinedOutput()
			if (e != nil) != rollback {
				t.Fatalf("helper rollback=%t: %v %s", rollback, e, b)
			}
			if e = <-oldDone; e != nil {
				t.Fatalf("old process exit: %v", e)
			}
			target, wantPhase := nextVersion, "done"
			if rollback {
				target, wantPhase = version, "rolled_back"
			}
			got := waitForUpdateStatus(t, target)
			if got.Port != previous.Port || got.InstanceID == previous.InstanceID || got.InstallationID != previous.InstallationID {
				t.Fatalf("unexpected restart: %#v", got)
			}
			var state a.UpdateStatus
			if e = readUpdateJSON(updateStatusPath(), &state); e != nil || state.Phase != wantPhase {
				t.Fatalf("update result: %+v %v", state, e)
			}
			for path, want := range map[string][]byte{store.Paths().Config: config, store.Paths().Tokens: tokens} {
				if data, e := os.ReadFile(path); e != nil || !bytes.Equal(data, want) {
					t.Fatalf("update changed user data: %s: %v", filepath.Base(path), e)
				}
			}
		})
	}
}

func cloneUpdateFixture(t *testing.T, source, dest string) string {
	t.Helper()
	f, e := os.Open(source)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	digest, e := writeUpdateBinary(dest, f, "")
	if e != nil {
		t.Fatal(e)
	}
	return digest
}

func waitForUpdateStatus(t *testing.T, wantVersion string) statusResult {
	t.Helper()
	until := time.Now().Add(7 * time.Second)
	for time.Now().Before(until) {
		if status := getStatus(); status.Running && status.Version == wantVersion {
			return status
		}
		time.Sleep(70 * time.Millisecond)
	}
	t.Fatalf("service did not start at version %s: %+v", wantVersion, getStatus())
	return statusResult{}
}

func TestUpdaterAdminEndpointCannotInstallUncheckedOrCallerSuppliedURL(t *testing.T) {
	store, err := a.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADROUTE_HOME", store.Paths().Home)
	source, _ := updateFixture(t, "v99.0.0", "", nil)
	app, err := a.NewHTTPApp(a.HTTPOptions{Store: store, Updater: newWebUpdater(3001, "test-instance", source)})
	if err != nil {
		t.Fatal(err)
	}
	request := func(path, key, origin, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3001/api/update/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d: %s", path, w.Code, want, w.Body.String())
		}
		return w
	}
	tokens := store.TokenPair()
	request("check", tokens.ProxyToken, "", "", 401)
	request("check", tokens.AdminToken, "https://other.example", "", 403)
	request("install", tokens.AdminToken, "", `{"version":"99.0.0"}`, 409)
	if w := request("check", tokens.AdminToken, "", "", 200); !strings.Contains(w.Body.String(), `"latest":"99.0.0"`) {
		t.Fatalf("new release not reported: %s", w.Body.String())
	}
	request("install", tokens.AdminToken, "", `{"version":"99.0.0","url":"https://example.com/replacement"}`, 400)
	request("install", tokens.AdminToken, "", `{"version":"99.0.1"}`, 409)
}
