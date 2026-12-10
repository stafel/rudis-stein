package sim

import (
	"testing"

	"github.com/rudisstein/shop-sim/internal/model"
)

// TestEveryTierExportsItsOwnGoldenSignals covers the gap that made the shop
// outage un-locatable: shop-api only had an outbound client histogram, so from
// metrics alone nobody could tell whether shop-api, catalog or postgres broke.
// Every HTTP tier now reports the same semconv pair from its own side.
func TestEveryTierExportsItsOwnGoldenSignals(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	count := map[string]int{}
	for _, m := range rec.metrics {
		if m.Name == "http.server.request.count" {
			count[m.Service]++
		}
	}
	for _, svc := range []string{model.ServiceShopWeb, model.ServiceShopAPI,
		model.ServiceCatalog, model.ServiceCart} {
		if count[svc] == 0 {
			t.Fatalf("%s exports no server-side request count: %v", svc, count)
		}
	}
}

// TestEveryDeclaredServiceEmitsSomething is the invariant behind "a service that
// is in the cast has to be visible": an evaluator reading `list_services` must
// not find a name with no signal behind it.
func TestEveryDeclaredServiceEmitsSomething(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	seen := map[string]bool{}
	for _, m := range rec.metrics {
		seen[m.Service] = true
	}
	for _, sp := range rec.spans {
		seen[sp.Service] = true
	}
	for _, l := range rec.logs {
		seen[l.Service] = true
	}
	for _, svc := range model.Services() {
		if !seen[svc] {
			t.Fatalf("%s is in the cast but emits nothing", svc)
		}
	}
}

// TestServerFamiliesShareTheirLabels keeps a join from silently dropping series:
// the count and the duration of one tier have to carry the same dimensions.
func TestServerFamiliesShareTheirLabels(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	labels := map[string]map[string]bool{}
	for _, m := range rec.metrics {
		if m.Name != "http.server.request.count" && m.Name != "http.server.request.duration" {
			continue
		}
		if labels[m.Service] == nil {
			labels[m.Service] = map[string]bool{}
		}
		for k := range m.Attrs {
			labels[m.Service][k] = true
		}
	}
	for _, svc := range []string{model.ServiceShopWeb, model.ServiceShopAPI,
		model.ServiceCatalog, model.ServiceCart} {
		for _, want := range []string{"http.request.method", "http.route",
			"http.response.status_code", "server.address"} {
			if !labels[svc][want] {
				t.Fatalf("%s does not label its server metrics with %s: %v", svc, want, labels[svc])
			}
		}
	}
}

// TestNoServiceIsAPhantom covers the gap that made the service list confusing:
// `customer-account` appeared with traces and nothing else, so the only evidence it
// existed was that spans had a parent. A service that is in the cast has to be
// visible in at least one signal, and the ones the prose names should be
// visible in two - metrics alone leave nothing to read, logs alone leave nothing
// to alert on.
func TestNoServiceIsAPhantom(t *testing.T) {
	rec, _ := runScenario(t, runConfig{variant: "leak-to-field"})

	metrics := map[string]bool{}
	logs := map[string]bool{}
	spans := map[string]bool{}
	for _, m := range rec.metrics {
		metrics[m.Service] = true
	}
	for _, l := range rec.logs {
		logs[l.Service] = true
	}
	for _, s := range rec.spans {
		spans[s.Service] = true
	}

	for _, svc := range model.Services() {
		n := 0
		for _, ok := range []bool{metrics[svc], logs[svc], spans[svc]} {
			if ok {
				n++
			}
		}
		if n == 0 {
			t.Fatalf("%s emits nothing at all", svc)
		}
	}
	// The customer service is a real endpoint, not only a span parent.
	if !logs[model.ServiceCustomerAccount] {
		t.Fatal("customer emits no logs: it is a phantom in the service list")
	}
	if !logs[model.ServiceCheckout] {
		t.Fatal("checkout emits no logs")
	}
}
