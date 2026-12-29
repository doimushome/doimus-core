package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

// Config holds all configuration for the application. The yaml tags describe the
// on-disk config file; fields tagged "-" are in-memory only.
type Config struct {
	Server  ServerConfig  `yaml:"server"`
	Storage StorageConfig `yaml:"storage,omitempty"`
	Plugins PluginsConfig `yaml:"plugins,omitempty"`
	AI      AIConfig      `yaml:"ai,omitempty"`
	// Timezone is the hub's default IANA zone, applied to time-based automations
	// that carry no timezone of their own (rules created before zones were sent,
	// or by scripts). Empty means the process-local zone. DOIMUS_TZ overrides it.
	Timezone     string `yaml:"timezone,omitempty"`
	GeneratedPin string `yaml:"-"` // Set only on first run — the plaintext PIN before hashing
}

type ServerConfig struct {
	Port   int    `yaml:"port"`
	Secret string `yaml:"secret"`
	// JWTSecret signs hub JWTs. It is kept separate from Secret (which keys
	// at-rest encryption) so a leaked or rotated signing key cannot decrypt
	// stored secrets and vice versa.
	JWTSecret string `yaml:"jwt_secret,omitempty"`
	Pin       string `yaml:"pin"`
	PinHash   string `yaml:"pin_hash"`
}

type StorageConfig struct {
	Path string `yaml:"path"`
}

type PluginsConfig struct {
	NodePath   string `yaml:"node_path"`
	InstallDir string `yaml:"install_dir"`
	// NodeHeapMB caps each plugin process's V8 old space. It bounds only V8 old
	// space — not native or code memory, which is often the larger part of a
	// plugin's RSS. 0 uses the built-in default (100MB).
	NodeHeapMB int `yaml:"node_heap_mb,omitempty"`
	// NodeSemiSpaceMB caps V8's young-generation semi-space per plugin process.
	// Lower values reduce committed heap high-water on small boards. 0 disables
	// the flag; the default in a generated config is 2.
	NodeSemiSpaceMB int `yaml:"node_semi_space_mb,omitempty"`
	// NodeOptimizeForSize asks V8 to favour memory size over execution speed for
	// plugin processes. Enabled in a generated config.
	NodeOptimizeForSize bool `yaml:"node_optimize_for_size,omitempty"`
}

// AIConfig controls the built-in local Needle 3 engine. Sensitive control must
// be explicitly enabled.
type AIConfig struct {
	Enabled           bool `yaml:"enabled"`
	AIAllowSensitive  bool `yaml:"allow_sensitive_control,omitempty"` // locks, heaters, valves
	AIAllowAllDevices bool `yaml:"allow_all_devices,omitempty"`       // any device type
	// WarmupDelaySeconds defers loading/warming the local model after hub boot so
	// it does not compete with plugin startup for RAM and CPU. 0 warms immediately.
	WarmupDelaySeconds int `yaml:"warmup_delay_seconds,omitempty"`
}

// UnmarshalYAML preserves the old `ai.layers: 0` opt-out while migrating
// existing layer values to the new enabled flag.
func (a *AIConfig) UnmarshalYAML(node *yaml.Node) error {
	type plain AIConfig
	decoded := plain(*a)
	if err := node.Decode(&decoded); err != nil {
		return err
	}

	var legacy struct {
		Enabled *bool `yaml:"enabled"`
		Layers  *int  `yaml:"layers"`
	}
	if err := node.Decode(&legacy); err != nil {
		return err
	}
	if legacy.Enabled == nil && legacy.Layers != nil {
		decoded.Enabled = *legacy.Layers > 0 && *legacy.Layers <= 20
	}

	*a = AIConfig(decoded)
	return nil
}

