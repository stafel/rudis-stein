package sim

import (
	"time"

	"github.com/rudisstein/shop-sim/internal/emit"
	"github.com/rudisstein/shop-sim/internal/model"
)

// podProfile is the resting footprint of one pod. The numbers are a small
// self-built Go/Python shop: a few hundred megabytes each, a fraction of a core.
type podProfile struct {
	cpu    float64 // cores at rest
	memMiB float64 // resident memory at rest
}

// podBase is the state of each deployment before the story starts. mail01 and
// ticketing are absent on purpose: the mail server is a host and the helpdesk is
// a bought SaaS, so neither is a pod.
var podBase = map[string]podProfile{
	model.ServiceShopWeb:         {cpu: 0.28, memMiB: 180},
	model.ServiceShopAPI:         {cpu: 0.22, memMiB: 240},
	model.ServiceCatalog:         {cpu: 0.10, memMiB: 120},
	model.ServiceCart:            {cpu: 0.07, memMiB: 90},
	model.ServiceCheckout:        {cpu: 0.06, memMiB: 140},
	model.ServiceCustomerAccount: {cpu: 0.03, memMiB: 70},
	model.ServiceNewsletter:      {cpu: 0.04, memMiB: 320},
	model.ServiceMailRelay:       {cpu: 0.02, memMiB: 60},
	model.ServicePostgres:        {cpu: 0.42, memMiB: 1200},
	model.ServiceDelivery:        {cpu: 0.01, memMiB: 200},
	model.ServiceKubeState:       {cpu: 0.02, memMiB: 90},
}

// podSample is one pod's container footprint at a scrape.
type podSample struct {
	service string
	cpu     float64
	memMiB  float64
}

// podFootprints is the per-container CPU and memory a cAdvisor-backed pipeline
// would report. The interesting part is the *direction* of each pod during the
// incident, not the absolute number:
//
//   - the web tier drops when everything answers 5xx, because a failed request is
//     cheap. That is what rules the frontend out as the cause;
//   - shop-api falls to almost nothing, which is what a panicking process looks
//     like from the outside;
//   - postgres rises, because it is holding the connection storm and the locks;
//   - the newsletter worker collapses to idle once the spool is full: it is
//     blocked on the MTA, not computing, and that is the difference between "busy"
//     and "stuck" that a container CPU chart can show.
func (e *engine) podFootprints(cur Snapshot) []podSample {
	out := make([]podSample, 0, len(podBase))
	step := int64(cur.Story / worldStep)
	for _, service := range model.PodServices() {
		base := podBase[service]
		cpu, mem := base.cpu, base.memMiB

		switch service {
		case model.ServiceShopWeb:
			if !cur.ShopUp {
				cpu *= 0.6
				mem *= 1.05
			}
		case model.ServiceShopAPI:
			if !cur.ShopUp {
				cpu = 0.02 // the handler panics on the first query; nothing is served
				mem *= 1.8 // the pool keeps the dead connections around
			}
		case model.ServicePostgres:
			if !cur.ShopUp {
				cpu = 0.95 // 96 clients waiting, a cancelled slow query, resets
				mem *= 1.35
			}
		case model.ServiceNewsletter:
			switch {
			case cur.SpoolFull && cur.CampaignLeft > 0:
				// Blocked on a full spool: the worker waits, it does not work.
				cpu = 0.03
			case cur.Sends > 0 && cur.CampaignLeft > 0:
				cpu = 1.10 // the campaign is streaming, one message at a time
				mem *= 2.40
			case cur.Phase == "deploy":
				cpu = 0.30 // the release and its test send
			}
		case model.ServiceDelivery:
			switch cur.Phase {
			case "deploy", "outage-noticed", "artifact-rescue", "restore":
				cpu = 0.34 // a pipeline is running
				mem *= 1.3
			}
		case model.ServiceMailRelay:
			if cur.SpoolFull {
				cpu = 0.09 // it retries, and every retry is a fresh connection
				mem *= 1.2
			}
		}

		// A container's usage is measured, so it moves a little every scrape.
		cpu *= 1 + 0.08*(fdNoise(step*31+int64(len(service)))-0.5)
		mem *= 1 + 0.02*(fdNoise(step*37+int64(len(service)))-0.5)
		if cpu < 0.001 {
			cpu = 0.001
		}
		out = append(out, podSample{service: service, cpu: cpu, memMiB: mem})
	}
	return out
}

