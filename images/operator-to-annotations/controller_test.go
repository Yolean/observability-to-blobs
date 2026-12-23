package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReporterMetrics(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := monitoringv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pod := func(name string, ann map[string]string) *corev1.Pod {
		p := testPod(t, ann, mainAndWorker)
		p.Name = name
		return p
	}
	a := podMonitor(t, "app", "a", `{selector: {}, podMetricsEndpoints: [{port: metrics}]}`)
	b := podMonitor(t, "app", "b", `{selector: {}, podMetricsEndpoints: [{port: metrics, scrapeTimeout: 5s}]}`)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b,
		pod("missed", nil), pod("own", map[string]string{"prometheus.io/scrape": "true"})).Build()
	r := newReporter(c, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if n := testutil.CollectAndCount(r); n != 0 {
		t.Fatalf("%d series before the first report", n)
	}
	reconcile := func(name string) {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "app", Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile("a")
	reconcile("b")
	want := func(translated, partially, preannotated, skipped string) {
		t.Helper()
		if err := testutil.CollectAndCompare(r, strings.NewReader(`
# HELP operator_to_annotations_podmonitors PodMonitors by the condition of their report.
# TYPE operator_to_annotations_podmonitors gauge
operator_to_annotations_podmonitors{condition="NotTranslated"} 0
operator_to_annotations_podmonitors{condition="PartiallyTranslated"} `+partially+`
operator_to_annotations_podmonitors{condition="Translated"} `+translated+`
# HELP operator_to_annotations_pods Pods in the PodMonitors' reports, by the list they are in; a pod that two PodMonitors select counts for each.
# TYPE operator_to_annotations_pods gauge
operator_to_annotations_pods{state="annotated"} 0
operator_to_annotations_pods{state="preannotated"} `+preannotated+`
operator_to_annotations_pods{state="skipped"} `+skipped+`
operator_to_annotations_pods{state="stale"} 0
`)); err != nil {
			t.Fatal(err)
		}
	}
	want("1", "1", "2", "2")
	if err := c.Delete(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	reconcile("b")
	want("1", "0", "1", "1")
}
