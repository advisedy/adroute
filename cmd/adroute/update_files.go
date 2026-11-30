package main

import (
	"adroute/internal/platform"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
)

// The file has a private parent; its executable bit is set only after its
// bytes have been checked. Files never become a replacement by partial write.
func writeUpdateBinary(path string, reader io.Reader, expected string) (string, error) {
	f, err := platform.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	var keep bool
	defer func() {
		f.Close()
		if !keep {
			_ = os.Remove(path)
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(reader, updateMaxBytes+1))
	if err != nil {
		return "", err
	}
	digest := fmt.Sprintf("%x", hash.Sum(nil))
	if n == 0 || n > updateMaxBytes || (expected != "" && digest != expected) {
		return "", errors.New("release asset size or SHA-256 mismatch")
	}
	if err = platform.ChmodFile(f, 0700); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	keep = true
	return digest, nil
}

func hashUpdateBinary(path string) (string, error) {
	f, err := platform.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	m, metaErr := platform.Stat(f)
	if err != nil || metaErr != nil || !info.Mode().IsRegular() || m.Nlink != 1 || info.Size() <= 0 || info.Size() > updateMaxBytes {
		return "", errors.New("not a regular release binary")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, updateMaxBytes+1))
	if err != nil || n != info.Size() {
		return "", errors.New("binary changed during read")
	}
	if after, e := platform.Stat(f); e != nil || m != after {
		return "", errors.New("binary changed during read")
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
