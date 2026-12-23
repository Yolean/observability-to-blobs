package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// staticConfig is one entry of static_targets_file, for endpoints on the
// node that no pod's annotations describe, such as the kubelet's. Field
// names are a Prometheus scrape config's where it has them.
type staticConfig struct {
	Scrape             string `yaml:"scrape"`
	Target             string `yaml:"target"` // host:port
	Scheme             string `yaml:"scheme"`
	MetricsPath        string `yaml:"metrics_path"`
	CollectionInterval string `yaml:"collection_interval"`
	HonorLabels        bool   `yaml:"honor_labels"`
	Authorization      struct {
		CredentialsFile string `yaml:"credentials_file"`
	} `yaml:"authorization"`
	TLSConfig struct {
		CAFile             string `yaml:"ca_file"`
		InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	} `yaml:"tls_config"`
	MetricRelabelConfigs yaml.Node `yaml:"metric_relabel_configs"`
}

// readStaticTargets reads static_targets_file, a YAML list of staticConfig.
// $NODE_IP or ${NODE_IP} in a target is the environment's. Unlike a pod's
// annotations the file is the deployment's own, so whatever is wrong in it
// is an init error.
func readStaticTargets(path string, timeout time.Duration) ([]staticTarget, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfgs []staticConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfgs); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := make([]staticTarget, 0, len(cfgs))
	for i, c := range cfgs {
		t, err := c.target(timeout)
		if err != nil {
			return nil, fmt.Errorf("%s: entry %d: %w", path, i, err)
		}
		out = append(out, staticTarget{target: t, scrape: c.Scrape, foreign: true})
	}
	return out, nil
}

func (c staticConfig) target(timeout time.Duration) (target, error) {
	t := target{scheme: orDefault(c.Scheme, "http"), path: orDefault(c.MetricsPath, defaultPath),
		honorLabels: c.HonorLabels, credentialsFile: c.Authorization.CredentialsFile}
	if c.Scrape == "" {
		return t, fmt.Errorf("no scrape, the name of the rows' scrape path")
	}
	if t.scheme != "http" && t.scheme != "https" {
		return t, fmt.Errorf("scheme %q", c.Scheme)
	}
	if !strings.HasPrefix(t.path, "/") {
		return t, fmt.Errorf("metrics_path %q does not start with /", c.MetricsPath)
	}
	// the token must not cross the network in the clear
	if t.credentialsFile != "" && t.scheme != "https" {
		return t, fmt.Errorf("authorization needs scheme https")
	}
	hostport := os.ExpandEnv(c.Target)
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return t, fmt.Errorf("target %q: %w", c.Target, err)
	}
	if host == "" {
		return t, fmt.Errorf("target %q: no host in %q", c.Target, hostport)
	}
	if t.port, err = strconv.Atoi(port); err != nil {
		return t, fmt.Errorf("target %q: bad port: %w", c.Target, err)
	}
	t.host = host
	t.key = "static/" + c.Scrape + "@" + t.url()
	if c.CollectionInterval != "" {
		if t.interval, err = time.ParseDuration(c.CollectionInterval); err != nil || t.interval <= 0 {
			return t, fmt.Errorf("collection_interval %q", c.CollectionInterval)
		}
	}
	if t.relabel, err = parseRelabel(c.MetricRelabelConfigs); err != nil {
		return t, fmt.Errorf("metric_relabel_configs: %w", err)
	}
	if t.scheme == "https" {
		tc := &tls.Config{InsecureSkipVerify: c.TLSConfig.InsecureSkipVerify}
		if f := c.TLSConfig.CAFile; f != "" {
			pem, err := os.ReadFile(f)
			if err != nil {
				return t, fmt.Errorf("ca_file: %w", err)
			}
			tc.RootCAs = x509.NewCertPool()
			if !tc.RootCAs.AppendCertsFromPEM(pem) {
				return t, fmt.Errorf("ca_file %s: no certificates", f)
			}
		}
		t.client = newClient(timeout, tc)
	}
	return t, nil
}

// authorize sets the target's bearer token, read at every scrape because a
// projected ServiceAccount token is replaced before it expires.
func (t target) authorize(req *http.Request) error {
	if t.credentialsFile == "" {
		return nil
	}
	b, err := os.ReadFile(t.credentialsFile)
	if err != nil {
		return fmt.Errorf("credentials_file: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(b)))
	return nil
}
