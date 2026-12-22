// Package backup writes and restores a Doimus hub archive: a consistent SQLite
// snapshot plus the hub's configuration.
//
// Two modes are supported:
//   - "safe" (default): server.secret and server.pin_hash are redacted from the
//     archive. On restore the hub's *current* secrets are re-applied, so paired
//     phones keep working. Suitable for routine backups.
//   - "migration": the server secret is kept in the archive so that all
//     encrypted-at-rest data (plugin configs, OAuth tokens, hub config secrets)
//     stays decryptable on a different hub. Because the archive then carries the
//     encryption key, migration archives should be passphrase-protected.
//
// A passphrase, when provided, encrypts the entire archive with scrypt +
// AES-256-GCM. Redacting server secrets keeps a (safe) backup file from being a
// usable credential store if it leaks.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/scrypt"

	"gopkg.in/yaml.v3"
)

// ErrPassphrase is the sentinel for an archive that cannot be decrypted with
// the passphrase supplied: wrong passphrase, tampered ciphertext, or a missing
// passphrase for an encrypted archive. Callers classify it with errors.Is
// instead of matching the message text.
var ErrPassphrase = errors.New("wrong passphrase")

const (
	// ArchiveDataDB is the entry holding the SQLite snapshot.
	ArchiveDataDB = "doimus.db"
	// ArchiveConfig is the (possibly secret-free) hub configuration.
	ArchiveConfig = "config.yaml"
	// ArchiveManifest describes the archive.
	ArchiveManifest = "manifest.json"

	// maxEntrySize bounds a single archive entry, so a hostile or corrupt
	// archive cannot exhaust memory.
	maxEntrySize = 256 << 20

	// encMagic marks a passphrase-encrypted archive.
	encMagic           = "doimus-backup-enc-v1"
	encMagicV2         = "doimus-backup-enc-v2"
	encryptedChunkSize = 64 << 10
	// scrypt parameters.
	scryptN      = 1 << 15
	scryptR      = 8
	scryptP      = 1
	scryptKeyLen = 32
	saltLen      = 16
	nonceLen     = 12
)

// Manifest is stored as manifest.json in the archive.
type Manifest struct {
	App       string    `json:"app"`
	Version   string    `json:"version"`
	CreatedAt time.Time `json:"created_at"`
}

const (
	// ArchivePluginsRoot is the prefix for plugin entries in the archive.
	ArchivePluginsRoot = "plugins/"
	// ArchivePluginDataRoot is the prefix for plugin state/data entries. Only
	// migration archives include it (it can hold vendor session tokens).
	ArchivePluginDataRoot = "plugin-data/"
)

// Write streams a (possibly encrypted) archive of the hub's data to w. snapshot
// must write a consistent copy of the SQLite database to the given path (the
// caller uses Store.Backup, i.e. VACUUM INTO). mode is "safe" or "migration";
// passphrase, when non-empty, encrypts the whole archive. installDir, when
// non-empty, is walked and every plugin source directory is included in the
// archive (under plugins/<package>/…) so that a restored hub can run without
// network access to fetch git repos.  .git directories are excluded.
func Write(w io.Writer, dbPath, configPath, version string, snapshot func(dst string) error, mode, passphrase string, installDir string, pluginDataDir string) error {
	if mode == "" {
		mode = "safe"
	}

	var archiveWriter io.Writer = w
	var encrypted *chunkedEncryptWriter
	if passphrase != "" {
		var err error
		encrypted, err = newChunkedEncryptWriter(w, passphrase)
		if err != nil {
			return err
		}
		archiveWriter = encrypted
	}

	gz := gzip.NewWriter(archiveWriter)
	tw := tar.NewWriter(gz)
	if err := writeArchive(tw, dbPath, configPath, version, snapshot, mode, installDir, pluginDataDir); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if encrypted != nil {
		return encrypted.Close()
	}
	return nil
}

