// Package config loads paperloop.toml: one file, every key optional, with
// defaults and PAPERLOOP_<SECTION>_<KEY> environment overrides.
//
// Secrets never live in the TOML file. The Anthropic key comes from the
// ANTHROPIC_API_KEY environment variable or from the file named by
// claude.api_key_file (see Claude.APIKey). Unknown keys are an error, so a
// typo (or an attempt to paste a key into the file) fails loudly.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// EnvConfig names the environment variable that points at the config file.
const EnvConfig = "PAPERLOOP_CONFIG"

// EnvAPIKey is the environment variable checked first for the Anthropic key.
const EnvAPIKey = "ANTHROPIC_API_KEY"

// Config is the whole of paperloop.toml.
type Config struct {
	Backend     Backend     `toml:"backend"`
	Claude      Claude      `toml:"claude"`
	Integration Integration `toml:"integration"`
	Server      Server      `toml:"server"`
	Poll        Poll        `toml:"poll"`
	State       State       `toml:"state"`
	Work        Work        `toml:"work"`
	PDF         PDF         `toml:"pdf"`
	CAD         CAD         `toml:"cad"`

	// Path is the file the config was read from, "" when only defaults and
	// environment were used.
	Path string `toml:"-"`
}

// Backend picks the sync backend.
type Backend struct {
	Kind      string `toml:"kind"`       // "rmapi" | "local"
	RmapiPath string `toml:"rmapi_path"` // rmapi binary (name on PATH or absolute path)
	RmapiHost string `toml:"rmapi_host"` // "" = reMarkable cloud (sync A); URL = rmfakecloud (sync B), passed to rmapi as RMAPI_HOST
	LocalRoot string `toml:"local_root"` // root dir mirroring tablet folders, for kind = "local"
}

// Claude configures the vision step.
type Claude struct {
	Model      string `toml:"model"`
	APIKeyFile string `toml:"api_key_file"` // read only if ANTHROPIC_API_KEY is unset
}

// Integration is where events go (docs/integration.md). With no URL,
// events are appended to EventsLog.
type Integration struct {
	URL       string `toml:"url"`        // webhook base URL; "" = no integration
	TokenFile string `toml:"token_file"` // bearer token file (optional, mode 600)
	EventsLog string `toml:"events_log"` // JSONL file used when url is ""
}

