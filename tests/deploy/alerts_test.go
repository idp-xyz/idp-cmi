package deploy

import (
	"idp-cmi/internal/config"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every idp_cmi_ metric the alert rules read must be exported by the code: a renamed metric would
// otherwise turn its alert into one that can never fire.
func TestAlertRulesUseExportedMetrics(t *testing.T) {
	rules, err := os.ReadFile("../../deploy/observability/alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var src strings.Builder
	for _, root := range []string{"../../internal", "../../cmd"} {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				b, _ := os.ReadFile(p)
				src.Write(b)
			}
			return nil
		})
	}
	code := src.String()
	// the HTTP middleware builds idp_cmi_http_* from a prefix
	exported := func(m string) bool {
		base := regexp.MustCompile(`_(bucket|sum|count)$`).ReplaceAllString(m, "")
		if strings.HasPrefix(base, "idp_cmi_http_") {
			return strings.Contains(code, `"idp_cmi"`) && strings.Contains(code, `_`+strings.TrimPrefix(base, "idp_cmi_"))
		}
		return strings.Contains(code, `"`+base+`"`)
	}
	seen := 0
	for _, m := range regexp.MustCompile(`idp_cmi_[a-z_]+`).FindAllString(string(rules), -1) {
		seen++
		if !exported(m) {
			t.Errorf("alerts.yaml reads %s, which no code exports", m)
		}
	}
	if seen == 0 {
		t.Fatal("no idp_cmi_ metric found in alerts.yaml")
	}
}

// Every route a rule names must be a route of the API, written as the mux has it: that is the label's value (internal/api, the test
// of the real stack). A rule for a route that no request carries can never fire, and one that leaves such a route out leaves nothing out. An
// exclusion may also name "unmatched", which is what the metrics call a request that matched no route.
func TestAlertRulesNameRealRoutes(t *testing.T) {
	rules, err := os.ReadFile("../../deploy/observability/alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../../internal/api/*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
			routes[m[1]] = true
		}
	}
	found := regexp.MustCompile(`route(=~|!~|!=|=)"([^"]*)"`).FindAllStringSubmatch(string(rules), -1)
	if len(found) == 0 || len(routes) == 0 {
		t.Fatalf("%d rules name a route, the API has %d", len(found), len(routes))
	}
	for _, m := range found {
		names := []string{m[2]}
		if strings.HasSuffix(m[1], "~") {
			names = strings.Split(m[2], "|")
		}
		for _, name := range names {
			if !routes[name] && !(name == "unmatched" && strings.HasPrefix(m[1], "!")) {
				t.Errorf("alerts.yaml names the route %q (%s), which the API does not have", name, m[0])
			}
		}
	}
}

// Every alert must have, in alerts_test.yaml, a case in which it fires and a case in which it stays quiet. promtool runs the cases there are
// and says nothing about a rule that has none; and a rule that is only shown to fire may fire always.
func TestEveryAlertFiresAndStaysQuietInATest(t *testing.T) {
	read := func(file string, into any) {
		t.Helper()
		b, err := os.ReadFile("../../deploy/observability/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, into); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	var rules struct {
		Groups []struct {
			Rules []struct {
				Alert string `yaml:"alert"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	read("alerts.yaml", &rules)
	var tests struct {
		Tests []struct {
			Cases []struct {
				Alert string `yaml:"alertname"`
				Exp   []any  `yaml:"exp_alerts"`
			} `yaml:"alert_rule_test"`
		} `yaml:"tests"`
	}
	read("alerts_test.yaml", &tests)
	fires, quiet := map[string]bool{}, map[string]bool{}
	for _, g := range tests.Tests {
		for _, c := range g.Cases {
			if len(c.Exp) > 0 {
				fires[c.Alert] = true
			} else {
				quiet[c.Alert] = true
			}
		}
	}
	seen := 0
	for _, g := range rules.Groups {
		for _, r := range g.Rules {
			if r.Alert == "" { // a recording rule
				continue
			}
			seen++
			if !fires[r.Alert] {
				t.Errorf("alerts_test.yaml has no case in which %s fires (exp_alerts with an alert)", r.Alert)
			}
			if !quiet[r.Alert] {
				t.Errorf("alerts_test.yaml has no case in which %s stays quiet (exp_alerts: [])", r.Alert)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no alert found in alerts.yaml")
	}
}

// The CMI's shipped configuration (the ConfigMap in cmi.yaml) must load with the service's own loader, and carry the
// calibrated retrieval settings of ADR-0001 D37: a typo in a key would otherwise be found at the first rollout.
func TestShippedConfigLoads(t *testing.T) {
	var cfg string
	for _, d := range load(t, "cmi.yaml") {
		if str(d, "kind") == "ConfigMap" && str(d, "metadata", "name") == "idp-cmi-config" {
			cfg = str(d, "data", "cmi.yaml")
		}
	}
	if cfg == "" {
		t.Fatal("no idp-cmi-config ConfigMap")
	}
	p := filepath.Join(t.TempDir(), "cmi.yaml")
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// apiKeyFile entries point at files that exist only in the Pod
	cfg = strings.ReplaceAll(cfg, "apiKeyFile:", "# apiKeyFile:")
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	e := f.Embedding
	if e == nil || e.Floor != 0.40 || e.LexicalBlend != 0.05 || !strings.HasPrefix(e.QueryPrefix, "Instruct:") || !strings.HasSuffix(e.QueryPrefix, "\nQuery: ") {
		t.Fatalf("embedding calibration: %+v", e)
	}
	if f.Rerank != nil {
		t.Fatal("the reranker is off by default (ADR-0001 D39)")
	}
	if f.Limits == nil || f.Limits.MaxRecordsPerScope == 0 {
		t.Fatalf("limits: %+v", f.Limits)
	}
}