func writeArchive(tw *tar.Writer, dbPath, configPath, version string, snapshot func(dst string) error, mode, installDir, pluginDataDir string) error {
	manifest, err := json.MarshalIndent(Manifest{
		App:       "doimus",
		Version:   version,
		CreatedAt: time.Now().UTC(),
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := writeBytes(tw, ArchiveManifest, manifest); err != nil {
		return err
	}

	if raw, err := os.ReadFile(configPath); err == nil {
		secrets := redactSecrets
		if mode == "migration" {
			secrets = keepSecrets
		}
		out, err := mergeConfig(raw, nil, secrets)
		if err != nil {
			return fmt.Errorf("merge config: %w", err)
		}
		if err := writeBytes(tw, ArchiveConfig, out); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	tmp, err := os.CreateTemp("", "doimus-backup-*.db")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if err := snapshot(tmpPath); err != nil {
		return fmt.Errorf("snapshot database: %w", err)
	}
	if mode == "migration" {
		// A migration archive carries the database encryption key, so leaving
		// the relay credential in it would let whoever restores it send
		// notifications under the original hub's identity. Keep the stable
		// recovery secret so a legitimate restored hub can move the token, but
		// drop the enrolled identity and require a fresh enrollment.
		if err := clearPushRelayIdentity(tmpPath); err != nil {
			return fmt.Errorf("clear push relay identity from migration snapshot: %w", err)
		}
	}
	if err := writeFile(tw, ArchiveDataDB, tmpPath); err != nil {
		return err
	}

	// Include installed plugins so a restored hub can run without network
	// access to fetch git repos.  .git directories are excluded because they
	// are large and never needed for a functional restore.
	if installDir != "" {
		if err := archivePluginDirs(tw, installDir); err != nil {
			return fmt.Errorf("archive plugins: %w", err)
		}
	}
	// Plugin state (sessions, local keys, caches) is only included in a
	// migration archive: a safe backup must not carry plaintext credentials
	// that a restore onto the same hub would keep using anyway.
	if mode == "migration" && pluginDataDir != "" {
		if err := archivePluginDataDir(tw, pluginDataDir); err != nil {
			return fmt.Errorf("archive plugin data: %w", err)
		}
	}
	return nil
}

// Restore applies an uploaded archive, then restarts the hub. It writes a safety copy of the
// current database and config first, and returns the directory they were saved
// to. The caller must restart the hub for the restored data to take effect.
// passphrase is required when the archive is encrypted. installDir, when
// non-empty, is where plugin directories (under plugins/<package>/) are
// extracted so that the restored hub can run without network access to fetch
// git repos.  Plugins are extracted before db/config so the new process sees
// them on startup.
func Restore(r io.Reader, dbPath, configPath, passphrase string, installDir string, pluginDataDir string) (string, error) {
	tmp, err := os.CreateTemp("", "doimus-restore-upload-*")
	if err != nil {
		return "", fmt.Errorf("create temporary archive: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("read archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temporary archive: %w", err)
	}
	return RestoreFromPath(tmp.Name(), dbPath, configPath, passphrase, installDir, pluginDataDir)
}

// RestoreFromPath restores an archive from a local file. Legacy v1 encrypted
// archives still require whole-archive buffering for AES-GCM authentication.
func RestoreFromPath(path, dbPath, configPath, passphrase string, installDir string, pluginDataDir string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	// Read just the magic header to determine if the archive is encrypted.
	hdr := make([]byte, len(encMagicV2))
	if _, err := io.ReadFull(f, hdr); err != nil {
		return "", fmt.Errorf("read archive header: %w", err)
	}

	var reader io.Reader

	if isEncrypted(hdr) {
		if passphrase == "" {
			return "", fmt.Errorf("%w: archive is encrypted; passphrase required", ErrPassphrase)
		}
		if bytes.HasPrefix(hdr, []byte(encMagicV2)) {
			plain, err := newChunkedDecryptReader(f, passphrase)
			if err != nil {
				return "", fmt.Errorf("decrypt archive: %w", err)
			}
			tmp, err := os.CreateTemp("", "doimus-restore-*.archive")
			if err != nil {
				return "", fmt.Errorf("create decrypted archive temp file: %w", err)
			}
			tmpPath := tmp.Name()
			defer os.Remove(tmpPath)
			if _, err := io.Copy(tmp, plain); err != nil {
				_ = tmp.Close()
				return "", fmt.Errorf("decrypt archive: %w", err)
			}
			if err := tmp.Close(); err != nil {
				return "", fmt.Errorf("close decrypted archive: %w", err)
			}
			plainFile, err := os.Open(tmpPath)
			if err != nil {
				return "", fmt.Errorf("open decrypted archive: %w", err)
			}
			defer plainFile.Close()
			gz, err := gzip.NewReader(plainFile)
			if err != nil {
				return "", fmt.Errorf("read archive: %w", err)
			}
			defer gz.Close()
			return restoreFromTar(tar.NewReader(gz), dbPath, configPath, installDir, pluginDataDir)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", fmt.Errorf("seek backup: %w", err)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return "", fmt.Errorf("read archive: %w", err)
		}
		plain, err := decryptArchive(data, passphrase)
		if err != nil {
			return "", fmt.Errorf("decrypt archive: %w", err)
		}
		reader = bytes.NewReader(plain)
	} else {
		// Rewind to beginning for the gzip reader.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", fmt.Errorf("seek backup: %w", err)
		}
		reader = f
	}

	gz, err := gzip.NewReader(reader)
	if err != nil {
		return "", fmt.Errorf("read archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	return restoreFromTar(tr, dbPath, configPath, installDir, pluginDataDir)
}

// restoreFromTar stages every archive entry before changing any live file. A
// malformed or truncated archive therefore leaves the hub untouched, including
// its plugin sources.
func restoreFromTar(tr *tar.Reader, dbPath, configPath, installDir, pluginDataDir string) (string, error) {
	var dbTemp *os.File
	var configBytes []byte
	var stagingRoot string
	var stagingDataRoot string
	stagedPlugins := make(map[string]pluginTarget)
	stagedData := make(map[string]pluginTarget)
	defer func() {
		if dbTemp != nil {
			_ = dbTemp.Close()
			_ = os.Remove(dbTemp.Name())
		}
		if stagingRoot != "" {
			_ = os.RemoveAll(stagingRoot)
		}
		if stagingDataRoot != "" {
			_ = os.RemoveAll(stagingDataRoot)
		}
	}()
	if pluginDataDir != "" {
		// Ensure the destination root exists before path containment checks
		// resolve symlinks against it.
		if err := os.MkdirAll(pluginDataDir, 0o711); err != nil {
			return "", fmt.Errorf("create plugin data directory: %w", err)
		}
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size > maxEntrySize {
			return "", fmt.Errorf("archive entry exceeds %d bytes", maxEntrySize)
		}
		// Plugin sources take precedence over the hub files: a plugin may
		// legitimately ship config.yaml or doimus.db, and those must not be
		// mistaken for the hub's own files.
		if installDir != "" && len(hdr.Name) > len(ArchivePluginsRoot) && strings.HasPrefix(hdr.Name, ArchivePluginsRoot) {
			dest, err := pluginRestorePath(installDir, hdr.Name)
			if err != nil {
				return "", fmt.Errorf("invalid plugin archive path %q: %w", hdr.Name, err)
			}
			// pluginRestorePath validated this name; the cleaned relative
			// path is safe to replay against the staging and install dirs.
			rel := filepath.FromSlash(path.Clean(strings.TrimPrefix(hdr.Name, ArchivePluginsRoot)))
			if stagingRoot == "" {
				stagingRoot, err = os.MkdirTemp("", "doimus-restore-plugins-*")
				if err != nil {
					return "", fmt.Errorf("create plugin staging directory: %w", err)
				}
				// Containment checks compare absolute paths; keep the
				// resolved form so /var and /private/var do not differ.
				stagingRoot, err = filepath.EvalSymlinks(stagingRoot)
				if err != nil {
					return "", fmt.Errorf("resolve plugin staging directory: %w", err)
				}
			}
			staged := filepath.Join(stagingRoot, rel)
			if err := makePluginDirs(filepath.Dir(staged), stagingRoot); err != nil {
				return "", fmt.Errorf("create plugin staging dir for %s: %w", hdr.Name, err)
			}
			if err := writeStreamAtomic(staged, tr, 0o644); err != nil {
				return "", fmt.Errorf("stage plugin file %s: %w", hdr.Name, err)
			}
			stagedPlugins[rel] = pluginTarget{rel: rel, dest: dest}
			continue
		}
		if pluginDataDir != "" && len(hdr.Name) > len(ArchivePluginDataRoot) && strings.HasPrefix(hdr.Name, ArchivePluginDataRoot) {
			dest, err := archiveRestorePath(pluginDataDir, ArchivePluginDataRoot, hdr.Name)
			if err != nil {
				return "", fmt.Errorf("invalid plugin data archive path %q: %w", hdr.Name, err)
			}
			rel := filepath.FromSlash(path.Clean(strings.TrimPrefix(hdr.Name, ArchivePluginDataRoot)))
			if stagingDataRoot == "" {
				stagingDataRoot, err = os.MkdirTemp("", "doimus-restore-plugin-data-*")
				if err != nil {
					return "", fmt.Errorf("create plugin data staging directory: %w", err)
				}
				stagingDataRoot, err = filepath.EvalSymlinks(stagingDataRoot)
				if err != nil {
					return "", fmt.Errorf("resolve plugin data staging directory: %w", err)
				}
			}
			staged := filepath.Join(stagingDataRoot, rel)
			if err := makePluginDirs(filepath.Dir(staged), stagingDataRoot); err != nil {
				return "", fmt.Errorf("create plugin data staging dir for %s: %w", hdr.Name, err)
			}
			if err := writeStreamAtomic(staged, tr, 0o600); err != nil {
				return "", fmt.Errorf("stage plugin data file %s: %w", hdr.Name, err)
			}
			stagedData[rel] = pluginTarget{rel: rel, dest: dest}
			continue
		}

		switch filepath.Base(hdr.Name) {
		case ArchiveDataDB:
			if dbTemp == nil {
				dbTemp, err = os.CreateTemp(filepath.Dir(dbPath), ".restore-db-*")
				if err != nil {
					return "", fmt.Errorf("create temporary database: %w", err)
				}
			} else {
				if err := dbTemp.Truncate(0); err != nil {
					return "", fmt.Errorf("truncate temporary database: %w", err)
				}
				if _, err := dbTemp.Seek(0, io.SeekStart); err != nil {
					return "", fmt.Errorf("rewind temporary database: %w", err)
				}
			}
			if _, err := io.Copy(dbTemp, tr); err != nil {
				return "", fmt.Errorf("read database entry: %w", err)
			}
		case ArchiveConfig:
			configBytes, err = readLimited(tr, maxEntrySize)
			if err != nil {
				return "", err
			}
		}
	}
	if dbTemp == nil {
		return "", fmt.Errorf("archive does not contain %s", ArchiveDataDB)
	}
	if err := dbTemp.Close(); err != nil {
		return "", fmt.Errorf("close temporary database: %w", err)
	}
	if configBytes != nil && archiveCarriesServerSecret(configBytes) {
		// Older migration archives predate the write-time scrub above. A
		// restored hub must not inherit the original's relay identity: disable
		// push and let the next enable enroll as its own hub id.
		if err := clearPushRelayIdentity(dbTemp.Name()); err != nil {
			return "", fmt.Errorf("clear push relay identity: %w", err)
		}
	}

	var merged []byte
	if configBytes != nil {
		var mergeErr error
		merged, mergeErr = mergeConfig(configBytes, liveConfig(configPath), inheritSecrets)
		if mergeErr != nil {
			return "", fmt.Errorf("merge config: %w", mergeErr)
		}
	}

	targets := make([]pluginTarget, 0, len(stagedPlugins))
	for _, target := range stagedPlugins {
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].rel < targets[j].rel })
	dataTargets := make([]pluginTarget, 0, len(stagedData))
	for _, target := range stagedData {
		dataTargets = append(dataTargets, target)
	}
	sort.Slice(dataTargets, func(i, j int) bool { return dataTargets[i].rel < dataTargets[j].rel })

	safety := filepath.Join(filepath.Dir(dbPath), ".restore-safety-"+time.Now().UTC().Format("20060102T150405.000000000"))
	if err := os.MkdirAll(safety, 0o700); err != nil {
		return "", err
	}
	resolvedSafety, err := filepath.EvalSymlinks(safety)
	if err != nil {
		return "", err
	}
	if err := copyIfExists(dbPath, filepath.Join(safety, filepath.Base(dbPath))); err != nil {
		return "", err
	}
	if err := copyIfExists(configPath, filepath.Join(safety, filepath.Base(configPath))); err != nil {
		return "", err
	}

	applied, err := applyStagedFiles(installDir, stagingRoot, targets, resolvedSafety, "plugins", 0o644)
	if err != nil {
		rollbackPlugins(applied, resolvedSafety, "plugins")
		return "", err
	}
	appliedData, err := applyStagedFiles(pluginDataDir, stagingDataRoot, dataTargets, resolvedSafety, "plugin-data", 0o600)
	if err != nil {
		rollbackPlugins(appliedData, resolvedSafety, "plugin-data")
		rollbackPlugins(applied, resolvedSafety, "plugins")
		return "", err
	}
	makeRestoredPluginDataAccessible(pluginDataDir, appliedData)

	if merged != nil {
		if err := writeFileAtomic(configPath, merged, 0o600); err != nil {
			rollbackPlugins(appliedData, resolvedSafety, "plugin-data")
			rollbackPlugins(applied, resolvedSafety, "plugins")
			return "", err
		}
	}

	if err := os.Rename(dbTemp.Name(), dbPath); err != nil {
		if merged != nil {
			_ = copyIfExists(filepath.Join(resolvedSafety, filepath.Base(configPath)), configPath)
		}
		rollbackPlugins(appliedData, resolvedSafety, "plugin-data")
		rollbackPlugins(applied, resolvedSafety, "plugins")
		return "", err
	}
	// Drop the previous database's WAL/SHM, which no longer match the new file.
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	return safety, nil
}

type pluginTarget struct {
	rel  string
	dest string
}

type appliedPlugin struct {
	pluginTarget
	existed bool
}

// applyStagedFiles copies staged files into a live root directory. Every file
// it replaces is first saved under the safety directory so the caller can roll
// back if a later step fails.
func applyStagedFiles(rootDir, stagingRoot string, targets []pluginTarget, safety, safetySub string, mode os.FileMode) ([]appliedPlugin, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	var applied []appliedPlugin
	for _, target := range targets {
		relPath, dest := target.rel, target.dest
		existed := false
		if _, err := os.Lstat(dest); err == nil {
			existed = true
			backupPath := filepath.Join(safety, safetySub, relPath)
			if err := makePluginDirs(filepath.Dir(backupPath), safety); err != nil {
				return applied, err
			}
			in, err := os.Open(dest)
			if err != nil {
				return applied, err
			}
			err = writeStreamAtomic(backupPath, in, 0o600)
			_ = in.Close()
			if err != nil {
				return applied, err
			}
		} else if !os.IsNotExist(err) {
			return applied, err
		}
		if err := makePluginDirs(filepath.Dir(dest), rootDir); err != nil {
			return applied, err
		}
		in, err := os.Open(filepath.Join(stagingRoot, relPath))
		if err != nil {
			return applied, err
		}
		err = writeStreamAtomic(dest, in, mode)
		_ = in.Close()
		if err != nil {
			return applied, err
		}
		applied = append(applied, appliedPlugin{pluginTarget: target, existed: existed})
	}
	return applied, nil
}

func rollbackPlugins(applied []appliedPlugin, safety, safetySub string) {
	for i := len(applied) - 1; i >= 0; i-- {
		a := applied[i]
		if !a.existed {
			_ = os.Remove(a.dest)
			continue
		}
		in, err := os.Open(filepath.Join(safety, safetySub, a.rel))
		if err != nil {
			continue
		}
		_ = writeStreamAtomic(a.dest, in, 0o600)
		_ = in.Close()
	}
}

// makeRestoredPluginDataAccessible gives restored plugin-data files and their
// directories the group permissions the plugin user needs: restored files are
// owned by the hub, and the plugin shares the hub's gid as a supplementary
// group (dirs setgid, files 0660). Best-effort: existing plugin-owned entries
// cannot be chmod'd by the hub and already have suitable permissions.
func makeRestoredPluginDataAccessible(rootDir string, applied []appliedPlugin) {
	if len(applied) == 0 {
		return
	}
	root, err := filepath.Abs(rootDir)
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	for _, a := range applied {
		_ = os.Chmod(a.dest, 0o660)
		dir := filepath.Dir(a.dest)
		for dir != root && strings.HasPrefix(dir, root+string(os.PathSeparator)) {
			_ = os.Chmod(dir, 0o770|os.ModeSetgid)
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
}

func pluginRestorePath(installDir, archiveName string) (string, error) {
	return archiveRestorePath(installDir, ArchivePluginsRoot, archiveName)
}

func archiveRestorePath(rootDir, prefix, archiveName string) (string, error) {
	relative := strings.TrimPrefix(archiveName, prefix)
	if relative == archiveName || !filepath.IsLocal(filepath.FromSlash(relative)) {
		return "", fmt.Errorf("path is not local")
	}
	clean := path.Clean(relative)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes archive directory")
	}

	root, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes archive directory")
	}
	return target, nil
}

func makePluginDirs(dir, root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("directory escapes plugin directory")
	}

	current := root
	if err := rejectSymlink(current); err != nil {
		return err
	}
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "." || part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				if err := os.Remove(current); err != nil {
					return err
				}
				if err := os.Mkdir(current, 0o755); err != nil {
					return err
				}
			} else if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", current)
			}
		case os.IsNotExist(err):
			if err := os.Mkdir(current, 0o755); err != nil {
				return err
			}
		default:
			return err
		}
		check, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if check.Mode()&os.ModeSymlink != 0 || !check.IsDir() {
			return fmt.Errorf("%s is not a directory", current)
		}
	}
	return nil
}

