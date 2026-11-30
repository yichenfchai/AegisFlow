package metrics

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/goccy/go-yaml"
)

// markdownHeadingSlugs returns the GitHub-style anchors of every ATX heading
// ("# Title") in markdown: lowercase, punctuation dropped and spaces turned
// into hyphens (Chinese text is preserved, as on GitHub). The alert runbook
// links point at these anchors, so a renamed heading must fail the test instead
// of leaving a dead link in the shipped rule file.
func markdownHeadingSlugs(markdown string) map[string]bool {
	slugs := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(markdown))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "#") {
			continue
		}
		text := strings.TrimLeft(line, "#")
		if text == line || !strings.HasPrefix(text, " ") {
			continue // not an ATX heading: no space after the hash marks
		}
		var slug strings.Builder
		for _, r := range strings.ToLower(strings.TrimSpace(text)) {
			switch {
			case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
				slug.WriteRune(r)
			case r == ' ':
				slug.WriteRune('-')
			}
		}
		slugs[slug.String()] = true
	}
	return slugs
}

// The Prometheus rules and Grafana dashboard under deploy/monitoring are
// deployed independently of the Go binary, so a renamed or removed metric would
// silently leave a rule or panel querying a series that no longer exists
// (Prometheus does not fail rule evaluation on unknown metrics). This test keeps
// every aegisflow_* reference in the shipped assets limited to the metric
// families this package actually exposes, and checks the structural fields the
// deployment docs promise (for/severity/summary/runbook, stable dashboard UID,
// DS_PROMETHEUS variable). It runs in the normal Go test suites (including the
// Windows job that has no PostgreSQL/Redis), so drift is caught in CI.
func TestMonitoringAssetsReferenceRealMetrics(t *testing.T) {
	monitoringDir := filepath.Join("..", "..", "..", "deploy", "monitoring")
	allowed := map[string]bool{
		MetricHTTPRequestsTotal:   true,
		MetricHTTPRequestDuration: true,
		MetricBuilds:              true,
	}
	tokenRe := regexp.MustCompile(`\baegisflow_[a-z0-9_]+`)

	// checkExpr rejects any AegisFlow metric family the service does not emit.
	// Histogram suffixes map back to their family name; exporter-only prefixes
	// are rejected because those series exist only when an exporter is deployed.
	checkExpr := func(where, expr string) {
		t.Helper()
		if strings.TrimSpace(expr) == "" {
			t.Errorf("%s: empty expression", where)
			return
		}
		for _, token := range tokenRe.FindAllString(expr, -1) {
			family := token
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				family = strings.TrimSuffix(family, suffix)
			}
			if !allowed[family] {
				t.Errorf("%s: references metric family %q (%q) which the metrics package does not expose", where, family, token)
			}
		}
		for _, exporterPrefix := range []string{"pg_", "redis_", "node_"} {
			if strings.Contains(expr, exporterPrefix) {
				t.Errorf("%s: active rules/panels must not reference exporter-only metrics (%q)", where, exporterPrefix)
			}
		}
	}
	readFile := func(name string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(monitoringDir, name))
		if err != nil {
			t.Fatalf("read deploy/monitoring/%s: %v", name, err)
		}
		return raw
	}

	// prometheus.yml: the job every rule selects must exist.
	var prometheus struct {
		RuleFiles     []string `yaml:"rule_files"`
		ScrapeConfigs []struct {
			JobName     string `yaml:"job_name"`
			MetricsPath string `yaml:"metrics_path"`
		} `yaml:"scrape_configs"`
	}
	if err := yaml.Unmarshal(readFile("prometheus.yml"), &prometheus); err != nil {
		t.Fatalf("prometheus.yml: %v", err)
	}
	jobs := map[string]bool{}
	for _, job := range prometheus.ScrapeConfigs {
		jobs[job.JobName] = true
		if job.JobName == "aegisflow-api" && job.MetricsPath != "/metrics" {
			t.Errorf("prometheus.yml: aegisflow-api job must scrape /metrics, got %q", job.MetricsPath)
		}
	}
	if !jobs["aegisflow-api"] {
		t.Fatal("prometheus.yml: missing aegisflow-api scrape job")
	}
	mountsAlerts := false
	for _, file := range prometheus.RuleFiles {
		if strings.HasSuffix(file, "alerts.yml") {
			mountsAlerts = true
		}
	}
	if !mountsAlerts {
		t.Error("prometheus.yml: rule_files must mount alerts.yml")
	}

	// alerts.yml: every active rule must select the real job, fan out only real
	// metrics, and carry the documented for/severity/summary/runbook fields. The
	// runbook anchors must also exist as headings in the monitoring README: a
	// prefix-only check would pass while every alert linked to a 404.
	runbookAnchors := markdownHeadingSlugs(string(readFile("README.md")))
	var alerts struct {
		Groups []struct {
			Name  string `yaml:"name"`
			Rules []struct {
				Alert       string            `yaml:"alert"`
				Expr        string            `yaml:"expr"`
				For         string            `yaml:"for"`
				Labels      map[string]string `yaml:"labels"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(readFile("alerts.yml"), &alerts); err != nil {
		t.Fatalf("alerts.yml: %v", err)
	}
	if len(alerts.Groups) == 0 {
		t.Fatal("alerts.yml: at least one rule group is required")
	}
	activeRules := 0
	for _, group := range alerts.Groups {
		if group.Name == "" {
			t.Error("alerts.yml: every rule group needs a name")
		}
		if len(group.Rules) == 0 {
			t.Errorf("alerts.yml: group %q has no rules", group.Name)
		}
		for _, rule := range group.Rules {
			if rule.Alert == "" {
				t.Errorf("alerts.yml: group %q has a rule without alert name", group.Name)
				continue
			}
			where := "alerts.yml/" + rule.Alert
			checkExpr(where, rule.Expr)
			if !strings.Contains(rule.Expr, `job="aegisflow-api"`) {
				t.Errorf("%s: must select job=\"aegisflow-api\"", where)
			}
			if rule.For == "" {
				t.Errorf("%s: missing \"for\"", where)
			}
			if severity := rule.Labels["severity"]; severity != "critical" && severity != "warning" && severity != "info" {
				t.Errorf("%s: labels.severity %q must be critical/warning/info", where, severity)
			}
			if rule.Annotations["summary"] == "" {
				t.Errorf("%s: missing annotations.summary", where)
			}
			if !strings.HasPrefix(rule.Annotations["runbook"], "deploy/monitoring/README.md#") {
				t.Errorf("%s: annotations.runbook must point at deploy/monitoring/README.md#anchor, got %q", where, rule.Annotations["runbook"])
			} else if anchor := strings.TrimPrefix(rule.Annotations["runbook"], "deploy/monitoring/README.md#"); !runbookAnchors[anchor] {
				t.Errorf("%s: annotations.runbook anchor #%s is missing from deploy/monitoring/README.md headings", where, anchor)
			}
			activeRules++
		}
	}
	if activeRules == 0 {
		t.Fatal("alerts.yml: no active rules")
	}

	// grafana-dashboard.json: stable UID, the DS_PROMETHEUS datasource variable
	// and only real metrics in the panel queries.
	var dashboard struct {
		UID    string `json:"uid"`
		Title  string `json:"title"`
		Panels []struct {
			Title      string `json:"title"`
			Type       string `json:"type"`
			Datasource struct {
				UID string `json:"uid"`
			} `json:"datasource"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
		Templating struct {
			List []struct {
				Name  string `json:"name"`
				Type  string `json:"type"`
				Query string `json:"query"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal(readFile("grafana-dashboard.json"), &dashboard); err != nil {
		t.Fatalf("grafana-dashboard.json: %v", err)
	}
	if dashboard.UID != "aegisflow-overview" {
		t.Errorf("dashboard UID = %q, want the stable aegisflow-overview", dashboard.UID)
	}
	if dashboard.Title == "" {
		t.Error("dashboard title is required")
	}
	datasourceVar := false
	for _, variable := range dashboard.Templating.List {
		if variable.Name == "DS_PROMETHEUS" {
			if variable.Type != "datasource" || variable.Query != "prometheus" {
				t.Errorf("DS_PROMETHEUS must be a prometheus datasource variable, got type=%q query=%q", variable.Type, variable.Query)
			}
			datasourceVar = true
		}
	}
	if !datasourceVar {
		t.Error("dashboard is missing the DS_PROMETHEUS datasource variable")
	}
	if len(dashboard.Panels) == 0 {
		t.Fatal("dashboard has no panels")
	}
	queried := 0
	for _, panel := range dashboard.Panels {
		if panel.Type == "text" {
			continue
		}
		if panel.Title == "" {
			t.Error("dashboard panel without a title")
			continue
		}
		if panel.Datasource.UID != "${DS_PROMETHEUS}" {
			t.Errorf("panel %q does not use the DS_PROMETHEUS datasource", panel.Title)
		}
		if len(panel.Targets) == 0 {
			t.Errorf("panel %q has no targets", panel.Title)
		}
		for _, target := range panel.Targets {
			checkExpr("dashboard/"+panel.Title, target.Expr)
			queried++
		}
	}
	if queried == 0 {
		t.Fatal("dashboard has no metric queries")
	}
}
