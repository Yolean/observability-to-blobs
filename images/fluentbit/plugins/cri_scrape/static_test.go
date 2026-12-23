package main

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, name, content string) string {
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A kubelet as the agent meets it: TLS, and a bearer token that is replaced
// while the agent runs. Its rows carry no pod, and the rules apply.
func TestStaticTargetsFileScrapesTheKubelet(t *testing.T) {
	want := "Bearer first"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte("container_cpu_usage_seconds_total{namespace=\"a\",pod=\"p\",id=\"/x\"} 1\ncontainer_tasks_state{id=\"/x\"} 2\n"))
	}))
	defer srv.Close()
	ca := writeFile(t, "ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	token := writeFile(t, "token", "first\n")
	host, port, _ := strings.Cut(srv.Listener.Addr().String(), ":")
	t.Setenv("NODE_IP", host)
	file := writeFile(t, "targets.yaml", `
- scrape: kubelet
  scheme: https
  target: ${NODE_IP}:`+port+`
  metrics_path: /metrics/cadvisor
  collection_interval: 30s
  honor_labels: true
  authorization: {credentials_file: `+token+`}
  tls_config: {ca_file: `+ca+`}
  metric_relabel_configs:
  - source_labels: [__name__]
    regex: container_cpu_.+
    action: keep
`)
	c, err := parseConfig(configGetter(map[string]string{"static_targets": "node@127.0.0.1:2021/metrics", "static_targets_file": file}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.statics) != 2 || c.statics[0].foreign || !c.statics[1].foreign || c.statics[1].scrape != "kubelet" {
		t.Fatalf("statics: %+v", c.statics)
	}
	k := c.statics[1].target
	if k.interval != 30*time.Second || !k.honorLabels || k.path != "/metrics/cadvisor" {
		t.Fatalf("target: %+v", k)
	}
	var got []scrape
	sc := newScraper(time.Minute, 5*time.Second, 1<<20, func(s scrape) { got = append(got, s) })
	if err := sc.scrapeOnce(context.Background(), k, "kubelet", time.Now()); err != nil {
		t.Fatal(err)
	}
	if up, _ := upOf(got[0]); up != 1 || got[0].Samples[0].Name != "container_cpu_usage_seconds_total" || got[0].Samples[1].Name != "up" {
		t.Fatalf("samples: %+v", got[0].Samples)
	}
	if got[0].Namespace != "" || got[0].Pod != "" {
		t.Fatalf("a kubelet's rows name a pod: %+v", got[0])
	}
	// the token as the kubelet's volume replaces it
	want = "Bearer second"
	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sc.scrapeOnce(context.Background(), k, "kubelet", time.Now()); err != nil {
		t.Fatalf("after the token was replaced: %v", err)
	}
	// a certificate that the CA did not sign is refused
	k.client = newClient(time.Second, nil)
	if err := sc.scrapeOnce(context.Background(), k, "kubelet", time.Now()); err == nil {
		t.Fatal("an unknown certificate was accepted")
	}
}

func TestStaticTargetsFileRejects(t *testing.T) {
	for name, y := range map[string]string{
		"unknown field":           "- {scrape: a, target: 'h:1', honour_labels: true}",
		"no scrape":               "- {target: 'h:1'}",
		"no port":                 "- {scrape: a, target: h}",
		"no host":                 "- {scrape: a, target: '$UNSET_HOST:1'}",
		"scheme":                  "- {scrape: a, target: 'h:1', scheme: ftp}",
		"path":                    "- {scrape: a, target: 'h:1', metrics_path: metrics}",
		"interval":                "- {scrape: a, target: 'h:1', collection_interval: soon}",
		"token over http":         "- {scrape: a, target: 'h:1', authorization: {credentials_file: /t}}",
		"missing ca":              "- {scrape: a, target: 'h:1', scheme: https, tls_config: {ca_file: /nonexistent}}",
		"rules":                   "- {scrape: a, target: 'h:1', metric_relabel_configs: [{regex: '('}]}",
		"not a list at all":       "scrape: a",
		"scrape and target twice": "- {scrape: a, target: 'h:1', metrics_path: /x}\n- {scrape: a, target: 'h:1', metrics_path: /y}",
	} {
		_, err := parseConfig(configGetter(map[string]string{"static_targets_file": writeFile(t, "t.yaml", y)}))
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseConfig(configGetter(map[string]string{"static_targets_file": "/nonexistent"})); err == nil {
		t.Error("a missing file: accepted")
	}
	if _, err := parseConfig(configGetter(map[string]string{"static_targets": "node@h:1/a,node@h:1/b"})); err == nil {
		t.Error("static_targets with one scrape and host twice: accepted")
	}
	if _, err := parseConfig(configGetter(map[string]string{"static_targets": "node@h:1/a,other@h:1/b"})); err != nil {
		t.Errorf("one host, two scrapes: %v", err)
	}
}