func rejectSymlink(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", name)
	}
	return nil
}

// isEncrypted reports whether data carries the encrypted-archive magic header.
func isEncrypted(data []byte) bool {
	return bytes.HasPrefix(data, []byte(encMagic)) || bytes.HasPrefix(data, []byte(encMagicV2))
}

type chunkedEncryptWriter struct {
	w           io.Writer
	gcm         cipher.AEAD
	noncePrefix [8]byte
	counter     uint32
	buffer      []byte
	closed      bool
}

func newChunkedEncryptWriter(w io.Writer, passphrase string) (*chunkedEncryptWriter, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	var noncePrefix [8]byte
	if _, err := rand.Read(noncePrefix[:]); err != nil {
		return nil, err
	}
	key, err := scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	header := append([]byte(encMagicV2), salt...)
	header = append(header, noncePrefix[:]...)
	if err := writeFull(w, header); err != nil {
		return nil, err
	}
	return &chunkedEncryptWriter{
		w:           w,
		gcm:         gcm,
		noncePrefix: noncePrefix,
		buffer:      make([]byte, 0, encryptedChunkSize),
	}, nil
}

func (w *chunkedEncryptWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, fmt.Errorf("write to closed encrypted archive")
	}
	total := 0
	for len(p) > 0 {
		n := encryptedChunkSize - len(w.buffer)
		if n > len(p) {
			n = len(p)
		}
		w.buffer = append(w.buffer, p[:n]...)
		p = p[n:]
		total += n
		if len(w.buffer) == encryptedChunkSize {
			if err := w.flushChunk(); err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

func (w *chunkedEncryptWriter) flushChunk() error {
	if len(w.buffer) == 0 {
		return nil
	}
	if w.counter == ^uint32(0) {
		return fmt.Errorf("encrypted archive is too large")
	}
	if err := w.writeChunk(w.buffer); err != nil {
		return err
	}
	w.counter++
	w.buffer = w.buffer[:0]
	return nil
}

func (w *chunkedEncryptWriter) writeChunk(plain []byte) error {
	nonce := chunkNonce(w.noncePrefix, w.counter)
	aad := chunkAAD(w.counter)
	sealed := w.gcm.Seal(nil, nonce, plain, aad)
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(plain)))
	if err := writeFull(w.w, size[:]); err != nil {
		return err
	}
	return writeFull(w.w, sealed)
}