// Token returns the bearer token ("" when no token file is set).
func (i Integration) Token() (string, error) {
	if i.TokenFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(i.TokenFile)
	if err != nil {
		return "", fmt.Errorf("integration.token_file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// Server is the HTTP server run by the watch command: webhook triggers and
// the settings site.
type Server struct {
	Listen string `toml:"listen"`
	// ReadOnly turns off saving settings and the action buttons on the
	// settings site (status stays visible).
	ReadOnly bool `toml:"read_only"`
	// AllowedHosts are extra host names (whitespace-separated) the site
	// answers to, besides localhost and IP addresses: the name of a reverse
	// proxy or of the server on the LAN. Requests for any other Host are
	// refused, which stops DNS-rebinding pages from reaching the site.
	AllowedHosts string `toml:"allowed_hosts"`
}

// Poll is the fallback polling loop of the watch command.
type Poll struct {
	Interval time.Duration `toml:"interval"` // 0 disables polling
}

// State is where processed-item keys are remembered.
type State struct {
	Path string `toml:"path"`
}

// Work is scratch space for downloads, renders and CAD runs.
type Work struct {
	Dir string `toml:"dir"`
}

// PDF picks the page geometry of generated PDFs.
type PDF struct {
	Device string `toml:"device"` // "rm2" | "paperpro"
}

// CAD limits the build123d subprocess.
type CAD struct {
	Timeout     time.Duration `toml:"timeout"`
	FinishedDir string        `toml:"finished_dir"` // finished parts: <dir>/<model>/ + Revisions/
}

// Default returns the built-in defaults, with "~" already expanded.
func Default() Config {
	c := Config{
		Backend: Backend{
			Kind:      "local",
			RmapiPath: "rmapi",
			LocalRoot: "~/.local/share/paperloop/tablet",
		},
		Claude: Claude{
			Model:      "claude-opus-5-5",
			APIKeyFile: "~/.config/paperloop/anthropic_key",
		},
		Integration: Integration{EventsLog: "~/.local/share/paperloop/events.jsonl"},
		Server:      Server{Listen: "127.0.0.1:8793"},
		Poll:        Poll{Interval: 5 * time.Minute},
		State:       State{Path: "~/.local/share/paperloop/state.json"},
		Work:        Work{Dir: "~/.cache/paperloop"},
		PDF:         PDF{Device: "rm2"},
		CAD:         CAD{Timeout: 2 * time.Minute, FinishedDir: "~/paperloop/finished"},
	}
	c.expand()
	return c
}

// Load reads the config. path "" means: $PAPERLOOP_CONFIG if set, else
// ./paperloop.toml if it exists, else ~/.config/paperloop/paperloop.toml if
// it exists, else defaults only. A path that is named explicitly (argument or
// env) must exist. Environment overrides are applied after the file, then the
// result is validated.
func Load(path string) (Config, error) {
	explicit := path != ""
	if !explicit {
		if p := os.Getenv(EnvConfig); p != "" {
			path, explicit = p, true
		}
	}
	if !explicit {
		for _, cand := range []string{"paperloop.toml", expandHome("~/.config/paperloop/paperloop.toml")} {
			if _, err := os.Stat(cand); err == nil {
				path = cand
				break
			}
		}
	}
	var data []byte
	if path != "" {
		path = expandHome(path)
		b, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("config: %w", err)
		}
		data = b
	}
	c, err := Parse(data)
	if err != nil {
		if path != "" {
			return Config{}, fmt.Errorf("config %s: %w", path, err)
		}
		return Config{}, err
	}
	c.Path = path
	return c, nil
}

// Parse decodes TOML over the defaults, applies environment overrides and
// validates. Empty data yields defaults plus environment.
func Parse(data []byte) (Config, error) {
	c := Default()
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return Config{}, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		var hints []string
		for i, k := range und {
			keys[i] = k.String()
			if h := legacy[k[0]]; h != "" && !contains(hints, h) {
				hints = append(hints, h)
			}
		}
		err := fmt.Errorf("unknown config key(s): %s", strings.Join(keys, ", "))
		if len(hints) > 0 {
			err = fmt.Errorf("%w (%s)", err, strings.Join(hints, "; "))
		}
		return Config{}, err
	}
	if err := c.applyEnv(os.LookupEnv); err != nil {
		return Config{}, err
	}
	c.expand()
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// legacy explains sections that were removed.
var legacy = map[string]string{}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// envVar is one PAPERLOOP_* override.
type envVar struct {
	name    string
	str     *string
	dur     *time.Duration
	boolean *bool
}

// EnvNames lists every supported override variable, in config-key order.
func EnvNames() []string {
	var c Config
	vars := c.envVars()
	out := make([]string, len(vars))
	for i, v := range vars {
		out[i] = v.name
	}
	return out
}

func (c *Config) envVars() []envVar {
	s := func(n string, p *string) envVar { return envVar{name: n, str: p} }
	d := func(n string, p *time.Duration) envVar { return envVar{name: n, dur: p} }
	b := func(n string, p *bool) envVar { return envVar{name: n, boolean: p} }
	return []envVar{
		s("PAPERLOOP_BACKEND_KIND", &c.Backend.Kind),
		s("PAPERLOOP_BACKEND_RMAPI_PATH", &c.Backend.RmapiPath),
		s("PAPERLOOP_BACKEND_RMAPI_HOST", &c.Backend.RmapiHost),
		s("PAPERLOOP_BACKEND_LOCAL_ROOT", &c.Backend.LocalRoot),
		s("PAPERLOOP_CLAUDE_MODEL", &c.Claude.Model),
		s("PAPERLOOP_CLAUDE_API_KEY_FILE", &c.Claude.APIKeyFile),
		s("PAPERLOOP_INTEGRATION_URL", &c.Integration.URL),
		s("PAPERLOOP_INTEGRATION_TOKEN_FILE", &c.Integration.TokenFile),
		s("PAPERLOOP_INTEGRATION_EVENTS_LOG", &c.Integration.EventsLog),
		s("PAPERLOOP_SERVER_LISTEN", &c.Server.Listen),
		b("PAPERLOOP_SERVER_READ_ONLY", &c.Server.ReadOnly),
		s("PAPERLOOP_SERVER_ALLOWED_HOSTS", &c.Server.AllowedHosts),
		d("PAPERLOOP_POLL_INTERVAL", &c.Poll.Interval),
		s("PAPERLOOP_STATE_PATH", &c.State.Path),
		s("PAPERLOOP_WORK_DIR", &c.Work.Dir),
		s("PAPERLOOP_PDF_DEVICE", &c.PDF.Device),
		d("PAPERLOOP_CAD_TIMEOUT", &c.CAD.Timeout),
		s("PAPERLOOP_CAD_FINISHED_DIR", &c.CAD.FinishedDir),
	}
}

// applyEnv sets every override that is present in the environment. A set but
// empty variable sets the key to "" .
func (c *Config) applyEnv(lookup func(string) (string, bool)) error {
	for _, v := range c.envVars() {
		val, ok := lookup(v.name)
		if !ok {
			continue
		}
		switch {
		case v.str != nil:
			*v.str = val
		case v.dur != nil:
			dv, err := time.ParseDuration(strings.TrimSpace(val))
			if err != nil {
				return fmt.Errorf("%s: %w", v.name, err)
			}
			*v.dur = dv
		case v.boolean != nil:
			bv, err := strconv.ParseBool(strings.TrimSpace(val))
			if err != nil {
				return fmt.Errorf("%s: %w", v.name, err)
			}
			*v.boolean = bv
		}
	}
	return nil
}

func (c *Config) expand() {
	for _, p := range []*string{&c.Backend.LocalRoot, &c.Claude.APIKeyFile, &c.State.Path, &c.Work.Dir, &c.CAD.FinishedDir, &c.Backend.RmapiPath, &c.Integration.TokenFile, &c.Integration.EventsLog} {
		*p = expandHome(*p)
	}
}

// Validate checks enums, URLs and durations.
func (c Config) Validate() error {
	var errs []error
	switch c.Backend.Kind {
	case "rmapi":
		if c.Backend.RmapiPath == "" {
			errs = append(errs, errors.New("backend.rmapi_path is empty"))
		}
		if c.Backend.RmapiHost != "" {
			if err := checkURL(c.Backend.RmapiHost); err != nil {
				errs = append(errs, fmt.Errorf("backend.rmapi_host: %w", err))
			}
		}
	case "local":
		if c.Backend.LocalRoot == "" {
			errs = append(errs, errors.New("backend.local_root is empty"))
		}
	default:
		errs = append(errs, fmt.Errorf("backend.kind %q: want rmapi or local", c.Backend.Kind))
	}
	if c.Claude.Model == "" {
		errs = append(errs, errors.New("claude.model is empty"))
	}
	if c.Integration.URL != "" {
		if err := checkURL(c.Integration.URL); err != nil {
			errs = append(errs, fmt.Errorf("integration.url: %w", err))
		}
	} else if c.Integration.EventsLog == "" {
		errs = append(errs, errors.New("integration: set url or events_log"))
	}
	if c.Server.Listen == "" {
		errs = append(errs, errors.New("server.listen is empty"))
	}
	if c.Poll.Interval < 0 {
		errs = append(errs, errors.New("poll.interval is negative"))
	}
	if c.State.Path == "" {
		errs = append(errs, errors.New("state.path is empty"))
	}
	if c.Work.Dir == "" {
		errs = append(errs, errors.New("work.dir is empty"))
	}
	switch c.PDF.Device {
	case "rm2", "paperpro":
	default:
		errs = append(errs, fmt.Errorf("pdf.device %q: want rm2 or paperpro", c.PDF.Device))
	}
	if c.CAD.Timeout <= 0 {
		errs = append(errs, errors.New("cad.timeout must be positive"))
	}
	return errors.Join(errs...)
}

// APIKey returns the Anthropic key: $ANTHROPIC_API_KEY if set, else the
// trimmed contents of api_key_file.
func (c Claude) APIKey() (string, error) {
	if k := strings.TrimSpace(os.Getenv(EnvAPIKey)); k != "" {
		return k, nil
	}
	if c.APIKeyFile == "" {
		return "", fmt.Errorf("no Anthropic key: set %s or claude.api_key_file", EnvAPIKey)
	}
	b, err := os.ReadFile(c.APIKeyFile)
	if err != nil {
		return "", fmt.Errorf("no Anthropic key: %s unset and %w", EnvAPIKey, err)
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", fmt.Errorf("no Anthropic key: %s is empty", c.APIKeyFile)
	}
	return k, nil
}

// RmapiEnv returns the extra environment for an rmapi subprocess: RMAPI_HOST
// when rmapi_host is set (sync B), nothing for the reMarkable cloud.
func (b Backend) RmapiEnv() []string {
	if b.RmapiHost == "" {
		return nil
	}
	return []string{"RMAPI_HOST=" + b.RmapiHost}
}

func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is not an http(s) URL", s)
	}
	return nil
}

// expandHome turns a leading "~" or "~/" into the user's home directory.
func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~"))
}
