package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// isolate gives each test a fake HOME, an empty cwd and no PAPERLOOP_* or
// ANTHROPIC_API_KEY variables from the real environment.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, n := range append(EnvNames(), EnvConfig, EnvAPIKey) {
		t.Setenv(n, "")
		os.Unsetenv(n)
	}
	t.Chdir(t.TempDir())
	return home
}

func TestDefaults(t *testing.T) {
	home := isolate(t)
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Path != "" {
		t.Errorf("Path = %q, want empty", c.Path)
	}
	want := Config{
		Backend:     Backend{Kind: "local", RmapiPath: "rmapi", LocalRoot: filepath.Join(home, ".local/share/paperloop/tablet")},
		Claude:      Claude{Model: "claude-opus-5-5", APIKeyFile: filepath.Join(home, ".config/paperloop/anthropic_key")},
		Integration: Integration{EventsLog: filepath.Join(home, ".local/share/paperloop/events.jsonl")},
		Server:      Server{Listen: "127.0.0.1:8793"},
		Poll:        Poll{Interval: 5 * time.Minute},
		State:       State{Path: filepath.Join(home, ".local/share/paperloop/state.json")},
		Work:        Work{Dir: filepath.Join(home, ".cache/paperloop")},
		PDF:         PDF{Device: "rm2"},
		CAD:         CAD{Timeout: 2 * time.Minute, FinishedDir: filepath.Join(home, "paperloop/finished")},
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("defaults:\n got %+v\nwant %+v", c, want)
	}
}

func TestParseFile(t *testing.T) {
	home := isolate(t)
	data := `
[backend]
kind = "rmapi"
rmapi_path = "~/.local/bin/rmapi"
rmapi_host = "http://rmfakecloud.lan:3000"

[claude]
model = "claude-test"

[poll]
interval = "90s"

[cad]
timeout = "45s"

[pdf]
device = "paperpro"

`
	c, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend.Kind != "rmapi" || c.Backend.RmapiHost != "http://rmfakecloud.lan:3000" {
		t.Errorf("backend = %+v", c.Backend)
	}
	if c.Backend.RmapiPath != filepath.Join(home, ".local/bin/rmapi") {
		t.Errorf("rmapi_path not expanded: %q", c.Backend.RmapiPath)
	}
	if c.Claude.Model != "claude-test" {
		t.Errorf("model = %q", c.Claude.Model)
	}
	if c.Poll.Interval != 90*time.Second || c.CAD.Timeout != 45*time.Second {
		t.Errorf("durations = %v, %v", c.Poll.Interval, c.CAD.Timeout)
	}
	if c.PDF.Device != "paperpro" {
		t.Errorf("device = %q", c.PDF.Device)
	}
	// untouched keys keep defaults
	if c.Server.Listen != "127.0.0.1:8793" || c.Integration.URL != "" {
		t.Errorf("defaults lost: %+v %+v", c.Server, c.Integration)
	}
	if got := c.Backend.RmapiEnv(); !reflect.DeepEqual(got, []string{"RMAPI_HOST=http://rmfakecloud.lan:3000"}) {
		t.Errorf("RmapiEnv = %v", got)
	}
}

func TestRmapiEnvCloud(t *testing.T) {
	if env := (Backend{Kind: "rmapi"}).RmapiEnv(); env != nil {
		t.Errorf("RmapiEnv for cloud = %v, want nil", env)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	isolate(t)
	for _, data := range []string{
		"[claude]\napi_key = \"sk-ant-oops\"\n",
		"[backend]\nknd = \"local\"\n",
		"[nope]\nx = 1\n",
	} {
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), "unknown config key") {
			t.Errorf("Parse(%q) err = %v, want unknown key", data, err)
		}
		if err != nil && strings.Contains(err.Error(), "sk-ant") {
			t.Errorf("error leaks the value: %v", err)
		}
	}
}