func (w *chunkedEncryptWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if err := w.flushChunk(); err != nil {
		return err
	}
	nonce := chunkNonce(w.noncePrefix, w.counter)
	sealed := w.gcm.Seal(nil, nonce, nil, chunkAAD(w.counter))
	var end [4]byte
	if err := writeFull(w.w, end[:]); err != nil {
		return err
	}
	return writeFull(w.w, sealed)
}

type chunkedDecryptReader struct {
	r           io.Reader
	gcm         cipher.AEAD
	noncePrefix [8]byte
	counter     uint32
	buffer      []byte
	done        bool
}

func newChunkedDecryptReader(r io.Reader, passphrase string) (*chunkedDecryptReader, error) {
	salt := make([]byte, saltLen)
	if _, err := io.ReadFull(r, salt); err != nil {
		return nil, fmt.Errorf("read encrypted archive salt: %w", err)
	}
	var noncePrefix [8]byte
	if _, err := io.ReadFull(r, noncePrefix[:]); err != nil {
		return nil, fmt.Errorf("read encrypted archive nonce: %w", err)
	}
	key, err := scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &chunkedDecryptReader{r: r, gcm: gcm, noncePrefix: noncePrefix}, nil
}

func (r *chunkedDecryptReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.buffer) == 0 && !r.done {
		if err := r.readChunk(); err != nil {
			return 0, err
		}
	}
	if len(r.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.buffer)
	r.buffer = r.buffer[n:]
	return n, nil
}

