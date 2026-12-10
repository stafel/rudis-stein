package sim

import (
	"strings"
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestPodsCarryClusterIdentity pins the layer the deploy log already promised:
// the CI runs `kubectl -n shop set image` and the rollout reports pods, so the
// data has to say which namespace, node and pod every service runs in. Without
// it a k8s.* query returns nothing and the shop looks like it runs on bare metal.
func TestPodsCarryClusterIdentity(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	seen := map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name != "container.cpu.usage" {
			continue
		}
		for _, key := range []string{"k8s.namespace.name", "k8s.pod.name",
			"k8s.node.name", "k8s.container.name", "k8s.deployment.name"} {
			if m.Attrs[key] == "" {
				t.Fatalf("%s carries no %s: %v", m.Service, key, m.Attrs)
			}
		}
		if m.Attrs["k8s.namespace.name"] != model.ClusterNamespace {
			t.Fatalf("%s runs in namespace %q", m.Service, m.Attrs["k8s.namespace.name"])
		}
		if !strings.HasPrefix(m.Attrs["k8s.pod.name"], m.Service+"-") {
			t.Fatalf("pod name %q does not belong to deployment %q",
				m.Attrs["k8s.pod.name"], m.Service)
		}
		seen[m.Service] = true
	}
	for _, service := range model.PodServices() {
		if !seen[service] {
			t.Fatalf("%s has no container metrics, so it has no pod", service)
		}
	}

	// The two non-pods stay out: a mail server is a host and the helpdesk is a
	// bought SaaS. Both are deliberate asymmetries, so neither may grow a pod.
	for _, service := range []string{model.ServiceMail01, model.ServiceTicketing} {
		if seen[service] {
			t.Fatalf("%s is not a pod but emits container metrics", service)
		}
	}
}

// TestPodCpuShowsStuckNotBusy is the reason container metrics earn their place in
// this dataset: the newsletter worker is *blocked* on a full spool, and a worker
// that waits looks completely different from a worker that computes. The web tier
// falls for the opposite reason - a failed request is cheap - which is what rules
// the frontend out as the cause of the outage.
func TestPodCpuShowsStuckNotBusy(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	series := map[string][]float64{}
	for _, service := range []string{model.ServiceNewsletter, model.ServiceShopAPI,
		model.ServicePostgres} {
		for _, m := range rec.metrics {
			if m.Name == "container.cpu.usage" && m.Service == service &&
				m.Attrs["k8s.container.name"] == service {
				series[service] = append(series[service], m.Value)
			}
		}
		if len(series[service]) < 60 {
			t.Fatalf("%s has %d container samples", service, len(series[service]))
		}
	}

	newsletter := series[model.ServiceNewsletter]
	peak, trough := 0.0, 99.0
	for _, v := range newsletter {
		if v > peak {
			peak = v
		}
		if v < trough {
			trough = v
		}
	}
	if peak < 0.5 {
		t.Fatalf("the newsletter worker never rises above %.2f cores during a 12 400-message send",
			peak)
	}
	if trough > peak/4 {
		t.Fatalf("the worker never idles (min %.2f of peak %.2f), so being blocked on the spool is "+
			"invisible", trough, peak)
	}

	// The API tier collapses when it panics, and the database picks the work up.
	// Both are measured against their own resting level, not against the end of
	// the capture: the shop recovers, so every series returns to baseline.
	api, pg := series[model.ServiceShopAPI], series[model.ServicePostgres]
	if minOf(api) > api[0]/2 {
		t.Fatalf("shop-api never collapses (min %.2f of a %.2f baseline): a panicking deployment "+
			"uses less CPU, not more", minOf(api), api[0])
	}
	if maxOf(pg) < pg[0]*1.5 {
		t.Fatalf("postgres peaks at %.2f from a %.2f baseline: it is the one holding the "+
			"connection storm and the locks", maxOf(pg), pg[0])
	}
}

func minOf(values []float64) float64 {
	min := values[0]
	for _, v := range values {
		if v < min {
			min = v
		}
	}
	return min
}

func maxOf(values []float64) float64 {
	max := values[0]
	for _, v := range values {
		if v > max {
			max = v
		}
	}
	return max
}
