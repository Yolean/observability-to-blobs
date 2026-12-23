package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The PodMonitor that scrapes by annotation: it selects every pod of every
// namespace, names no port, and filters in relabelings alone.
const byAnnotation = `
selector: {}
namespaceSelector: {any: true}
podMetricsEndpoints:
- relabelings:
  - sourceLabels: [__meta_kubernetes_pod_annotation_example_com_scrape]
    regex: "true"
    action: keep
`

func TestRelabelingsSelectByAnnotation(t *testing.T) {
	pm := podMonitor(t, "monitoring", "by-annotation", byAnnotation)
	res := Translate("app/p", testPod(t, map[string]string{"example.com/other": "true"}, mainAndWorker), []*monitoringv1.PodMonitor{pm})
	if res.Annotations != nil || len(res.Warnings) != 0 || !strings.Contains(res.Contributions[0].Reason, "relabelings drop the pod") {
		t.Fatalf("%+v", res)
	}
	// a pod without ports: dropped too, not warned about
	res = Translate("app/p", testPod(t, nil, `containers: [{name: main}]`), []*monitoringv1.PodMonitor{pm})
	if res.Annotations != nil || len(res.Warnings) != 0 {
		t.Fatalf("%+v", res)
	}
	res = Translate("app/p", testPod(t, map[string]string{"example.com/scrape": "true"}, mainAndWorker), []*monitoringv1.PodMonitor{pm})
	if res.Annotations["io.opentelemetry.discovery.metrics.8080/enabled"] != "true" || len(res.Contributions[0].Ports) != 3 {
		t.Fatalf("%+v", res)
	}
	if _, eps := Untranslated(pm); len(eps[0]) != 0 {
		t.Fatalf("untranslated %v", eps)
	}
}

func TestRelabelings(t *testing.T) {
	for _, tc := range []struct {
		name, rules string
		want        []int32
		carried     bool
	}{
		{"one port of several, by name",
			`[{action: Keep, sourceLabels: [__meta_kubernetes_pod_container_port_name], regex: .*metrics}]`, []int32{9201, 9202}, true},
		{"one container's ports, by the operator's label",
			`[{action: drop, sourceLabels: [container], regex: worker}]`, []int32{9201, 8080}, true},
		{"a pod label, sanitized, with a port number",
			`[{action: keep, sourceLabels: [__meta_kubernetes_pod_label_app_kubernetes_io_name, __meta_kubernetes_pod_container_port_number], regex: x-y;9201}]`, []int32{9201}, true},
		{"the workload that owns the pod",
			`[{action: keep, sourceLabels: [__meta_kubernetes_pod_controller_kind], regex: DaemonSet}]`, nil, true},
		{"the namespace",
			`[{action: drop, sourceLabels: [__meta_kubernetes_namespace], regex: app}]`, nil, true},
		{"through a temporary label",
			`[{targetLabel: __tmp_keep, replacement: "yes"},
			  {sourceLabels: [__meta_kubernetes_pod_container_port_number], regex: "8.*", targetLabel: __tmp_keep, replacement: "no"},
			  {action: keep, sourceLabels: [__tmp_keep], regex: "yes"}]`, []int32{9201, 9202}, true},
		{"keepequal",
			`[{action: keepequal, sourceLabels: [__meta_kubernetes_pod_container_port_name], targetLabel: __meta_kubernetes_pod_label_port}]`, []int32{8080}, true},
		// not known at admission: scraped, and reported
		{"the pod's phase",
			`[{action: drop, sourceLabels: [__meta_kubernetes_pod_phase], regex: Pending}]`, []int32{9201, 8080, 9202}, false},
		{"one shard, by a hash of the address",
			`[{action: hashmod, sourceLabels: [__address__], modulus: 2, targetLabel: __tmp_hash}, {action: keep, sourceLabels: [__tmp_hash], regex: "0"}]`, []int32{9201, 8080, 9202}, false},
		{"the operator's job",
			`[{action: keep, sourceLabels: [job], regex: x}]`, []int32{9201, 8080, 9202}, false},
		{"a label that labelmap may have set from the node",
			`[{action: labelmap, regex: __meta_kubernetes_node_label_(.+)}, {action: keep, sourceLabels: [zone], regex: a}]`, []int32{9201, 8080, 9202}, false},
		{"a replace that does not match leaves an unknown label unknown",
			`[{sourceLabels: [container], regex: other, targetLabel: job, replacement: x}, {action: keep, sourceLabels: [job], regex: x}]`, []int32{9201, 8080, 9202}, false},
		// known, but more than a filter
		{"a filter on a label a rule set",
			`[{sourceLabels: [container], targetLabel: job}, {action: keep, sourceLabels: [job], regex: worker}]`, []int32{9202}, false},
		{"a target label",
			`[{sourceLabels: [__meta_kubernetes_pod_node_name], targetLabel: node}]`, []int32{9201, 8080, 9202}, false},
		{"another path",
			`[{targetLabel: __metrics_path__, replacement: /m}]`, []int32{9201, 8080, 9202}, false},
		{"a regex that does not compile",
			`[{action: keep, sourceLabels: [container], regex: "("}]`, []int32{9201, 8080, 9202}, false},
	} {
		pm := podMonitor(t, "app", "pm", `{selector: {}, podMetricsEndpoints: [{relabelings: `+tc.rules+`}]}`)
		pod := testPod(t, nil, mainAndWorker)
		pod.Labels = map[string]string{"app.kubernetes.io/name": "x-y", "port": "http"}
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "p-1", Controller: new(true)}}
		var got []int32
		for _, p := range Translate("app/p", pod, []*monitoringv1.PodMonitor{pm}).Contributions[0].Ports {
			got = append(got, p.Number)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: ports %v, want %v", tc.name, got, tc.want)
		}
		_, eps := Untranslated(pm)
		if carried := len(eps[0]) == 0; carried != tc.carried {
			t.Errorf("%s: untranslated %v", tc.name, eps[0])
		}
	}
}