func (r *chunkedDecryptReader) readChunk() error {
	var sizeBytes [4]byte
	if _, err := io.ReadFull(r.r, sizeBytes[:]); err != nil {
		return fmt.Errorf("read encrypted archive chunk size: %w", err)
	}
	size := binary.BigEndian.Uint32(sizeBytes[:])
	if size > encryptedChunkSize {
		return fmt.Errorf("encrypted archive chunk exceeds %d bytes", encryptedChunkSize)
	}
	sealed := make([]byte, int(size)+r.gcm.Overhead())
	if _, err := io.ReadFull(r.r, sealed); err != nil {
		return fmt.Errorf("read encrypted archive chunk: %w", err)
	}
	plain, err := r.gcm.Open(nil, chunkNonce(r.noncePrefix, r.counter), sealed, chunkAAD(r.counter))
	if err != nil {
		return fmt.Errorf("%w: authenticate encrypted archive chunk: %v", ErrPassphrase, err)
	}
	if r.counter == ^uint32(0) && size != 0 {
		return fmt.Errorf("encrypted archive is too large")
	}
	r.counter++
	if size == 0 {
		r.done = true
		return nil
	}
	r.buffer = plain
	return nil
}

func chunkNonce(prefix [8]byte, counter uint32) []byte {
	nonce := make([]byte, 12)
	copy(nonce, prefix[:])
	binary.BigEndian.PutUint32(nonce[8:], counter)
	return nonce
}

