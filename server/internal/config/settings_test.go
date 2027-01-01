// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const examplePath = "../../config.example.yaml"

// leaves lists the keys of every setting of t (Config): "nodes.maxNodes". A list or a map counts as one setting.
func leaves(t reflect.Type, prefix string) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		key := f.Tag.Get("yaml")
		switch {
		case key == "-":
		case f.Type.Kind() == reflect.Struct:
			out = append(out, leaves(f.Type, prefix+key+".")...)
		default:
			out = append(out, prefix+key)
		}
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sameSettings compares two configurations by their settings: an empty list is the same as none.
func sameSettings(t *testing.T, what string, got, want Config) {
	t.Helper()
	g, _ := yaml.Marshal(got)
	w, _ := yaml.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s: the example differs from the defaults\n--- got\n%s--- want\n%s", what, g, w)
	}
}

// The example holds every setting with its default. Those with another default in hosted mode are written as
// "#key: value", so a hub that starts from the example with AIGW_HOSTED=1 keeps the hosted defaults.
func TestExampleHasEverySetting(t *testing.T) {
	c, err := Load(examplePath, envMap(nil))
	if err != nil {
		t.Fatal(err)
	}
	sameSettings(t, "as it is", c, Default())
	if c, err = Load(examplePath, envMap(map[string]string{"AIGW_HOSTED": "1"})); err != nil {
		t.Fatal(err)
	}
	sameSettings(t, "AIGW_HOSTED=1", c, HostedDefaults())

	full := regexp.MustCompile(`(?m)^( *)#([a-zA-Z]+:)`).ReplaceAllString(readFile(t, examplePath), "$1$2")
	c = Default()
	if err := decodeYAML([]byte(full), &c); err != nil {
		t.Fatal(err)
	}
	sameSettings(t, "with the commented settings", c, Default())
	var file map[string]any
	if err := yaml.Unmarshal([]byte(full), &file); err != nil {
		t.Fatal(err)
	}
	for _, key := range leaves(reflect.TypeFor[Config](), "") {
		var v any = file
		for _, k := range strings.Split(key, ".") {
			m, _ := v.(map[string]any)
			if v = m[k]; v == nil {
				t.Errorf("config.example.yaml has no %s", key)
				break
			}
		}
	}
}

// Every environment variable the hub reads is named in the example, and every setting in the configuration reference.
func TestSettingsAreDocumented(t *testing.T) {
	example := readFile(t, examplePath)
	rows := regexp.MustCompile("(?m)^\\| `.*$").FindAllString(readFile(t, "../../../docs/SERVER.md"), -1)
	var env []string
	if _, err := Load("", func(k string) string { env = append(env, k); return "" }); err != nil {
		t.Fatal(err)
	}
	for _, k := range env {
		if !regexp.MustCompile(`\b` + strings.TrimSuffix(k, "_FILE") + `(_FILE)?\b`).MatchString(example) {
			t.Errorf("config.example.yaml does not name %s", k)
		}
	}
	for _, key := range leaves(reflect.TypeFor[Config](), "") {
		section, name := "", key
		if i := strings.LastIndex(key, "."); i >= 0 {
			section, name = key[:i], key[i+1:]
		}
		if !slices.ContainsFunc(rows, func(row string) bool { // `a.b`; or `a.c` / `b`; or one row for the whole section
			return strings.Contains(row, "`"+key+"`") || strings.Contains(row, "`"+key+"[]`") || strings.HasPrefix(row, "| `"+section+"` ") ||
				section != "" && strings.Contains(row, "`"+section+".") && strings.Contains(row, "`"+name+"`")
		}) {
			t.Errorf("docs/SERVER.md does not name %s", key)
		}
	}
}

func TestUnknownEnv(t *testing.T) {
	c := Default()
	c.OpenAI.Providers = []Provider{{Name: "up", APIKeyEnv: "AIGW_UP_KEY"}}
	got := UnknownEnv(c, []string{
		"AIGW_ADMIN_ALOW_FROM=10.0.0.0/8", "KINHERD_HOSTD=1", "AIGW_HOSTD=1", "AIGW_MDSN=off", "KINHERD_MDSN=off", // typos; envcompat's copy is not a second one
		"AIGW_ADMIN_ALLOW_FROM=10.0.0.0/8", "KINHERD_HOSTED=1", "AIGW_HOSTED=1", "AIGW_ADMIN_KEY=x", "AIGW_ADMIN_KEY_FILE=/x", "AIGW_CONFIG=/c",
		"AIGW_UP_KEY_FILE=/run/secrets/up", "KINHERD_UP_KEY=k", "AIGW_BACKUP_KEEP=3", "HOME=/root", "PUBLIC_BAES=x", "AIGW_NODES_MAX=100",
	})
	if want := []string{"AIGW_ADMIN_ALOW_FROM", "KINHERD_HOSTD", "KINHERD_MDSN"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Nothing a shipped file sets or suggests causes the warning.
func TestShippedFilesHaveNoUnknownEnv(t *testing.T) {
	name := regexp.MustCompile(`\b(?:AIGW|KINHERD)_[A-Z0-9_]*[A-Z0-9]\b`)
	for _, f := range []string{"../../.env.example", "../../docker-compose.yml", "../../config.example.yaml", "../../Dockerfile",
		"../../../deploy/.env.example", "../../../deploy/docker-compose.yml", "../../../deploy/docker-compose.host.yml", "../../../deploy/docker-compose.lan.yml"} {
		if got := UnknownEnv(Default(), name.FindAllString(readFile(t, f), -1)); len(got) > 0 {
			t.Errorf("%s: %v", f, got)
		}
	}
}

func TestNodesMaxVariable(t *testing.T) {
	if c, err := Load("", envMap(map[string]string{"AIGW_NODES_MAX": "500"})); err != nil || c.Nodes.MaxNodes != 500 {
		t.Errorf("AIGW_NODES_MAX: %v %d", err, c.Nodes.MaxNodes)
	}
}