// A pod that the relabelings drop is in no count of the report: with a
// PodMonitor that selects every pod, those are most of the cluster's.
func TestReportLeavesOutDroppedPods(t *testing.T) {
	pm := podMonitor(t, "monitoring", "by-annotation", byAnnotation)
	created := metav1.NewTime(time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC))
	pod := func(name string, ann map[string]string) corev1.Pod {
		p := testPod(t, ann, mainAndWorker)
		p.Name, p.CreationTimestamp = name, created
		return *p
	}
	asks := map[string]string{"example.com/scrape": "true"}
	annotated := pod("annotated", asks)
	for k, v := range Translate("app/annotated", testPod(t, asks, mainAndWorker), []*monitoringv1.PodMonitor{pm}).Annotations {
		annotated.Annotations[k] = v
	}
	// annotated when the webhook did not read relabelings
	before := pod("before", map[string]string{Marker: "monitoring/by-annotation", "io.opentelemetry.discovery.metrics.9201/enabled": "true"})
	r := NewReport(pm, []corev1.Pod{
		annotated, before,
		pod("dropped", nil),
		pod("dropped-preannotated", map[string]string{"prometheus.io/scrape": "true"}),
		pod("missed", map[string]string{"example.com/scrape": "true"}),
	})
	if r.Condition != Translated || r.AnnotatedCount != 1 || r.StaleCount != 1 || r.PreannotatedCount != 0 || r.SkippedCount != 1 {
		t.Fatalf("%+v", r)
	}
	if r.Annotated[0].Pod != "app/annotated" || r.Stale[0].Pod != "app/before" || r.Skipped[0].Pod != "app/missed" || r.Skipped[0].Reason != reasonNotAdmitted {
		t.Fatalf("%+v", r)
	}
}

// The same for the annotations that the agent reads itself, as commonly
// written: a pod that has them is left alone, and one that does not is not
// scraped, whatever else the relabelings do.
func TestRelabelingsPrometheusIoAnnotations(t *testing.T) {
	pm := podMonitor(t, "monitoring", "annotated-pods", `
selector: {}
namespaceSelector: {any: true}
podMetricsEndpoints:
- relabelings:
  - {action: labeldrop, regex: container}
  - {action: keep, sourceLabels: [__meta_kubernetes_pod_annotation_prometheus_io_scrape], regex: "true"}
  - {sourceLabels: [__meta_kubernetes_pod_annotation_prometheus_io_path], regex: (.+), targetLabel: __metrics_path__}
  - {sourceLabels: [__address__, __meta_kubernetes_pod_annotation_prometheus_io_port], regex: '([^:]+)(?::\d+)?;(\d+)', replacement: '$1:$2', targetLabel: __address__}
  - {action: labelmap, regex: __meta_kubernetes_pod_label_(.+)}
`)
	res := Translate("app/p", testPod(t, nil, mainAndWorker), []*monitoringv1.PodMonitor{pm})
	if res.Annotations != nil || len(res.Warnings) != 0 {
		t.Fatalf("%+v", res)
	}
	r := NewReport(pm, []corev1.Pod{
		*testPod(t, nil, mainAndWorker),
		*testPod(t, map[string]string{"prometheus.io/scrape": "true"}, mainAndWorker),
	})
	if r.Condition != PartiallyTranslated || r.SkippedCount != 0 || r.PreannotatedCount != 1 {
		t.Fatalf("%+v", r)
	}
}
