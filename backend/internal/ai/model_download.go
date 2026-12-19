package ai

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	modelRepoHost     = "Cactus-Compute/needle3"
	modelRepoRevision = "c95d25b4efa1e9601e785d92438e4ade0dbddbf8"
	modelSHA256       = "c9d915eca282ed42d1a09b143b592adb4cc6744ffe2d294adf5cfc5548170c38"
	modelSize         = 35335380
)

const modelFileName = "needle3.cact"

// EnsureModel downloads the pinned Needle model and verifies its size and hash.
func EnsureModel(destPath string) error {
	if fi, err := os.Stat(destPath); err == nil {
		if fi.Size() == modelSize {
			if err := verifyModel(destPath); err == nil {
				return nil
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat model: %w", err)
	}

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create model dir: %w", err)
	}

	modelURL := modelDownloadURL()
	fmt.Fprintf(os.Stderr, "downloading Needle model from %s\n", modelURL)

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(modelURL)
	if err != nil {
		return fmt.Errorf("download model: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download model: HTTP %d", resp.StatusCode)
	}

	out, err := os.CreateTemp(dir, "needle3-*.tmp")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpName := out.Name()
	defer os.Remove(tmpName) // clean up temp on any error

	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, hash), resp.Body)
	if err != nil {
		return fmt.Errorf("read model: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close model temp file: %w", err)
	}
	if written != modelSize {
		return fmt.Errorf("model size mismatch: got %d bytes, want %d", written, modelSize)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != modelSHA256 {
		return fmt.Errorf("model checksum mismatch: got %s", actual)
	}

	// Atomically move into final location
	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("move model: %w", err)
	}

	fmt.Fprintf(os.Stderr, "Needle model saved: %s (%.1f MB)\n", destPath, float64(written)/1024/1024)
	return nil
}

func verifyModel(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return err
	}
	if size != modelSize {
		return fmt.Errorf("model size mismatch: got %d bytes, want %d", size, modelSize)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != modelSHA256 {
		return fmt.Errorf("model checksum mismatch: got %s", actual)
	}
	return nil
}

func modelDownloadURL() string {
	return fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", modelRepoHost, modelRepoRevision, modelFileName)
}