func chunkAAD(counter uint32) []byte {
	var aad [4]byte
	binary.BigEndian.PutUint32(aad[:], counter)
	return aad[:]
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// secretMode selects how a config's server secrets are handled.
type secretMode int

const (
	// redactSecrets blanks server.secret and server.pin_hash: a safe archive
	// must not double as a credential store.
	redactSecrets secretMode = iota
	// keepSecrets leaves server.secret and server.pin_hash untouched: a
	// migration archive carries the hub's encryption key, so its own secrets
	// have to stay as they are.
	keepSecrets
	// inheritSecrets makes a restored hub keep its own session credentials.
	// For a safe archive it copies the live server.secret, jwt_secret and
	// pin_hash: restoring must not invalidate paired phones or change the
	// pairing PIN. For a migration archive it keeps the archive's server.secret
	// (the key the restored database's encrypted columns need) but still keeps
	// the live jwt_secret and pin_hash, so the phone that issued the restore
	// stays signed in and the PIN on disk still matches the hash.
	inheritSecrets
)

// archiveCarriesServerSecret reports whether the archived config keeps the
// database encryption secret, i.e. whether this is a migration archive whose
// encrypted hub_config rows will be usable on another hub.
func archiveCarriesServerSecret(raw []byte) bool {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false
	}
	server, _ := doc["server"].(map[string]any)
	secret, _ := server["secret"].(string)
	return strings.TrimSpace(secret) != ""
}

