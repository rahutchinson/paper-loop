package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Field is one editable config key, for the settings site.
type Field struct {
	Section string   `json:"section"`
	Key     string   `json:"key"`
	Type    string   `json:"type"`              // string | bool | duration
	File    any      `json:"file"`              // value from the file (or default), before env
	Value   any      `json:"value"`             // effective value (after env)
	Default any      `json:"default"`           // built-in default
	Env     string   `json:"env"`               // PAPERLOOP_* name
	EnvSet  bool     `json:"env_set"`           // the environment overrides the file
	Choices []string `json:"choices,omitempty"` // allowed values, if an enum
	Help    string   `json:"help,omitempty"`    // from paperloop.example.toml
	Locked  bool     `json:"locked,omitempty"`  // not editable from the settings site
}

// lockedKeys cannot be changed from the settings site, only in the config
// file or the environment: together with the *_file, *_path and *_dir keys
// they decide which files are read and written, which program is run and
// who may reach the site, so a hijacked browser session must not be able to
// repoint them (for example at a secret file, to be sent somewhere else).
var lockedKeys = map[string]bool{
	"backend.rmapi_host":     true,
	"backend.local_root":     true,
	"integration.events_log": true,
	"server.listen":          true,
	"server.read_only":       true,
	"server.allowed_hosts":   true,
	"state.path":             true,
	"work.dir":               true,
}

// Locked reports whether section.key is file/environment-only.
func Locked(id string) bool {
	if lockedKeys[id] {
		return true
	}
	for _, suf := range []string{"_file", "_path", "_dir"} {
		if strings.HasSuffix(id, suf) {
			return true
		}
	}
	return false
}

// choices are the enum keys.
var choices = map[string][]string{
	"backend.kind": {"local", "rmapi"},
	"pdf.device":   {"rm2", "paperpro"},
}

// DefaultPath is where a config is written when none was loaded:
// $PAPERLOOP_CONFIG, else ~/.config/paperloop/paperloop.toml.
func DefaultPath() string {
	if p := os.Getenv(EnvConfig); p != "" {
		return expandHome(p)
	}
	return expandHome("~/.config/paperloop/paperloop.toml")
}

// ParseFile decodes data over the defaults without environment overrides
// or validation: what the file itself says.
func ParseFile(data []byte) (Config, error) {
	c := Default()
	if _, err := toml.Decode(string(data), &c); err != nil {
		return Config{}, err
	}
	c.expand()
	return c, nil
}

// Fields lists every key: its file value (fileCfg), effective value (eff),
// default, env override and help text (from the example file, may be nil).
func Fields(fileCfg, eff Config, example []byte) []Field {
	help := HelpFromExample(example)
	def := Default()
	envs := map[string]string{}
	for _, n := range EnvNames() {
		parts := strings.SplitN(strings.TrimPrefix(n, "PAPERLOOP_"), "_", 2)
		envs[strings.ToLower(parts[0])+"."+strings.ToLower(parts[1])] = n
	}
	var out []Field
	walk(reflect.ValueOf(fileCfg), reflect.ValueOf(eff), reflect.ValueOf(def), func(sec, key string, fv, ev, dv reflect.Value) {
		id := sec + "." + key
		f := Field{Section: sec, Key: key, Env: envs[id], Help: help[id], Choices: choices[id], Locked: Locked(id)}
		f.Type, f.File = jsonVal(fv)
		_, f.Value = jsonVal(ev)
		_, f.Default = jsonVal(dv)
		if f.Env != "" {
			_, f.EnvSet = os.LookupEnv(f.Env)
		}
		out = append(out, f)
	})
	return out
}

// walk visits every section.key of three Configs in declaration order.
func walk(a, b, c reflect.Value, fn func(sec, key string, a, b, c reflect.Value)) {
	t := a.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		sec := sf.Tag.Get("toml")
		if sec == "" || sec == "-" || sf.Type.Kind() != reflect.Struct {
			continue
		}
		st := sf.Type
		for j := 0; j < st.NumField(); j++ {
			key := st.Field(j).Tag.Get("toml")
			if key == "" || key == "-" {
				continue
			}
			fn(sec, key, a.Field(i).Field(j), b.Field(i).Field(j), c.Field(i).Field(j))
		}
	}
}