// Load reads or creates the config file, generating defaults on first run.
func Load() (*Config, error) {
	dataDir := DataDirectory()

	if err := os.MkdirAll(dataDir, 0711); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	// Traversable but not listable: plugin processes run as a separate uid and
	// need to reach their own install/source paths under the data dir, while
	// the hub's own files stay 0600 and the directory listing stays hidden.
	if err := os.Chmod(dataDir, 0711); err != nil {
		return nil, fmt.Errorf("chmod data dir: %w", err)
	}

	cfgPath := filepath.Join(dataDir, "config.yaml")

	cfg := &Config{
		Server: ServerConfig{Port: 8765},
		Storage: StorageConfig{
			Path: filepath.Join(dataDir, "doimus.db"),
		},
		Plugins: PluginsConfig{
			NodePath:            "/usr/bin/node",
			InstallDir:          filepath.Join(dataDir, "plugins"),
			NodeSemiSpaceMB:     2,
			NodeOptimizeForSize: true,
		},
		AI: AIConfig{Enabled: true, WarmupDelaySeconds: 60},
	}

	// Read the existing config over the defaults; absent keys keep their default.
	// The file does not exist on first run.
	if raw, err := os.ReadFile(cfgPath); err == nil {
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("unmarshal config: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read config: %w", err)
	}

	// The env var wins over the file so an operator can set the hub timezone
	// without editing config.yaml (mirrors the DOIMUS_DATA override).
	if tz := strings.TrimSpace(os.Getenv("DOIMUS_TZ")); tz != "" {
		cfg.Timezone = tz
	}

	// Generate secret and PIN on first run.
	changed := false
	if cfg.Server.Secret == "" {
		secret, err := generateSecret()
		if err != nil {
			return nil, fmt.Errorf("generate secret: %w", err)
		}
		cfg.Server.Secret = secret
		changed = true
	}
	if cfg.Server.JWTSecret == "" {
		jwtSecret, err := generateSecret()
		if err != nil {
			return nil, fmt.Errorf("generate jwt secret: %w", err)
		}
		cfg.Server.JWTSecret = jwtSecret
		changed = true
	}
	if cfg.Server.PinHash == "" {
		var pin string
		// SEC-04: Migrate plaintext PIN to hash if it exists.
		if cfg.Server.Pin != "" {
			pin = cfg.Server.Pin
		} else if data, err := os.ReadFile(PinFilePath()); err == nil {
			// Reuse a PIN generated during AP provisioning (see
			// cmd/provision), so the app can show it before the hub
			// switches to the home network.
			pin = strings.TrimSpace(string(data))
		}
		if pin == "" {
			var err error
			pin, err = GeneratePIN()
			if err != nil {
				return nil, fmt.Errorf("generate pin: %w", err)
			}
		}
		cfg.GeneratedPin = pin
		hash, err := HashPIN(pin)
		if err != nil {
			return nil, fmt.Errorf("hash pin: %w", err)
		}
		cfg.Server.PinHash = hash
		cfg.Server.Pin = ""
		changed = true
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8765
		changed = true
	}

	if changed {
		if err := writeConfig(cfgPath, cfg); err != nil {
			return nil, err
		}
	}

	// Ensure plugin install dir exists.
	if err := os.MkdirAll(cfg.Plugins.InstallDir, 0755); err != nil {
		return nil, fmt.Errorf("create plugin dir: %w", err)
	}

	return cfg, nil
}

var configWriteMu sync.Mutex

// writeConfig persists the full config file with owner-only permissions.
func writeConfig(path string, cfg *Config) error {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return os.Chmod(path, 0600)
}

// ConfigFilePath returns the absolute path to the config.yaml file.
// It honours the DOIMUS_DATA env var override, matching Load() behaviour.
func ConfigFilePath() string {
	return filepath.Join(DataDirectory(), "config.yaml")
}

// PinFilePath returns the absolute path to the pairing PIN file.
// Written once on first run (mode 0600) so the user can recover the PIN
// later via `make pi-pin`; same trust boundary as the config file itself.
func PinFilePath() string {
	return filepath.Join(DataDirectory(), "pairing-pin.txt")
}

// PoweroffFlagPath returns the path of the board-poweroff request flag. The
// hub writes it only after its graceful shutdown has closed the database and
// stopped every plugin; a host-side systemd path unit (doimus-poweroff.path,
// installed by the Doimus image and by `make deploy`) watches it and powers
// the board off — which is what makes pulling the SD card safe.
func PoweroffFlagPath() string {
	return filepath.Join(DataDirectory(), "poweroff-requested")
}