// clearPushRelayIdentity removes the enrolled relay identity from a database
// snapshot while leaving the recovery secret, preferences and custom rules in
// place. The absent enabled key defaults push to off.
func clearPushRelayIdentity(dbPath string) error {
	f, err := os.Open(dbPath)
	if err != nil {
		return err
	}
	var magic [16]byte
	_, readErr := io.ReadFull(f, magic[:])
	_ = f.Close()
	if readErr != nil || string(magic[:]) != "SQLite format 3\x00" {
		// Synthetic/test fixtures and non-SQLite archives have no hub_config.
		return nil
	}

	db, err := sql.Open("sqlite3", dbPath+"?_busy_timeout=5000&_journal_mode=DELETE")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='hub_config'`).Scan(&tables); err != nil {
		return fmt.Errorf("inspect hub_config: %w", err)
	}
	if tables == 0 {
		return nil
	}
	if _, err := db.Exec(`DELETE FROM hub_config WHERE key IN ('push_relay_enabled','push_relay_hub_id','push_relay_private_key')`); err != nil {
		return fmt.Errorf("delete push relay identity: %w", err)
	}
	return nil
}

// mergeConfig applies the secret handling for the given mode to a config.yaml
// byte slice and returns the merged document.
//
// live is the hub's live config and may be nil when there is nothing to
// inherit from.
func mergeConfig(raw []byte, live map[string]any, mode secretMode) ([]byte, error) {
	if mode == keepSecrets {
		// A migration archive carries the hub's encryption key: the config is
		// archived exactly as it is.
		return raw, nil
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	server, _ := doc["server"].(map[string]any)

	switch mode {
	case redactSecrets:
		if server == nil {
			// No server section: there is nothing to redact.
			return yaml.Marshal(doc)
		}
		server["secret"] = ""
		server["jwt_secret"] = ""
		server["pin_hash"] = ""
		// Legacy plaintext PIN field (cleared on load by current configs but
		// still a credential if an older config.yaml carries it).
		server["pin"] = ""
		return yaml.Marshal(doc)

	case inheritSecrets:
		if server == nil {
			server = map[string]any{}
			doc["server"] = server
		}
		liveServer, _ := live["server"].(map[string]any)
		if secret, _ := server["secret"].(string); secret != "" {
			// Migration archive: keep its encryption secret so the restored
			// database's encrypted columns stay decryptable. The archive's
			// jwt_secret and pin_hash are not needed for that, so keep THIS
			// hub's when it has them: a replaced jwt_secret would log out the
			// phone that issued the restore, and a replaced pin_hash would stop
			// the pairing-pin.txt on disk from matching (the archive carries
			// only the hash, not the plaintext PIN file).
			if liveServer != nil {
				if v, ok := liveServer["jwt_secret"]; ok && v != "" {
					server["jwt_secret"] = v
				}
				if v, ok := liveServer["pin_hash"]; ok && v != "" {
					server["pin_hash"] = v
				}
			}
			return yaml.Marshal(doc)
		}
		if liveServer == nil {
			// No live secrets: keep the archived (secret-free) config as-is.
			return yaml.Marshal(doc)
		}
		if v, ok := liveServer["secret"]; ok {
			server["secret"] = v
		}
		if v, ok := liveServer["jwt_secret"]; ok {
			server["jwt_secret"] = v
		}
		if v, ok := liveServer["pin_hash"]; ok {
			server["pin_hash"] = v
		}
		return yaml.Marshal(doc)
	}

	return nil, fmt.Errorf("unknown secret mode %d", mode)
}

// liveConfig reads the hub's live config. A missing or broken file yields nil,
// which leaves the archived config's own (secret-free) values in place.
func liveConfig(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	return doc
}

// --- encryption helpers ---

func decryptArchive(data []byte, passphrase string) ([]byte, error) {
	off := len(encMagic)
	if len(data) < off+saltLen+nonceLen {
		return nil, fmt.Errorf("truncated encrypted archive")
	}
	salt := data[off : off+saltLen]
	off += saltLen
	nonce := data[off : off+nonceLen]
	off += nonceLen
	ct := data[off:]

	key, err := scrypt.Key([]byte(passphrase), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt archive: %v", ErrPassphrase, err)
	}
	return pt, nil
}

// archivePluginDataDir writes each plugin's state directory under
// plugin-data/<package>/ in the archive. Only regular files are included (no
// symlinks), with owner-only permissions since state can hold vendor tokens.
func archivePluginDataDir(tw *tar.Writer, root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		walkRoot := filepath.Join(root, entry.Name())
		err := filepath.Walk(walkRoot, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			tarName := filepath.ToSlash(filepath.Join(ArchivePluginDataRoot, rel))
			if info.IsDir() {
				return tw.WriteHeader(&tar.Header{
					Name:     tarName + "/",
					Typeflag: tar.TypeDir,
					Mode:     0o700,
					ModTime:  info.ModTime(),
				})
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = tarName
			hdr.Mode = 0o600
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// archivePluginDirs walks installDir and adds every non-hidden file from each
// plugin subdirectory into the archive under plugins/<package>/….  .git and
// .github directories are skipped because they are large and not needed for a
// functional restore. Symlinks are followed so their real content is archived
// rather than the bare link targets — including symlinked directories: a local
// (dev) install builds each plugin dir with every top-level entry symlinked to
// the host repo (src/, lib/, …), and a walk that does not descend into those
// links drops every file beneath them from the archive.
func archivePluginDirs(tw *tar.Writer, installDir string) error {
	entries, err := os.ReadDir(installDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no plugins directory — nothing to archive.
		}
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pkgDir := filepath.Join(installDir, entry.Name())
		// Follow top-level symlinks (dev installs symlink plugin repos into the
		// plugins dir) so their real content is archived too.
		info, err := os.Stat(pkgDir)
		if err != nil || !info.IsDir() {
			continue
		}
		relPrefix := path.Join("plugins", entry.Name())
		if err := tw.WriteHeader(&tar.Header{
			Name:     relPrefix + "/",
			Typeflag: tar.TypeDir,
			Mode:     0o755,
			ModTime:  info.ModTime(),
		}); err != nil {
			return err
		}
		ancestors := map[string]bool{}
		if resolved, err := filepath.EvalSymlinks(pkgDir); err == nil {
			ancestors[resolved] = true
		}
		if err := archivePluginTree(tw, relPrefix, pkgDir, ancestors); err != nil {
			return err
		}
	}
	return nil
}

// archivePluginTree writes the contents of realDir under tarPrefix, following
// symlinked files and directories to their targets. resolvedAncestors holds the
// real paths already on the current recursion path so a symlink loop cannot
// recurse forever.
func archivePluginTree(tw *tar.Writer, tarPrefix, realDir string, resolvedAncestors map[string]bool) error {
	entries, err := os.ReadDir(realDir)
	if err != nil {
		// Unreadable directory: skip it rather than failing the whole backup.
		fmt.Fprintf(os.Stderr, "backup: skipping unreadable plugin directory: %s (%v)\n", realDir, err)
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		// Skip .git and .github directories entirely — large and unused on restore.
		if name == ".git" || name == ".github" {
			continue
		}
		realPath := filepath.Join(realDir, name)
		// Stat (not Lstat) follows symlinks so linked files and directories are
		// archived with their real content.
		info, err := os.Stat(realPath)
		if err != nil {
			// Broken symlink or permission-denied — skip only this entry.
			fmt.Fprintf(os.Stderr, "backup: skipping unreadable plugin file: %s (%v)\n", realPath, err)
			continue
		}
		tarName := path.Join(tarPrefix, name)

		if info.IsDir() {
			resolved, err := filepath.EvalSymlinks(realPath)
			if err != nil {
				continue
			}
			if resolvedAncestors[resolved] {
				continue // symlink loop — already on this path.
			}
			hdr := &tar.Header{
				Name:     tarName + "/",
				Typeflag: tar.TypeDir,
				Mode:     0o755,
				ModTime:  info.ModTime(),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			resolvedAncestors[resolved] = true
			walkErr := archivePluginTree(tw, tarName, realPath, resolvedAncestors)
			delete(resolvedAncestors, resolved)
			if walkErr != nil {
				return walkErr
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(realPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "backup: skipping unreadable plugin file: %s (%v)\n", realPath, err)
			continue
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			_ = f.Close()
			return err
		}
		hdr.Name = tarName
		hdr.Mode = 0o644
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return err
		}
		_, copyErr := io.Copy(tw, f)
		_ = f.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

// --- tar helpers ---

func writeBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    int64(len(data)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeFile(tw *tar.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    info.Size(),
		ModTime: info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("archive entry exceeds %d bytes", limit)
	}
	return data, nil
}

// writeFileAtomic writes data to path via a temp file and rename, preserving
// owner-only permissions.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return writeStreamAtomic(path, bytes.NewReader(data), mode)
}

func writeStreamAtomic(path string, data io.Reader, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".restore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func copyIfExists(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