// podMetrics emits the cluster layer: the per-container footprint cAdvisor
// reports, and the object state kube-state-metrics reports.
//
// Both are ordinary scrape targets in a real cluster and both are separate
// `service.name`s there, which is why the container series hang off the pod's own
// resource (that is what an OTel pipeline enriched with k8sattributes looks like)
// while the object state hangs off kube-state-metrics.
func (e *engine) podMetrics(ts time.Time, cur Snapshot) []emit.Metric {
	pods := e.podFootprints(cur)
	out := make([]emit.Metric, 0, len(pods)*4+len(pods))

	// The moment this pod's current container started. A version change is a new
	// pod, so the start time moves with the release - which is how "we deployed
	// at 19:30" becomes a metric instead of a log line.
	startOf := func(service string) time.Time {
		if at := e.world.phaseStart("deploy"); at >= 0 && cur.Story >= at &&
			service == model.ServiceNewsletter {
			return e.clock.Timestamp(at)
		}
		return e.runStart
	}

	for _, pod := range pods {
		podStart := startOf(pod.service)
		out = append(out,
			emit.Metric{Service: pod.service, Name: "container.cpu.usage",
				Unit: "{cpu}", Instrument: model.Gauge, Time: ts, Value: pod.cpu,
				Attrs: e.podAttrs(pod.service, cur.Story)},
			emit.Metric{Service: pod.service, Name: "container.memory.working_set",
				Unit: "By", Instrument: model.Gauge, Time: ts,
				Value: pod.memMiB * 1024 * 1024,
				Attrs: e.podAttrs(pod.service, cur.Story)},
			// kube-state-metrics: the object state, not the usage. A restart count
			// of zero for every pod is the finding, not a gap - the outage was a
			// dependency and a destructive statement, never a crash loop, and a
			// student who checks is doing exactly what the data rewards.
			emit.Metric{Service: model.ServiceKubeState, Name: "kube.pod.start_time",
				Unit: "s", Instrument: model.Gauge, Time: ts,
				Value: float64(podStart.Unix()),
				Attrs: e.podAttrs(pod.service, cur.Story)},
			emit.Metric{Service: model.ServiceKubeState,
				Name: "kube.pod.container.status.restarts_total", Unit: "{restart}",
				Instrument: model.Counter, Time: ts, Start: e.runStart, Value: 0,
				Attrs: e.podAttrs(pod.service, cur.Story)},
		)
	}
	// One ready replica per deployment: a single-replica shop, which is why the
	// rollout replaces the pod instead of rolling alongside it.
	for _, service := range model.PodServices() {
		out = append(out, emit.Metric{
			Service: model.ServiceKubeState, Name: "kube.deployment.status.replicas_ready",
			Unit: "{replica}", Instrument: model.Gauge, Time: ts, Value: 1,
			Attrs: map[string]string{
				"k8s.namespace.name":  model.PodNamespace(service),
				"k8s.deployment.name": model.DeploymentName(service),
			},
		})
	}
	return out
}

// podAttrs are the labels a container metric carries once the pod's identity has
// been resolved. They are on the point as well as on the resource because a
// Prometheus query filters on labels, and `k8sattributes` writes both.
func (e *engine) podAttrs(service string, story time.Duration) map[string]string {
	return map[string]string{
		"k8s.namespace.name":  model.PodNamespace(service),
		"k8s.pod.name":        model.PodName(service, e.podVersion(service, story)),
		"k8s.node.name":       model.PodNode(service),
		"k8s.container.name":  service,
		"k8s.deployment.name": model.DeploymentName(service),
	}
}

// podVersion is the version the pod is running at this instant, so its name
// matches the resource the data point is attributed to: a release produces a new
// pod name, not a renamed one.
//
// Only the newsletter worker is released in this story. A release of one
// deployment does not rename every pod in the namespace, so the other services
// keep their base version - which is also what the resource does.
func (e *engine) podVersion(service string, story time.Duration) string {
	if service == model.ServiceNewsletter {
		return e.world.ServiceVersion(e.sc, story)
	}
	return model.BaseVersion(service)
}
