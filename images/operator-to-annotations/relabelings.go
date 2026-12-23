package main

import (
	"slices"
	"strconv"
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/util/strutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	metaPod       = "__meta_kubernetes_pod_"
	metaContainer = metaPod + "container_"
)

// Labels of a Prometheus target that the webhook knows when it admits the
// pod, so that a rule that reads one that is absent reads it as empty.
// Every other label Prometheus or the operator gives a target is not known
// then: the pod's address, node, phase, uid and generated name, the job.
var (
	knownLabels = map[string]bool{"namespace": true, "container": true, "__meta_kubernetes_namespace": true,
		metaPod + "controller_kind": true, metaPod + "controller_name": true, metaContainer + "name": true, metaContainer + "image": true,
		metaContainer + "init": true, metaContainer + "port_name": true, metaContainer + "port_number": true, metaContainer + "port_protocol": true}
	knownPrefixes = []string{metaPod + "label_", metaPod + "labelpresent_", metaPod + "annotation_", metaPod + "annotationpresent_", "__tmp"}
)

// target is the known labels of the target that Prometheus's pod discovery
// makes of a port of the pod; of the pod itself when p is the zero Port.
func target(pod *corev1.Pod, p Port) labels.Labels {
	m := map[string]string{"namespace": pod.Namespace, "__meta_kubernetes_namespace": pod.Namespace}
	for k, v := range pod.Labels {
		k = strutil.SanitizeLabelName(k)
		m[metaPod+"label_"+k], m[metaPod+"labelpresent_"+k] = v, "true"
	}
	for k, v := range pod.Annotations {
		k = strutil.SanitizeLabelName(k)
		m[metaPod+"annotation_"+k], m[metaPod+"annotationpresent_"+k] = v, "true"
	}
	if o := metav1.GetControllerOf(pod); o != nil {
		m[metaPod+"controller_kind"], m[metaPod+"controller_name"] = o.Kind, o.Name
	}
	if p.Container != "" {
		m["container"], m[metaContainer+"name"] = p.Container, p.Container
	}
	if p.Number != 0 {
		m[metaContainer+"port_number"], m[metaContainer+"port_protocol"] = strconv.Itoa(int(p.Number)), "TCP"
	}
	add := func(c corev1.Container, init bool) {
		if c.Name != p.Container {
			return
		}
		m[metaContainer+"image"], m[metaContainer+"init"] = c.Image, strconv.FormatBool(init)
		for _, cp := range c.Ports {
			if cp.ContainerPort == p.Number {
				m[metaContainer+"port_name"] = cp.Name
			}
		}
	}
	for _, c := range pod.Spec.Containers {
		add(c, false)
	}
	for _, c := range pod.Spec.InitContainers {
		add(c, true)
	}
	return labels.FromMap(m)
}

// relabelTarget is whether an endpoint's relabelings keep the target, and
// whether that is all they do. A keep or drop on a label that is not known
// at admission is not applied. carried is false for a rule not applied, and
// for one that changes the target's labels, except the __tmp labels that
// exist for later rules to read; it is the same for every target.
func relabelTarget(rules []*relabel.Config, t labels.Labels) (keep, carried bool) {
	keep, carried = true, true
	lb := labels.NewBuilder(t)
	written := map[string]bool{} // label a rule wrote: is its value known
	known := func(name string) bool {
		if k, ok := written[name]; ok {
			return k
		}
		return lb.Get(name) != "" || knownLabels[name] ||
			slices.ContainsFunc(knownPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	}
	for _, r := range rules {
		reads, values := true, make([]string, len(r.SourceLabels))
		for i, l := range r.SourceLabels {
			reads = reads && known(string(l))
			values[i] = lb.Get(string(l))
		}
		switch r.Action {
		case relabel.KeepEqual, relabel.DropEqual, relabel.Keep, relabel.Drop:
			if r.Action == relabel.KeepEqual || r.Action == relabel.DropEqual {
				reads = reads && known(r.TargetLabel)
			}
			if !reads {
				carried = false
				continue
			}
			keep = relabel.ProcessBuilder(lb, r) && keep
			continue
		case relabel.LabelMap, relabel.LabelDrop, relabel.LabelKeep:
			carried = false
		default:
			carried = carried && strings.HasPrefix(r.TargetLabel, "__tmp")
			// a replace that does not match leaves the label as it was
			writes := r.Action != relabel.Replace || r.Regex.MatchString(strings.Join(values, r.Separator))
			written[r.TargetLabel] = reads && (writes || known(r.TargetLabel))
		}
		relabel.ProcessBuilder(lb, r)
	}
	return keep, carried
}

// carriesRelabelings is whether annotating the ports that ep's relabelings
// keep is all that ep's relabelings ask for.
func carriesRelabelings(ep *monitoringv1.PodMetricsEndpoint) bool {
	rules, err := parseRelabel(relabelConfigs(ep.RelabelConfigs))
	if err != nil {
		return false
	}
	_, carried := relabelTarget(rules, labels.EmptyLabels())
	return carried
}

// keptPorts are those of ports whose target ep's relabelings keep, and
// whether they drop the pod: every port or, when it has none, the target
// that Prometheus makes of a pod without ports. Relabelings that do not
// validate keep everything.
func keptPorts(ep *monitoringv1.PodMetricsEndpoint, pod *corev1.Pod, ports []Port) (kept []Port, dropped bool) {
	rules, err := parseRelabel(relabelConfigs(ep.RelabelConfigs))
	if err != nil || len(rules) == 0 {
		return ports, false
	}
	if len(ports) == 0 {
		keep, _ := relabelTarget(rules, target(pod, Port{}))
		return nil, !keep
	}
	for _, p := range ports {
		if keep, _ := relabelTarget(rules, target(pod, p)); keep {
			kept = append(kept, p)
		}
	}
	return kept, len(kept) == 0
}

// dropsPod is whether the relabelings of every endpoint of pm drop the pod:
// then it is not the PodMonitor's, as if spec.selector left it out.
func dropsPod(pm *monitoringv1.PodMonitor, pod *corev1.Pod) bool {
	for i := range pm.Spec.PodMetricsEndpoints {
		ep := &pm.Spec.PodMetricsEndpoints[i]
		ports, _ := resolve(ep, &pod.Spec)
		if _, dropped := keptPorts(ep, pod, ports); !dropped {
			return false
		}
	}
	return len(pm.Spec.PodMetricsEndpoints) > 0
}
