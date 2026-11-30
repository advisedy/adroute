package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const releaseOrigin = "https://github.com/advisedy/adroute"
const updateMaxBytes = 96 << 20

var stableVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

type releaseSource struct {
	origin string
	client *http.Client
}

func officialReleases() releaseSource {
	return releaseSource{origin: releaseOrigin, client: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Port() != "" {
			return errors.New("invalid release redirect")
		}
		switch req.URL.Hostname() {
		case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
			return nil
		default:
			return errors.New("invalid release redirect")
		}
	}}}
}

func updateAsset(v string) string {
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	return fmt.Sprintf("adroute_%s_%s_%s%s", v, runtime.GOOS, runtime.GOARCH, suffix)
}

func newerVersion(candidate, current string) bool {
	left, right := stableVersion.FindStringSubmatch(candidate), stableVersion.FindStringSubmatch(current)
	if left == nil || right == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(left[i])
		y, _ := strconv.Atoi(right[i])
		if x != y {
			return x > y
		}
	}
	return false
}

func (s releaseSource) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.origin+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AdRoute/"+version)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected release HTTP status %d", resp.StatusCode)
	}
	return resp, nil
}

func (s releaseSource) newer(ctx context.Context, current string) (string, error) {
	client := *s.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.origin+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AdRoute/"+version)
	response, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 300 || response.StatusCode >= 400 {
		return "", fmt.Errorf("unexpected release HTTP status %d", response.StatusCode)
	}
	location, err := response.Location()
	if err != nil {
		return "", err
	}
	resolved := location.String()
	prefix := s.origin + "/releases/tag/v"
	v := strings.TrimPrefix(resolved, prefix)
	if resolved == v || !stableVersion.MatchString(v) {
		return "", errors.New("latest release is not a stable AdRoute version")
	}
	if newerVersion(v, current) {
		return v, nil
	}
	return "", nil
}

func (s releaseSource) download(ctx context.Context, v, dest string) (string, error) {
	if !stableVersion.MatchString(v) {
		return "", errors.New("invalid release version")
	}
	name := updateAsset(v)
	base := "/releases/download/v" + v + "/"
	sums, err := s.get(ctx, base+"SHA256SUMS")
	if err != nil {
		return "", err
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(sums.Body, limit+1))
	sums.Body.Close()
	if err != nil || len(data) > limit {
		return "", errors.New("invalid release checksums")
	}
	expected := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[len(fields)-1] != name {
			continue
		}
		if len(fields) != 2 || expected != "" || !validUpdateHash(fields[0]) {
			return "", errors.New("invalid or ambiguous asset checksum")
		}
		expected = strings.ToLower(fields[0])
	}
	if expected == "" {
		return "", errors.New("no checksum for this platform")
	}
	response, err := s.get(ctx, base+name)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.ContentLength > updateMaxBytes {
		return "", errors.New("release binary exceeds size limit")
	}
	actual, err := writeUpdateBinary(dest, response.Body, expected)
	return actual, err
}

func validUpdateHash(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == sha256.Size*2 && err == nil
}