func jsonVal(v reflect.Value) (string, any) {
	switch x := v.Interface().(type) {
	case time.Duration:
		return "duration", fmtDuration(x)
	case bool:
		return "bool", x
	case string:
		return "string", x
	}
	return "string", fmt.Sprint(v.Interface())
}

// fmtDuration prints "5m" rather than "5m0s".
func fmtDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Encode writes the values of c that differ from the defaults as TOML,
// under a short header. Keys left at their default are omitted, so future
// default changes still apply.
func Encode(c Config) []byte {
	var b bytes.Buffer
	b.WriteString("# paper-loop settings, written by the settings site.\n")
	b.WriteString("# Keys left out keep their defaults; paperloop.example.toml documents every key.\n")
	def := Default()
	cur := ""
	walk(reflect.ValueOf(c), reflect.ValueOf(c), reflect.ValueOf(def), func(sec, key string, v, _, d reflect.Value) {
		if reflect.DeepEqual(v.Interface(), d.Interface()) {
			return
		}
		if sec != cur {
			if cur != "" || b.Len() > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "[%s]\n", sec)
			cur = sec
		}
		fmt.Fprintf(&b, "%s = %s\n", key, tomlValue(v.Interface()))
	})
	return b.Bytes()
}

func tomlValue(v any) string {
	switch x := v.(type) {
	case bool:
		return strconv.FormatBool(x)
	case time.Duration:
		return tomlString(fmtDuration(x))
	case string:
		return tomlString(x)
	}
	return tomlString(fmt.Sprint(v))
}

// tomlString is a TOML basic string. JSON string escapes (without HTML
// escaping) are a subset of TOML's.
func tomlString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSpace(b.String())
}

// Apply sets section.key values (as the settings site sends them: strings,
// bools, duration strings) on c. Unknown keys are an error.
func Apply(c *Config, values map[string]any) error {
	known := map[string]reflect.Value{}
	v := reflect.ValueOf(c).Elem()
	walk(v, v, v, func(sec, key string, a, _, _ reflect.Value) { known[sec+"."+key] = a })
	for id, raw := range values {
		fv, ok := known[id]
		if !ok {
			return fmt.Errorf("unknown setting %s", id)
		}
		switch fv.Interface().(type) {
		case time.Duration:
			s, _ := raw.(string)
			d, err := time.ParseDuration(strings.TrimSpace(s))
			if err != nil {
				return fmt.Errorf("%s: %w", id, err)
			}
			fv.Set(reflect.ValueOf(d))
		case bool:
			bv, ok := raw.(bool)
			if !ok {
				return fmt.Errorf("%s: want true or false", id)
			}
			fv.SetBool(bv)
		case string:
			s, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%s: want a string", id)
			}
			fv.SetString(strings.TrimSpace(s))
		}
	}
	return nil
}

// Save validates c as it would load (file + environment) and writes it to
// path atomically, mode 600.
func Save(path string, c Config) error {
	data := Encode(c)
	if _, err := Parse(data); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".paperloop-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var (
	sectionRe = regexp.MustCompile(`^\[([a-z_]+)\]\s*$`)
	keyRe     = regexp.MustCompile(`^#?\s*([a-z_]+)\s*=`)
	envRe     = regexp.MustCompile(`\s*env: PAPERLOOP_[A-Z_]+\.?`)
)

// HelpFromExample maps "section.key" to the comment block above that key
// in paperloop.example.toml, without the "env: ..." notes.
func HelpFromExample(example []byte) map[string]string {
	out := map[string]string{}
	sec := ""
	var com []string
	sc := bufio.NewScanner(bytes.NewReader(example))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if m := sectionRe.FindStringSubmatch(line); m != nil {
			sec, com = m[1], nil
			continue
		}
		if m := keyRe.FindStringSubmatch(line); m != nil && sec != "" && !strings.HasPrefix(line, "# ") {
			txt := strings.TrimSpace(envRe.ReplaceAllString(strings.Join(com, " "), ""))
			out[sec+"."+m[1]] = txt
			com = nil
			continue
		}
		if strings.HasPrefix(line, "#") {
			t := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if t != "" {
				com = append(com, t)
			}
			continue
		}
		if line == "" && sec == "" {
			com = nil
		}
	}
	return out
}