// SSHDesiredPath returns the path of the flag recording whether SSH on the
// board should be exposed. The hub writes it when the user flips the toggle
// in the app; a host-side systemd watcher (doimus-ssh-sync.path, installed
// by the Doimus image and by `make deploy`) starts or stops sshd to match and
// writes the outcome back beside it. Modes are 0644 — both sides are state,
// not secrets.
func SSHDesiredPath() string {
	return filepath.Join(DataDirectory(), "ssh-desired")
}

// SSHActivePath returns the path of the flag recording whether the host's
// sshd is actually running. Written by the host-side watcher after it applies
// the desired state, so the app can show what is true rather than what was
// asked. Absent on deployments without the watcher.
func SSHActivePath() string {
	return filepath.Join(DataDirectory(), "ssh-active")
}

// UpdateRequestPath returns the path of the update request flag. The hub writes
// the target version when the user taps Install in the app; a host-side systemd
// watcher (doimus-update.path/.timer, installed by the Doimus image and the
// Linux installer) consumes it, pulls that image, and recreates the container.
// The container is unprivileged and cannot replace its own image.
func UpdateRequestPath() string {
	return filepath.Join(DataDirectory(), "update-requested")
}

// UpdateStatusPath returns the path of the status file the host-side updater
// writes while it pulls and restarts the hub (pulling | restarting | done |
// failed). The hub reads it in /system/update/check so the app can show
// progress; absent on deployments without the host updater.
func UpdateStatusPath() string {
	return filepath.Join(DataDirectory(), "update-status.json")
}

// DataDirectory returns the data directory, respecting DOIMUS_DATA env var.
func DataDirectory() string {
	if d := os.Getenv("DOIMUS_DATA"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: no home directory, using /tmp/doimus (data not persisted across reboots)\n")
		return "/tmp/doimus"
	}
	return filepath.Join(home, ".doimus")
}

func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// GeneratePIN returns a new random 6-digit pairing PIN.
func GeneratePIN() (string, error) {
	max := big.NewInt(1000000)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// SetPinHash rewrites the stored PIN hash in config.yaml, clearing any legacy
// plaintext pin field. It leaves every other config value untouched.
func SetPinHash(pinHash string) error {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()

	cfgPath := ConfigFilePath()

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	var fileCfg Config
	if err := yaml.Unmarshal(raw, &fileCfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	fileCfg.Server.Pin = ""
	fileCfg.Server.PinHash = pinHash

	updated, err := yaml.Marshal(&fileCfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	if err := os.WriteFile(cfgPath, updated, 0600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return os.Chmod(cfgPath, 0600)
}

// WritePinFile persists the plaintext pairing PIN to PinFilePath (mode 0600).
// The file is the user's only durable record of the code, so it must be kept in
// sync on every PIN change (first boot and rotation).
func WritePinFile(pin string) error {
	path := PinFilePath()
	if err := os.WriteFile(path, []byte(pin+"\n"), 0600); err != nil {
		return fmt.Errorf("write pin file: %w", err)
	}
	return os.Chmod(path, 0600)
}

// SetAIAllowSensitive persists the AI policy toggle without dropping config
// keys this version does not know about. The file is replaced atomically so a
// crash cannot leave a half-written config behind.
func SetAIAllowSensitive(path string, allow bool) error {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var fileCfg map[string]any
	if err := yaml.Unmarshal(raw, &fileCfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if fileCfg == nil {
		fileCfg = map[string]any{}
	}
	aiCfg, ok := fileCfg["ai"].(map[string]any)
	if !ok {
		aiCfg = map[string]any{}
	}
	aiCfg["allow_sensitive_control"] = allow
	fileCfg["ai"] = aiCfg

	data, err := yaml.Marshal(fileCfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("set config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open config dir: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync config dir: %w", err)
	}
	return nil
}

func HashPIN(pin string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func VerifyPIN(pin, hash string) bool {
	if hash == "" {
		return false
	}
	if !strings.HasPrefix(hash, "$2") {
		return false
	}
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pin))
	return err == nil
}