func TestBadValues(t *testing.T) {
	isolate(t)
	cases := map[string]string{
		"[backend]\nkind = \"usb\"\n":                      "backend.kind",
		"[pdf]\ndevice = \"rm1\"\n":                        "pdf.device",
		"[cad]\ntimeout = \"0s\"\n":                        "cad.timeout",
		"[poll]\ninterval = \"-1m\"\n":                     "poll.interval",
		"[integration]\nurl = \"example-host\"\n":          "integration.url",
		"[integration]\nevents_log = \"\"\n":               "events_log",
		"[schedule]\nmorning = \"06:00\"\n":                "unknown config key",
		"[backend]\nkind=\"rmapi\"\nrmapi_host=\"nope\"\n": "backend.rmapi_host",
		"[poll]\ninterval = \"soon\"\n":                    "interval",
		"[server]\nlisten = \"\"\n":                        "server.listen",
		"[server]\nread_only = \"maybe\"\n":                "read_only",
	}
	for data, want := range cases {
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) err = %v, want mention of %q", data, err, want)
		}
	}
}

func TestEnvOverrides(t *testing.T) {
	home := isolate(t)
	t.Setenv("PAPERLOOP_BACKEND_KIND", "rmapi")
	t.Setenv("PAPERLOOP_BACKEND_RMAPI_HOST", "https://cloud.example.test")
	t.Setenv("PAPERLOOP_POLL_INTERVAL", "0")
	t.Setenv("PAPERLOOP_WORK_DIR", "~/w")
	t.Setenv("PAPERLOOP_CLAUDE_MODEL", "m")
	t.Setenv("PAPERLOOP_SERVER_LISTEN", "127.0.0.1:9999")
	// env beats file
	c, err := Parse([]byte("[server]\nlisten = \":1\"\n[backend]\nkind = \"local\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend.Kind != "rmapi" || c.Backend.RmapiHost != "https://cloud.example.test" {
		t.Errorf("backend = %+v", c.Backend)
	}
	if c.Poll.Interval != 0 {
		t.Errorf("interval = %v, want 0 (polling disabled)", c.Poll.Interval)
	}
	if c.Work.Dir != filepath.Join(home, "w") {
		t.Errorf("work.dir = %q", c.Work.Dir)
	}
	if c.Claude.Model != "m" || c.Server.Listen != "127.0.0.1:9999" {
		t.Errorf("claude/server = %+v %+v", c.Claude, c.Server)
	}

	t.Setenv("PAPERLOOP_CAD_TIMEOUT", "fast")
	if _, err := Parse(nil); err == nil || !strings.Contains(err.Error(), "PAPERLOOP_CAD_TIMEOUT") {
		t.Errorf("bad duration env err = %v", err)
	}
}

func TestEnvNamesCoverEveryKey(t *testing.T) {
	// Every leaf field of Config (except Path) must have exactly one override.
	names := EnvNames()
	leaves := 0
	ct := reflect.TypeFor[Config]()
	for i := range ct.NumField() {
		f := ct.Field(i)
		if f.Name == "Path" {
			continue
		}
		leaves += f.Type.NumField()
	}
	if len(names) != leaves {
		t.Errorf("%d env names for %d keys", len(names), leaves)
	}
	re := regexp.MustCompile(`^PAPERLOOP_[A-Z]+_[A-Z_]+$`)
	seen := map[string]bool{}
	for _, n := range names {
		if !re.MatchString(n) || seen[n] {
			t.Errorf("bad or duplicate env name %q", n)
		}
		seen[n] = true
	}
}

func TestLoadSearchOrder(t *testing.T) {
	home := isolate(t)

	// ~/.config/paperloop/paperloop.toml is used when nothing else exists.
	cfgDir := filepath.Join(home, ".config/paperloop")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userCfg := filepath.Join(cfgDir, "paperloop.toml")
	write(t, userCfg, "[claude]\nmodel = \"m0\"\n")
	c := mustLoad(t, "")
	if c.Claude.Model != "m0" || c.Path != userCfg {
		t.Errorf("user config: model=%q path=%q", c.Claude.Model, c.Path)
	}

	// ./paperloop.toml beats it.
	write(t, "paperloop.toml", "[claude]\nmodel = \"m1\"\n")
	if c := mustLoad(t, ""); c.Claude.Model != "m1" {
		t.Errorf("cwd config: model=%q", c.Claude.Model)
	}

	// $PAPERLOOP_CONFIG beats both.
	envCfg := filepath.Join(t.TempDir(), "x.toml")
	write(t, envCfg, "[claude]\nmodel = \"m2\"\n")
	t.Setenv(EnvConfig, envCfg)
	if c := mustLoad(t, ""); c.Claude.Model != "m2" {
		t.Errorf("env config: model=%q", c.Claude.Model)
	}

	// An explicit argument beats everything.
	argCfg := filepath.Join(t.TempDir(), "y.toml")
	write(t, argCfg, "[claude]\nmodel = \"m3\"\n")
	if c := mustLoad(t, argCfg); c.Claude.Model != "m3" || c.Path != argCfg {
		t.Errorf("arg config: model=%q path=%q", c.Claude.Model, c.Path)
	}

	// Explicitly named but missing is an error.
	if _, err := Load(filepath.Join(home, "missing.toml")); err == nil {
		t.Error("missing explicit config: want error")
	}
	t.Setenv(EnvConfig, filepath.Join(home, "missing.toml"))
	if _, err := Load(""); err == nil {
		t.Error("missing $PAPERLOOP_CONFIG: want error")
	}
}

func TestAPIKey(t *testing.T) {
	isolate(t)
	keyFile := filepath.Join(t.TempDir(), "key")
	c := Claude{APIKeyFile: keyFile}

	if _, err := c.APIKey(); err == nil {
		t.Error("no env, no file: want error")
	}
	write(t, keyFile, "  \n")
	if _, err := c.APIKey(); err == nil {
		t.Error("empty file: want error")
	}
	write(t, keyFile, "from-file\n")
	if k, err := c.APIKey(); err != nil || k != "from-file" {
		t.Errorf("file key = %q, %v", k, err)
	}
	t.Setenv(EnvAPIKey, "from-env")
	if k, err := c.APIKey(); err != nil || k != "from-env" {
		t.Errorf("env key = %q, %v", k, err)
	}
	if _, err := (Claude{}).APIKey(); err != nil {
		t.Errorf("env with no file: %v", err)
	}
}

// TestExampleFile keeps paperloop.example.toml in step with the loader: it
// must parse, and must mention every key.
func TestExampleFile(t *testing.T) {
	isolate(t)
	path := filepath.Join(repoRoot(t), "paperloop.example.toml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b); err != nil {
		t.Fatalf("example does not parse: %v", err)
	}
	text := string(b)
	for _, n := range EnvNames() {
		// PAPERLOOP_BACKEND_RMAPI_PATH -> rmapi_path under [backend]
		parts := strings.SplitN(strings.TrimPrefix(n, "PAPERLOOP_"), "_", 2)
		section, key := strings.ToLower(parts[0]), strings.ToLower(parts[1])
		if !strings.Contains(text, "["+section+"]") {
			t.Errorf("example lacks section [%s]", section)
		}
		if !regexp.MustCompile(`(?m)^#?\s*` + key + `\s*=`).MatchString(text) {
			t.Errorf("example lacks key %s.%s", section, key)
		}
		if !strings.Contains(text, n) {
			t.Errorf("example does not document env override %s", n)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	// tests run in the package dir; isolate() changed cwd, so use the source path.
	_, err := os.Stat(filepath.Join(pkgDir, "..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(pkgDir, "..", "..")
}

var pkgDir = func() string {
	d, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return d
}()

func mustLoad(t *testing.T, path string) Config {
	t.Helper()
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The Docker image's first-run config must load.
func TestDockerConfig(t *testing.T) {
	isolate(t)
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "docker", "paperloop.toml"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if c.State.Path != "/data/state/state.json" || c.Integration.EventsLog != "/data/events.jsonl" {
		t.Fatalf("docker config = %+v", c)
	}
}
