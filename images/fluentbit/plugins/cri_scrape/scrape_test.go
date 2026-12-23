package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hangingTarget is a target whose endpoint never answers until the request
// is abandoned.
func hangingTarget(t *testing.T) target {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	return target{key: "test", scheme: "http", host: host, port: p, path: "/metrics"}
}

func upOf(s scrape) (float64, bool) {
	for _, r := range s.Samples {
		if r.Name == "up" {
			return r.Value, true
		}
	}
	return 0, false
}

func TestScrapeTimeoutEmitsUpZero(t *testing.T) {
	var got []scrape
	sc := newScraper(time.Minute, 50*time.Millisecond, 1<<20, func(s scrape) { got = append(got, s) })
	if err := sc.scrapeOnce(context.Background(), hangingTarget(t), "pod", time.Now()); err == nil {
		t.Fatal("expected a timeout error")
	}
	if len(got) != 1 {
		t.Fatalf("emitted %d scrapes, want 1", len(got))
	}
	if up, ok := upOf(got[0]); !ok || up != 0 {
		t.Fatalf("up = %v (present %v), want 0", up, ok)
	}
}

// A scraper whose target was replaced or removed mid-request must not
// report the target down.
func TestScrapeCancelledByParentEmitsNothing(t *testing.T) {
	var got []scrape
	sc := newScraper(time.Minute, 10*time.Second, 1<<20, func(s scrape) { got = append(got, s) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := sc.scrapeOnce(ctx, hangingTarget(t), "pod", time.Now()); err == nil {
		t.Fatal("expected a cancellation error")
	}
	if len(got) != 0 {
		t.Fatalf("emitted %+v after the parent was cancelled", got)
	}
}

// A scrape too large for one line is several, with every sample once and in
// order; the compactor's read_json refuses a line over 16 MiB.
func TestSplitSamples(t *testing.T) {
	var all []sample
	for i := range 1000 {
		all = append(all, sample{Name: "m" + strconv.Itoa(i), Type: "gauge", Labels: map[string]string{"pod": "p"}, Value: float64(i)})
	}
	limit := 10 * sampleBytes(all[999])
	groups := splitSamples(all, limit)
	if len(groups) < 100 || len(groups) > 101 {
		t.Fatalf("%d groups, want about 100", len(groups))
	}
	n := 0
	for _, g := range groups {
		size := 0
		for _, s := range g {
			if s.Name != all[n].Name {
				t.Fatalf("sample %d is %s, want %s", n, s.Name, all[n].Name)
			}
			size += sampleBytes(s)
			n++
		}
		if size > limit {
			t.Fatalf("a group of %d bytes, the limit is %d", size, limit)
		}
	}
	if n != len(all) {
		t.Fatalf("%d samples in the groups, want %d", n, len(all))
	}
	if g := splitSamples(all[:3], 1); len(g) != 3 {
		t.Fatalf("a sample over the limit is a group of its own: %d groups", len(g))
	}
	if g := splitSamples(all, maxLineBytes); len(g) != 1 {
		t.Fatalf("%d groups for an ordinary scrape", len(g))
	}
	if g := splitSamples(nil, maxLineBytes); len(g) != 1 || len(g[0]) != 0 {
		t.Fatalf("no samples: %v", g)
	}
}

// 200k samples, more than one line may hold, leave as lines whose JSON is
// under the reader's limit even with every label value escaped.
func TestLargeScrapeLinesStayReadable(t *testing.T) {
	s := scrape{Time: time.Now(), Scrape: "pod", Namespace: "monitoring", Pod: "ksm", PodUID: "u", Container: "ksm"}
	for i := range 200000 {
		s.Samples = append(s.Samples, sample{Name: "kube_pod_labels", Type: "gauge", Value: 1,
			Labels: map[string]string{"pod": strconv.Itoa(i), "quoted": `""""""""""""""""""""""""""""""""""""""""`}})
	}
	st := &pluginState{cluster: "c", node: "n", queueMax: 1000}
	groups := splitSamples(s.Samples, maxLineBytes)
	if len(groups) < 2 {
		t.Fatal("not split")
	}
	for _, g := range groups {
		b, err := json.Marshal(st.scrapeRecord(s, g))
		if err != nil {
			t.Fatal(err)
		}
		if len(b) > 16<<20 {
			t.Fatalf("a line of %d bytes", len(b))
		}
	}
	st.enqueueScrape(s)
	if st.queued != len(groups) || st.dropped != 0 {
		t.Fatalf("queued %d dropped %d, want %d records", st.queued, st.dropped, len(groups))
	}
}

// Control characters are what JSON escaping makes longest, six bytes each.
func TestLinesOfControlCharactersStayReadable(t *testing.T) {
	s := scrape{Time: time.Now(), Scrape: "pod", Namespace: "ns", Pod: "p", PodUID: "u"}
	for i := range 7500 {
		s.Samples = append(s.Samples, sample{Name: "m", Type: "gauge", Value: 1,
			Labels: map[string]string{"i": strconv.Itoa(i), "v": strings.Repeat("\x01", 1000)}})
	}
	st := &pluginState{cluster: "c", node: "n"}
	for _, g := range splitSamples(s.Samples, maxLineBytes) {
		b, err := json.Marshal(st.scrapeRecord(s, g))
		if err != nil {
			t.Fatal(err)
		}
		if len(b) > 16<<20 {
			t.Fatalf("a line of %d bytes", len(b))
		}
	}
}

// A series that no line can hold is a failed scrape, like a body over
// body_size_limit, unless metric_relabel_configs drop it.
func TestSeriesOverALineFailsTheScrape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok 1\nhuge{v=\"%s\"} 1\n", strings.Repeat("\x01", maxLineBytes))
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	p, _ := strconv.Atoi(port)
	tg := target{key: "test", scheme: "http", host: host, port: p, path: "/metrics"}
	var got []scrape
	sc := newScraper(time.Minute, 10*time.Second, 8<<20, func(s scrape) { got = append(got, s) })
	if err := sc.scrapeOnce(context.Background(), tg, "pod", time.Now()); err == nil {
		t.Error("accepted")
	}
	var err error
	if tg.relabel, err = parseRelabel(rules(t, `
metric_relabel_configs:
- source_labels: [__name__]
  regex: huge
  action: drop
`)); err != nil {
		t.Fatal(err)
	}
	if err := sc.scrapeOnce(context.Background(), tg, "pod", time.Now()); err != nil {
		t.Errorf("with the series dropped: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("emitted %d scrapes, want 2", len(got))
	}
	for i, want := range []struct {
		up float64
		n  int
	}{{0, 4}, {1, 5}} { // up, three scrape_ series, and ok
		if up, _ := upOf(got[i]); up != want.up || len(got[i].Samples) != want.n {
			t.Errorf("scrape %d: up %v with %d samples, want %v with %d", i, up, len(got[i].Samples), want.up, want.n)
		}
	}
}

// A target that is no pod's writes no identity, not empty strings: an empty
// namespace would be a partition of its own in the daily tier.
func TestScrapeRecordWithoutPod(t *testing.T) {
	st := &pluginState{cluster: "c", node: "n"}
	rec := st.scrapeRecord(scrape{Time: time.Now(), Scrape: "kubelet", Instance: "10.0.0.1:10250"}, nil)
	for _, k := range []string{"namespace", "pod", "pod_uid", "container", "restart"} {
		if v, ok := rec[k]; ok {
			t.Errorf("%s = %q, want it absent", k, v)
		}
	}
	rec = st.scrapeRecord(scrape{Time: time.Now(), Scrape: "pod", Namespace: "ns", Pod: "p", PodUID: "u"}, nil)
	if v, ok := rec["container"]; !ok || v != "" {
		t.Errorf("a pod target's undeclared port: container %q (present %v), want \"\"", v, ok)
	}
}
